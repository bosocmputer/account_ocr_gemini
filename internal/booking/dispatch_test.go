package booking

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func bookingQueueFixture(t *testing.T) (*Store, context.Context, func(string) Batch) {
	t.Helper()
	store, ctx := testStore(t)
	router := gin.New()
	Handlers{
		Store:     store,
		Authorize: func(context.Context, string, string) error { return nil },
		Resolve: func(_ context.Context, shop string, groups []string) (map[string]Source, error) {
			resolved := make(map[string]Source, len(groups))
			for _, group := range groups {
				resolved[group] = Source{ShopID: shop, GroupID: group, Version: fixtureVersion}
			}
			return resolved, nil
		},
	}.Register(router.Group("/booking"))
	submit := func(body string) Batch {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/booking/jobs", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		var batch Batch
		if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &batch) != nil || len(batch.Outcomes) == 0 {
			t.Fatalf("intake: %d %s", response.Code, response.Body)
		}
		return batch
	}
	return store, ctx, submit
}

func TestInteractiveReviewPromotesExistingJobWhileBatchOCRIsBusy(t *testing.T) {
	store, ctx, submit := bookingQueueFixture(t)
	const batchBody = `{"shopid":"shop-a","submission_id":"upload","retry_unready":true,"groups":[{"group_id":"bulk"}]}`
	background := submit(batchBody)
	const pendingBody = `{"shopid":"shop-b","submission_id":"upload","retry_unready":true,"groups":[{"group_id":"waiting"},{"group_id":"review"}]}`
	pending := submit(pendingBody)
	reads := make(chan Source, 5)
	drafts := make(chan string, 5)
	worker := NewWorker(NewStore(store.jobs.Database()), testProcessor{
		read: func(ctx context.Context, source Source) (string, error) {
			reads <- source
			if source.GroupID != "review" {
				<-ctx.Done()
				return "", ctx.Err()
			}
			return "review-evidence", nil
		},
		draft: func(_ context.Context, job Job) (string, error) {
			drafts <- job.ID
			return "review-draft", nil
		},
	})
	workCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(workCtx)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	select {
	case first := <-reads:
		if first.GroupID != "bulk" || first.ShopID != "shop-a" {
			t.Fatalf("first OCR = %+v", first)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("background OCR did not start")
	}

	const reviewBody = `{"shopid":"shop-b","submission_id":"review","groups":[{"group_id":"review"}]}`
	interactive := submit(reviewBody)
	jobID := pending.Outcomes[1].JobID
	if jobID == "" || interactive.Outcomes[0].JobID != jobID || submit(reviewBody).Outcomes[0].JobID != jobID {
		t.Fatalf("opening review should reuse the existing job: %+v, %+v", pending.Outcomes, interactive.Outcomes)
	}
	select {
	case next := <-reads:
		if next.GroupID != "review" || next.ShopID != "shop-b" {
			t.Fatalf("foreground slot picked up another background job: %+v", next)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("open review had to wait for an unrelated batch OCR")
	}
	select {
	case id := <-drafts:
		if id != jobID {
			t.Fatalf("draft belonged to %q, want %q", id, jobID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("interactive priority did not carry into the draft stage")
	}
	bulk, err := store.Get(ctx, "shop-a", background.Outcomes[0].JobID)
	if err != nil || bulk.Status != StatusRunning {
		t.Fatalf("bulk should retain its active lease while foreground advances: status %s, %v", bulk.Status, err)
	}
}

func TestPromotingRunningReviewKeepsItsLease(t *testing.T) {
	store, ctx, submit := bookingQueueFixture(t)
	const bulk = `{"shopid":"shop-a","submission_id":"upload","retry_unready":true,"groups":[{"group_id":"review"}]}`
	const review = `{"shopid":"shop-a","submission_id":"open","groups":[{"group_id":"review"}]}`
	original := submit(bulk)
	now := time.Now()
	lease, err := store.claim(ctx, "shop-a", StageEvidence, backgroundLane, now, time.Minute)
	if err != nil || lease.Job.ID != original.Outcomes[0].JobID || lease.Job.Interactive {
		t.Fatalf("background lease: %+v, %v", lease.Job, err)
	}
	if got := submit(review).Outcomes[0].JobID; got != lease.Job.ID {
		t.Fatalf("review accepted %q, want %q", got, lease.Job.ID)
	}
	if err := store.Advance(ctx, lease, "saved-evidence", now.Add(time.Second)); err != nil {
		t.Fatalf("promotion invalidated the active lease: %v", err)
	}
	foreground, err := store.claim(ctx, "shop-a", StageDraft, interactiveLane, now.Add(time.Second), time.Minute)
	if err != nil || foreground.Job.ID != lease.Job.ID || foreground.Job.EvidenceID != "saved-evidence" {
		t.Fatalf("interactive draft did not use the same evidence: %+v, %v", foreground.Job, err)
	}
}

func TestDispatcherRefreshesNewShopsWithoutChangingRoundRobin(t *testing.T) {
	store, ctx := testStore(t)
	now := time.Now()
	submit := func(shop, group string) {
		t.Helper()
		if _, err := store.Submit(ctx, Source{ShopID: shop, GroupID: group, Version: fixtureVersion}, now); err != nil {
			t.Fatal(err)
		}
	}
	var visited []string
	worker := NewWorker(store, testProcessor{
		read: func(_ context.Context, source Source) (string, error) {
			visited = append(visited, source.ShopID)
			return "evidence", nil
		},
	})
	worker.now = func() time.Time { return now }
	pass := stageDispatcher{worker: worker, stage: StageEvidence, lane: backgroundLane}
	run := func(wantShop string) {
		t.Helper()
		if ran, err := pass.run(ctx); err != nil || !ran {
			t.Fatalf("expected to dispatch a job from %s, ran=%v err=%v", wantShop, ran, err)
		}
		if got := visited[len(visited)-1]; got != wantShop {
			t.Fatalf("dispatched %s, want %s", got, wantShop)
		}
	}

	submit("shop-a", "a-first")
	submit("shop-a", "a-second")
	submit("shop-a", "a-third")
	run("shop-a")
	submit("shop-b", "b-first")
	run("shop-a") // Reuse the nonempty snapshot before its refresh deadline.
	now = now.Add(dueShopRefreshInterval)
	run("shop-b") // Discover the new shop, then rotate past the last served shop.
	run("shop-a")
	submit("shop-c", "c-first")
	run("shop-c") // Both cached shops drained, so refresh without waiting for the deadline.
}
