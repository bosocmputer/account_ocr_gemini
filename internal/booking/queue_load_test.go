package booking

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
)

func TestBookingQueueLoad(t *testing.T) {
	if os.Getenv("BOOKING_RUN_LOAD_TEST") != "1" {
		t.Skip("set BOOKING_RUN_LOAD_TEST=1 to run the 3,000-page queue fixture")
	}
	t.Run("separate_shops", func(t *testing.T) { runBookingQueueLoad(t, false) })
	t.Run("shared_shop", func(t *testing.T) { runBookingQueueLoad(t, true) })
}

func runBookingQueueLoad(t *testing.T, sharedShop bool) {
	t.Helper()
	store, _, submit := bookingQueueFixture(t)
	ctx, stop := context.WithTimeout(t.Context(), 90*time.Second)
	defer stop()
	const operators, perOperator, perDocument = 20, 50, 3
	const total = operators * perOperator
	sourceFor := func(operator, document int) Source {
		shopID := fmt.Sprintf("shop-%02d", operator)
		if sharedShop {
			shopID = "shop-shared"
		}
		return Source{ShopID: shopID, GroupID: fmt.Sprintf("operator-%02d-receipt-%02d", operator, document), Version: fixtureVersion}
	}
	review := sourceFor(operators-1, perOperator-1)
	throttledSource := sourceFor(0, 0)
	invalidSource := sourceFor(1, 0)

	started := time.Now()
	var requests sync.WaitGroup
	startRequests := make(chan struct{})
	batches := make([]Batch, operators)
	for i := range operators {
		requests.Go(func() {
			<-startRequests
			req := submitRequest{ShopID: sourceFor(i, 0).ShopID, SubmissionID: fmt.Sprintf("upload-%02d", i), RetryUnready: true, Groups: make([]GroupRequest, perOperator)}
			for j := range req.Groups {
				req.Groups[j] = GroupRequest{GroupID: sourceFor(i, j).GroupID}
			}
			body, err := json.Marshal(req)
			if err != nil {
				t.Error(err)
				return
			}
			batches[i] = submit(string(body))
		})
	}
	close(startRequests)
	requests.Wait()
	jobIDs := make(map[string]bool, total)
	batchIDs := make(map[string]bool, operators)
	for _, batch := range batches {
		if len(batch.Outcomes) != perOperator || batch.ID == "" || batchIDs[batch.ID] {
			t.Fatalf("expected a separate batch with %d outcomes for each operator, got %s with %d", perOperator, batch.ID, len(batch.Outcomes))
		}
		batchIDs[batch.ID] = true
		for _, outcome := range batch.Outcomes {
			if outcome.JobID == "" || outcome.ErrorCode != "" || jobIDs[outcome.JobID] {
				t.Fatalf("invalid intake outcome: %+v", outcome)
			}
			jobIDs[outcome.JobID] = true
		}
	}
	reviewJob := batches[operators-1].Outcomes[perOperator-1].JobID

	var pageCount atomic.Int32
	var throttled atomic.Bool
	var pagesMu sync.Mutex
	pages := make(map[Source]int, total)
	startedBulk := make(chan struct{})
	worker := NewWorker(store, testProcessor{
		read: func(_ context.Context, source Source) (string, error) {
			switch {
			case source == throttledSource && throttled.CompareAndSwap(false, true):
				return "", &ProcessingError{Code: "provider_rate_limited", Retryable: true}
			case source == invalidSource:
				return "", &ProcessingError{Code: "invalid_pdf"}
			}
			pagesMu.Lock()
			pages[source]++
			page := pages[source]
			pagesMu.Unlock()
			if pageCount.Add(1) == 60 {
				close(startedBulk)
			}
			if page < perDocument {
				return "", ErrMorePages
			}
			return "evidence-" + source.GroupID, nil
		},
		draft: func(_ context.Context, job Job) (string, error) { return "draft-" + job.ID, nil },
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	select {
	case <-startedBulk:
	case <-ctx.Done():
		t.Fatal("bulk processing did not start")
	}
	reviewAt := time.Now()
	priority := submit(fmt.Sprintf(`{"shopid":%q,"submission_id":"open-review","groups":[{"group_id":%q}]}`, review.ShopID, review.GroupID))
	if priority.Outcomes[0].JobID != reviewJob {
		t.Fatalf("priority review created a second job: %+v", priority.Outcomes)
	}

	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for {
		count, err := store.jobs.CountDocuments(ctx, bson.M{"status": bson.M{"$in": []Status{StatusCompleted, StatusNeedsAction}}})
		if err != nil {
			t.Fatalf("read progress after %d pages: %v", pageCount.Load(), err)
		}
		if count == total {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("only %d of %d jobs finished after %d pages", count, total, pageCount.Load())
		case <-poll.C:
		}
	}
	cursor, err := store.jobs.Find(ctx, bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	var jobs []Job
	if err := cursor.All(ctx, &jobs); err != nil || len(jobs) != total || pageCount.Load() != (total-1)*perDocument {
		t.Fatalf("jobs=%d successful page checkpoints=%d, error=%v", len(jobs), pageCount.Load(), err)
	}
	pagesMu.Lock()
	checkpoints := maps.Clone(pages)
	pagesMu.Unlock()

	var firstDraft, lastBackground, foreground time.Time
	var draftTimes, queueWait []time.Duration
	for _, job := range jobs {
		if job.Source == invalidSource {
			if job.Status != StatusNeedsAction || job.Events[len(job.Events)-1].Reason != "invalid_pdf" {
				t.Fatalf("bad file did not park: %+v", job)
			}
			continue
		}
		if job.Status != StatusCompleted || job.DraftID == "" {
			t.Fatalf("draft did not finish: %+v", job)
		}
		if checkpoints[job.Source] != perDocument {
			t.Fatalf("job %s checkpointed %d pages, want %d", job.ID, checkpoints[job.Source], perDocument)
		}
		var passes, retries int
		for i, event := range job.Events {
			if event.Status == StatusCompleted && event.Stage == StageDraft {
				passes++
			}
			if event.Status == StatusRetryWait && event.Reason == "provider_rate_limited" {
				retries++
			}
			if event.Status == StatusRunning && i > 0 {
				prior := job.Events[i-1]
				if prior.Status == StatusQueued || prior.Status == StatusCompleted {
					queueWait = append(queueWait, event.At.Sub(prior.At))
				}
			}
		}
		wantRetry := job.Source == throttledSource
		if passes != 1 || retries > 1 || (retries == 1) != wantRetry {
			t.Fatalf("duplicate draft or wrong retries for %s: draft=%d retry=%d", job.ID, passes, retries)
		}
		if firstDraft.IsZero() || job.UpdatedAt.Before(firstDraft) {
			firstDraft = job.UpdatedAt
		}
		if job.ID == reviewJob {
			if !job.Interactive {
				t.Fatal("opening review did not promote the existing job")
			}
			foreground = job.UpdatedAt
		} else if job.UpdatedAt.After(lastBackground) {
			lastBackground = job.UpdatedAt
		}
		draftTimes = append(draftTimes, job.UpdatedAt.Sub(job.CreatedAt))
	}
	if foreground.Before(reviewAt.Truncate(time.Millisecond)) || !foreground.Before(lastBackground) {
		t.Fatalf("requested document did not finish before the bulk queue: foreground=%v background=%v", foreground, lastBackground)
	}
	slices.Sort(draftTimes)
	slices.Sort(queueWait)
	t.Logf("jobs=%d completed=%d invalid=1 page_checkpoints=%d first_draft=%v priority_draft=%v queue_wait_p95=%v time_to_draft_p95=%v elapsed=%v",
		len(jobs), len(draftTimes), pageCount.Load(), firstDraft.Sub(started).Round(time.Millisecond), foreground.Sub(reviewAt).Round(time.Millisecond),
		queueWait[(len(queueWait)*95-1)/100], draftTimes[(len(draftTimes)*95-1)/100], time.Since(started).Round(time.Millisecond))
}
