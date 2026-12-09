package booking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
)

func requestBooking(router http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/billscan/api/v1/booking"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestBookingMembershipDoesNotBypassPostingPermission(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		disabled   bool
	}{
		{"posting disabled", "booking_post_disabled", true},
		{"member cannot reserve a post", "forbidden", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Handlers{
				Authorize:        func(context.Context, string, string) error { return nil },
				AuthorizePosting: func(context.Context, string, string) error { return ErrForbidden },
				Ledger: func(context.Context, string, string) ([]LedgerJournal, error) {
					t.Fatal("posting consulted the ledger")
					return nil, nil
				},
				DisablePosting: tc.disabled,
			}
			router := gin.New()
			router.POST("/billscan/api/v1/booking/jobs/:id/documents/:document_id/actions", h.documentAction)
			res := requestBooking(router, http.MethodPost, "/jobs/job/documents/doc/actions", "staff-token", `{"shopid":"shop-a","action":"begin_save","expected_version":1,"journal":{}}`)
			if res.Code != http.StatusForbidden || res.Body.String() != fmt.Sprintf(`{"error":%q}`, tc.code) {
				t.Fatalf("expected %s, got %d %s", tc.code, res.Code, res.Body)
			}
		})
	}
}

func TestBookingPermissionsAreShopScoped(t *testing.T) {
	s, ctx := testStore(t)
	job := submitFixture(t, ctx, s, "shop-a", time.Now().UTC())
	router := gin.New()
	auth := func(_ context.Context, token, shopID string) error {
		if token == shopID {
			return nil
		}
		return ErrForbidden
	}
	resolve := func(_ context.Context, shopID string, groups []string) (map[string]Source, error) {
		t.Error("unauthorized submission consulted the shop sources")
		return nil, errors.New("unauthorized lookup")
	}
	Handlers{Store: s, Authorize: auth, Resolve: resolve}.Register(router.Group("/billscan/api/v1/booking"))

	allowed := requestBooking(router, "GET", "/jobs/"+job.ID+"?shopid=shop-a", "shop-a", "")
	if allowed.Code != http.StatusOK {
		t.Fatalf("authorized lookup: %d %s", allowed.Code, allowed.Body)
	}
	for _, tt := range []struct {
		query string
		code  int
	}{
		{"shop-a", http.StatusForbidden},
		{"shop-b", http.StatusNotFound},
	} {
		rec := requestBooking(router, "GET", "/jobs/"+job.ID+"?shopid="+tt.query, "shop-b", "")
		if rec.Code != tt.code || strings.Contains(rec.Body.String(), "images-1") {
			t.Fatalf("cross-shop lookup leaked job or status: %d %s", rec.Code, rec.Body)
		}
		usage := requestBooking(router, "GET", "/jobs/"+job.ID+"/usage?shopid="+tt.query, "shop-b", "")
		if usage.Code != tt.code {
			t.Fatalf("cross-shop usage lookup: %d %s", usage.Code, usage.Body)
		}
	}
	usage := requestBooking(router, "GET", "/jobs/"+job.ID+"/usage?shopid=shop-a", "shop-a", "")
	if usage.Code != http.StatusOK || !strings.Contains(usage.Body.String(), `"operations":[]`) {
		t.Fatalf("an existing job without tracked calls should have an empty usage report: %d %s", usage.Code, usage.Body)
	}
	rec := requestBooking(router, "POST", "/jobs", "shop-b", `{"shopid":"shop-a","submission_id":"request-a","groups":[{"group_id":"images-1"}]}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized submission: %d %s", rec.Code, rec.Body)
	}
	rec = requestBooking(router, "GET", "/jobs?shopid=shop-a&group_id=images-1", "shop-b", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized current-job lookup: %d %s", rec.Code, rec.Body)
	}
}

func TestBookingCurrentJobUsesTheCanonicalSourceVersion(t *testing.T) {
	s, ctx := testStore(t)
	job := submitFixture(t, ctx, s, "shop-a", time.Now().UTC())
	source := job.Source
	router := gin.New()
	Handlers{
		Store: s, Authorize: func(context.Context, string, string) error { return nil },
		Resolve: func(_ context.Context, shopID string, groups []string) (map[string]Source, error) {
			if shopID != job.Source.ShopID || len(groups) != 1 || groups[0] != job.Source.GroupID {
				t.Fatalf("unexpected resolver inputs: %s %v", shopID, groups)
			}
			return map[string]Source{source.GroupID: source}, nil
		},
	}.Register(router.Group("/billscan/api/v1/booking"))
	path := "/jobs?shopid=shop-a&group_id=" + job.Source.GroupID
	if rec := requestBooking(router, "GET", path, "shop-a", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), job.ID) {
		t.Fatalf("current job missing: %d %s", rec.Code, rec.Body)
	}
	source.Version = strings.Repeat("e", 64)
	if rec := requestBooking(router, "GET", path, "shop-a", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("changed source returned old job: %d %s", rec.Code, rec.Body)
	}
}

func TestAcceptedSourceCanBeRecoveredWithoutBrowser(t *testing.T) {
	store, ctx := testStore(t)
	groups := store.jobs.Database().Collection("documentImageGroups")
	const host = "account.blob.core.windows.net"
	const groupID = "uploaded-group"
	// Main API registration already completed. No booking requests or browser
	// storage survived the interrupted upload page.
	if _, err := groups.InsertOne(ctx, bson.M{
		"shopid": "shop-a", "guidfixed": groupID, "imagereferences": []bson.M{
			{"documentimageguid": "registered-file", "imageuri": "https://" + host + "/container/shop-a/bill.pdf", "xorder": 1},
		},
	}); err != nil {
		t.Fatal(err)
	}
	open := func() *gin.Engine {
		router := gin.New()
		Handlers{
			Store: NewStore(store.jobs.Database()), Resolve: NewCatalog(groups, host).Resolve,
			Authorize: func(_ context.Context, token, shop string) error {
				if token == shop {
					return nil
				}
				return ErrForbidden
			},
		}.Register(router.Group("/billscan/api/v1/booking"))
		return router
	}
	status := func(router *gin.Engine, expected string) SourceStatus {
		t.Helper()
		res := requestBooking(router, "POST", "/jobs/status", "shop-a", `{"shopid":"shop-a","group_ids":["uploaded-group"]}`)
		var rows []SourceStatus
		if err := json.Unmarshal(res.Body.Bytes(), &rows); res.Code != http.StatusOK || err != nil || len(rows) != 1 || rows[0].Status != expected || rows[0].SourceVersion == "" {
			t.Fatalf("recovered status: %d %s %v", res.Code, res.Body, err)
		}
		return rows[0]
	}
	router := open()
	uploaded := status(router, "not_queued")
	if uploaded.JobID != "" {
		t.Fatal("recovering a registered upload must not create a job until it is submitted")
	}
	var recoveredJobID string
	batches := map[string]string{}
	for _, submission := range []string{"recovered-upload", "recovered-upload", "second-browser"} {
		req := fmt.Sprintf(`{"shopid":"shop-a","submission_id":%q,"groups":[{"group_id":%q,"source_version":%q}],"retry_unready":true}`, submission, groupID, uploaded.SourceVersion)
		res := requestBooking(open(), "POST", "/jobs", "shop-a", req)
		var batch Batch
		if err := json.Unmarshal(res.Body.Bytes(), &batch); res.Code != http.StatusAccepted || err != nil || batch.ID == "" ||
			len(batch.Outcomes) != 1 || batch.Outcomes[0].GroupID != groupID || batch.Outcomes[0].JobID == "" {
			t.Fatalf("recover upload submission: %d %s %v", res.Code, res.Body, err)
		}
		if prior := batches[submission]; prior != "" && prior != batch.ID {
			t.Fatalf("retry returned a different batch: %s instead of %s", batch.ID, prior)
		}
		batches[submission] = batch.ID
		if recoveredJobID != "" && recoveredJobID != batch.Outcomes[0].JobID {
			t.Fatalf("recovered source returned a different job: %s", batch.Outcomes[0].JobID)
		}
		recoveredJobID = batch.Outcomes[0].JobID
	}
	queued := status(open(), string(StatusQueued))
	count, err := store.jobs.CountDocuments(ctx, bson.M{"shopid": "shop-a"})
	if err != nil || count != 1 || queued.JobID != recoveredJobID || queued.SourceVersion != uploaded.SourceVersion {
		t.Fatalf("recovered versions or number of jobs differ: count=%d, status=%+v, error=%v", count, queued, err)
	}
}

func TestBookingRetriesUnreadySourceWithTheSameSubmissionID(t *testing.T) {
	s, _ := testStore(t)
	ready := false
	router := gin.New()
	Handlers{
		Store: s, Authorize: func(context.Context, string, string) error { return nil },
		Resolve: func(_ context.Context, shop string, groups []string) (map[string]Source, error) {
			found := map[string]Source{}
			for _, group := range groups {
				if group == "group-first" || ready {
					found[group] = Source{ShopID: shop, GroupID: group, Version: fixtureVersion}
				}
			}
			return found, nil
		},
	}.Register(router.Group("/billscan/api/v1/booking"))

	const body = `{"shopid":"shop-a","submission_id":"same-batch","retry_unready":true,"groups":[{"group_id":"group-first"},{"group_id":"group-later"}]}`
	receive := func() Batch {
		t.Helper()
		response := requestBooking(router, "POST", "/jobs", "owner", body)
		var batch Batch
		if err := json.Unmarshal(response.Body.Bytes(), &batch); response.Code != http.StatusAccepted || err != nil || len(batch.Outcomes) != 2 {
			t.Fatalf("submission result: %d %s %v", response.Code, response.Body, err)
		}
		return batch
	}
	first := receive()
	if first.Outcomes[1].ErrorCode != "source_not_ready" || first.Outcomes[0].JobID == "" {
		t.Fatalf("wrong initial outcomes: %+v", first.Outcomes)
	}
	ready = true
	retry := receive()
	if retry.ID != first.ID || retry.Outcomes[0] != first.Outcomes[0] || retry.Outcomes[1].ErrorCode != "" || retry.Outcomes[1].JobID == "" {
		t.Fatalf("retry changed accepted jobs or failed to recover: %+v / %+v", first, retry)
	}
}

func TestBookingHTTPPersistsBatchAndReportsEachSource(t *testing.T) {
	s, _ := testStore(t)
	router := gin.New()
	lookups := 0
	Handlers{
		Store: s, Authorize: func(context.Context, string, string) error { return nil },
		Resolve: func(_ context.Context, shopID string, groups []string) (map[string]Source, error) {
			lookups++
			if shopID != "shop-a" || len(groups) != 2 {
				t.Fatalf("resolver inputs: %s %v", shopID, groups)
			}
			return map[string]Source{"images-1": {ShopID: "shop-a", GroupID: "images-1", Version: fixtureVersion}}, nil
		},
	}.Register(router.Group("/billscan/api/v1/booking"))

	const body = `{"shopid":"shop-a","submission_id":"batch-1","groups":[{"group_id":"images-1"},{"group_id":"missing"}]}`
	post := requestBooking(router, "POST", "/jobs", "shop-a", body)
	if post.Code != http.StatusAccepted {
		t.Fatalf("POST: %d %s", post.Code, post.Body)
	}
	var batch Batch
	if err := json.Unmarshal(post.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if batch.ID == "" || len(batch.Outcomes) != 2 || batch.Outcomes[0].JobID == "" || batch.Outcomes[1].ErrorCode != "source_not_ready" {
		t.Fatalf("bad per-group acknowledgment: %s", post.Body)
	}
	replayed := requestBooking(router, "POST", "/jobs", "shop-a", body)
	if replayed.Code != http.StatusAccepted || !strings.Contains(replayed.Body.String(), batch.ID) || lookups != 1 {
		t.Fatalf("replay did not use durable acknowledgment: %d %s, lookups %d", replayed.Code, replayed.Body, lookups)
	}
	status := requestBooking(router, "GET", "/batches/"+batch.ID+"?shopid=shop-a&limit=1&offset=1", "shop-a", "")
	var view BatchView
	if err := json.Unmarshal(status.Body.Bytes(), &view); status.Code != http.StatusOK || err != nil {
		t.Fatalf("batch status: %d %s, %v", status.Code, status.Body, err)
	}
	if len(view.Groups) != 1 || view.Groups[0].GroupID != "missing" || view.Counts["queued"] != 1 || view.Counts["source_not_ready"] != 1 {
		t.Fatalf("batch summary must describe all groups even when paged: %s", status.Body)
	}
	collision := requestBooking(router, "POST", "/jobs", "shop-a", strings.Replace(body, "missing", "other", 1))
	if collision.Code != http.StatusConflict {
		t.Fatalf("same submission ID accepted a different payload: %d %s", collision.Code, collision.Body)
	}
}

func TestBookingEvidenceEndpointUsesTheJobsOwnPersistedPages(t *testing.T) {
	store, ctx := testStore(t)
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	router := gin.New()
	handler := Handlers{
		Store: store,
		Authorize: func(_ context.Context, token, shopID string) error {
			if token == shopID {
				return nil
			}
			return ErrForbidden
		},
	}
	handler.Register(router.Group("/billscan/api/v1/booking"))
	path := "/jobs/" + job.ID + "/evidence?shopid="
	rec := requestBooking(router, "GET", path+"shop-a", "shop-a", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("pending evidence: %d %s", rec.Code, rec.Body)
	}
	reader := EvidenceReader{
		Store: store, Model: "test-model",
		Manifest: func(_ context.Context, s Source) (Manifest, error) {
			return Manifest{Source: s, Pages: []BlobPage{{ID: "ready"}, {ID: "corrupt"}}}, nil
		},
		Fetch: func(_ context.Context, _ string, page BlobPage) (Media, error) {
			if page.ID == "corrupt" {
				return Media{}, &ProcessingError{Code: "unsupported_media"}
			}
			return Media{Type: "image/png", Data: []byte("invoice")}, nil
		},
		Extract: func(context.Context, Media) (ExtractedPage, error) { return fixtureExtractedPage(), nil },
	}
	w := NewWorker(store, testProcessor{read: reader.Read})
	if ran, err := w.RunOne(ctx, "shop-a"); !ran || err != nil {
		t.Fatalf("evidence worker: %t %v", ran, err)
	}
	rec = requestBooking(router, "GET", path+"shop-a", "shop-a", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "B-020") ||
		!strings.Contains(rec.Body.String(), "unsupported_media") {
		t.Fatalf("evidence and per-file issue must be visible: %d %s", rec.Code, rec.Body)
	}
	rec = requestBooking(router, "GET", path+"shop-b", "shop-b", "")
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "B-020") {
		t.Fatalf("cross-shop evidence: %d %s", rec.Code, rec.Body)
	}
}
