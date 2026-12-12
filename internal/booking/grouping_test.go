package booking

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
)

func TestRegroupingReusesEvidenceAndProducesIndependentDrafts(t *testing.T) {
	s, ctx := testStore(t)
	job, evidenceID := bookingEvidenceFixture(t, s, ctx, "B-01", "B-02")
	lease, err := s.Claim(ctx, job.Source.ShopID, time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(ctx, lease, evidenceID, time.Now()); err != nil {
		t.Fatal(err)
	}
	drafter := DraftService{
		Store: s,
		Advise: func(_ context.Context, _ string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			return shopbrain.BookingAdvice{
				Source: shopbrain.BookingRule, Date: bill.Date,
				Lines: []shopbrain.BookingLine{{Code: "500", Side: "D", AmountSatang: 10700}, {Code: "200", Side: "C", AmountSatang: 10700}},
			}, nil
		},
	}
	process := NewWorker(s, testProcessor{draft: drafter.Draft})
	if ran, err := process.RunOne(ctx, "shop-a"); !ran || err != nil {
		t.Fatalf("initial grouping decision: %t %v", ran, err)
	}
	router := gin.New()
	current := job.Source
	Handlers{
		Store: s, Authorize: func(context.Context, string, string) error { return nil },
		Resolve: func(_ context.Context, shopID string, groups []string) (map[string]Source, error) {
			if shopID != job.Source.ShopID || len(groups) != 1 || groups[0] != job.Source.GroupID {
				t.Fatalf("unexpected source check: %s %v", shopID, groups)
			}
			return map[string]Source{current.GroupID: current}, nil
		},
	}.Register(router.Group("/billscan/api/v1/booking"))
	path := "/jobs/" + job.ID + "/grouping"
	invalid := requestBooking(router, "PUT", path, "fixture", `{"shopid":"shop-a","expected_version":0,"documents":[[1],[1]]}`)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("duplicate pages accepted: %d %s", invalid.Code, invalid.Body)
	}
	body := `{"shopid":"shop-a","expected_version":0,"documents":[[2],[1]]}`
	response := requestBooking(router, "PUT", path, "fixture", body)
	var grouped Job
	if err := json.Unmarshal(response.Body.Bytes(), &grouped); response.Code != http.StatusAccepted || err != nil ||
		grouped.Grouping == nil || len(grouped.Grouping.Documents) != 2 || grouped.EvidenceID != evidenceID {
		t.Fatalf("group setup failed: %d %s %v", response.Code, response.Body, err)
	}
	if same := requestBooking(router, "PUT", path, "fixture", body); same.Code != http.StatusAccepted ||
		!strings.Contains(same.Body.String(), grouped.Grouping.Documents[0].ID) {
		t.Fatalf("same grouping submission changed IDs: %d %s", same.Code, same.Body)
	}
	if different := requestBooking(router, "PUT", path, "fixture", `{"shopid":"shop-a","expected_version":0,"documents":[[1,2]]}`); different.Code != http.StatusConflict {
		t.Fatalf("stale change to grouping did not conflict: %d %s", different.Code, different.Body)
	}
	page := requestBooking(router, "GET", "/jobs/"+job.ID+"/evidence?shopid=shop-a&offset=1&limit=1", "fixture", "")
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `"ordinal":2`) {
		t.Fatalf("evidence pagination lost the global page number: %d %s", page.Code, page.Body)
	}
	// Each grouped draft is checkpointed independently so it can survive a worker restart.
	if ran, err := process.RunOne(ctx, "shop-a"); !ran || err != nil {
		t.Fatalf("grouped processing: %t %v", ran, err)
	}
	first := requestBooking(router, "GET", "/jobs/"+job.ID+"/documents/"+grouped.Grouping.Documents[0].ID+"/draft?shopid=shop-a", "fixture", "")
	second := requestBooking(router, "GET", "/jobs/"+job.ID+"/documents/"+grouped.Grouping.Documents[1].ID+"/draft?shopid=shop-a", "fixture", "")
	if first.Code != http.StatusOK || second.Code != http.StatusConflict {
		t.Fatalf("checkpoints should expose the first draft while the second is pending: %d, %d", first.Code, second.Code)
	}
	if ran, err := process.RunOne(ctx, "shop-a"); !ran || err != nil {
		t.Fatalf("grouped processing after checkpoint: %t %v", ran, err)
	}
	for i, document := range grouped.Grouping.Documents {
		path := "/jobs/" + job.ID + "/documents/" + document.ID + "/draft?shopid=shop-a"
		result := requestBooking(router, "GET", path, "fixture", "")
		var actual Draft
		want := []string{"B-01", "B-02"}[i]
		if err := json.Unmarshal(result.Body.Bytes(), &actual); result.Code != http.StatusOK ||
			err != nil || actual.Number != want || actual.DocumentID != document.ID || actual.EvidenceID != evidenceID {
			t.Fatalf("draft %s: %d %s %v", want, result.Code, result.Body, err)
		}
	}

	before, err := s.Get(ctx, job.Source.ShopID, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	current.Version = strings.Repeat("e", 64)
	stale := requestBooking(router, "PUT", path, "fixture", `{"shopid":"shop-a","expected_version":1,"documents":[[1,2]]}`)
	if stale.Code != http.StatusConflict || !strings.Contains(stale.Body.String(), `"source_changed"`) {
		t.Fatalf("regrouping a replaced source should fail: %d %s", stale.Code, stale.Body)
	}
	replayed := requestBooking(router, "PUT", path, "fixture", body)
	if replayed.Code != http.StatusConflict || !strings.Contains(replayed.Body.String(), `"source_changed"`) {
		t.Fatalf("an identical replay cannot acknowledge stale grouping: %d %s", replayed.Code, replayed.Body)
	}
	after, err := s.Get(ctx, job.Source.ShopID, job.ID)
	if err != nil || after.Revision != before.Revision || after.Status != StatusCompleted {
		t.Fatalf("stale grouping changed the original job: before revision %d, after revision %d status %s, error %v", before.Revision, after.Revision, after.Status, err)
	}
}
