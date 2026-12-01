package booking

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestCancelActivePDFAndRetryOnlyMissingPages(t *testing.T) {
	store, ctx := testStore(t)
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	catalogVersion := job.Source.Version
	router := gin.New()
	Handlers{
		Store: store,
		Authorize: func(_ context.Context, token, shop string) error {
			if token != shop {
				return ErrForbidden
			}
			return nil
		},
		ReviewActor: func(context.Context, string) (string, error) { return "accountant", nil },
		Resolve: func(_ context.Context, shop string, groups []string) (map[string]Source, error) {
			return map[string]Source{groups[0]: {ShopID: shop, GroupID: groups[0], Version: catalogVersion}}, nil
		},
	}.Register(router.Group("/booking"))
	change := func(shop, action string, revision int64, want int) Job {
		t.Helper()
		body := fmt.Sprintf(`{"shopid":%q,"action":%q,"expected_revision":%d}`, shop, action, revision)
		req := httptest.NewRequest(http.MethodPost, "/booking/jobs/"+job.ID+"/actions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+shop)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s expected HTTP %d, got %d: %s", action, want, res.Code, res.Body)
		}
		var current Job
		if want == http.StatusOK && json.Unmarshal(res.Body.Bytes(), &current) != nil {
			t.Fatalf("decode job: %s", res.Body)
		}
		return current
	}

	secondPage := make(chan struct{})
	readCalls := 0
	workerStore := NewStore(store.jobs.Database())
	reader := &EvidenceReader{
		Store: workerStore, Model: "test-model",
		Manifest: func(_ context.Context, source Source) (Manifest, error) {
			return Manifest{Source: source, Pages: []BlobPage{{ID: "two-page-bill"}}}, nil
		},
		Fetch: func(context.Context, string, BlobPage) (Media, error) {
			return Media{Type: "application/pdf", Data: testPDF()}, nil
		},
		Extract: func(ctx context.Context, _ Media) (ExtractedPage, error) {
			readCalls++
			if readCalls == 2 {
				close(secondPage)
				<-ctx.Done()
				return ExtractedPage{}, ctx.Err()
			}
			return fixtureExtractedPage(), nil
		},
	}
	worker := NewWorker(workerStore, testProcessor{read: reader.Read})
	done := make(chan error, 1)
	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		_, err := worker.RunOne(workerCtx, job.Source.ShopID)
		done <- err
	}()
	select {
	case <-secondPage:
	case err := <-done:
		t.Fatalf("worker quit before second page: %v", err)
	case <-time.After(4 * time.Second):
		t.Fatal("worker did not start second PDF page")
	}
	running, err := store.Get(ctx, job.Source.ShopID, job.ID)
	if err != nil || running.Status != StatusRunning {
		t.Fatalf("expected running job: %+v %v", running, err)
	}
	change("shop-b", "cancel", running.Revision, http.StatusNotFound)
	cancelled := change("shop-a", "cancel", running.Revision, http.StatusOK)
	if cancelled.Status != "cancelled" || cancelled.Events[len(cancelled.Events)-1].Actor != "accountant" {
		t.Fatalf("cancel left no audited checkpoint: %+v", cancelled)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled OCR reported a worker failure: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("active Gemini call context did not stop")
	}
	if count, err := store.pageCollection().EstimatedDocumentCount(ctx); err != nil || count != 1 {
		t.Fatalf("page checkpoint was lost: count %d, %v", count, err)
	}

	catalogVersion = strings.Repeat("1", 64)
	change("shop-a", "retry", cancelled.Revision, http.StatusConflict)
	catalogVersion = job.Source.Version
	queued := change("shop-a", "retry", cancelled.Revision, http.StatusOK)
	if queued.ID != job.ID || queued.Status != StatusQueued || queued.StageAttempt != 0 || !queued.Interactive {
		t.Fatalf("retry did not requeue the same document: %+v", queued)
	}
	change("shop-a", "cancel", running.Revision, http.StatusConflict)
	if ran, err := worker.RunOne(ctx, job.Source.ShopID); !ran || err != nil {
		t.Fatalf("resuming OCR: ran=%t, %v", ran, err)
	}
	read, err := store.Get(ctx, job.Source.ShopID, job.ID)
	if err != nil || read.Stage != StageDraft || read.EvidenceID == "" || readCalls != 3 {
		t.Fatalf("expected one resumed OCR call and persisted evidence: calls=%d, job=%+v, %v", readCalls, read, err)
	}
	change("shop-a", "cancel", read.Revision, http.StatusConflict)
}
