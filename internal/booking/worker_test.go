package booking

import (
	"context"
	"testing"
	"time"
)

type testProcessor struct {
	read  func(context.Context, Source) (string, error)
	draft func(context.Context, Source, string) (string, error)
}

func (p testProcessor) Read(ctx context.Context, source Source) (string, error) {
	return p.read(ctx, source)
}

func (p testProcessor) Draft(ctx context.Context, source Source, evidenceID string) (string, error) {
	return p.draft(ctx, source, evidenceID)
}

func TestWorkerRestartsBetweenStagesWithoutReadingAgain(t *testing.T) {
	s, ctx := testStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	job := submitFixture(t, ctx, s, "shop-a", now)
	readCalls := 0
	processor := testProcessor{
		read: func(_ context.Context, source Source) (string, error) {
			readCalls++
			if source != job.Source {
				t.Fatalf("unexpected source: %+v", source)
			}
			return "evidence-1", nil
		},
		draft: func(_ context.Context, source Source, evidenceID string) (string, error) {
			if source != job.Source || evidenceID != "evidence-1" {
				t.Fatalf("invalid draft input: %+v, %q", source, evidenceID)
			}
			return "draft-1", nil
		},
	}
	worker := NewWorker(s, processor)
	worker.now = func() time.Time { return now }
	if didWork, err := worker.RunOne(ctx, "shop-a"); !didWork || err != nil {
		t.Fatalf("read stage: %t, %v", didWork, err)
	}
	next := NewWorker(NewStore(s.jobs.Database()), processor)
	next.now = worker.now
	if didWork, err := next.RunOne(ctx, "shop-a"); !didWork || err != nil {
		t.Fatalf("draft stage: %t, %v", didWork, err)
	}
	saved, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil || saved.Status != StatusCompleted || saved.DraftID != "draft-1" || readCalls != 1 {
		t.Fatalf("expected durable results, OCR calls %d, got %+v, %v", readCalls, saved, err)
	}
}

func TestWorkerLimitsProviderRetries(t *testing.T) {
	s, ctx := testStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	job := submitFixture(t, ctx, s, "shop-a", now)
	calls := 0
	worker := NewWorker(s, testProcessor{
		read: func(context.Context, Source) (string, error) {
			calls++
			return "", &ProcessingError{Code: "provider_rate_limited", Retryable: true}
		},
	})
	worker.now = func() time.Time { return now }
	for range 4 {
		if _, err := worker.RunOne(ctx, "shop-a"); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
	}
	saved, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil || calls != 3 || saved.Status != StatusNeedsAction ||
		saved.Events[len(saved.Events)-1].Reason != "provider_rate_limited" {
		t.Fatalf("expected three attempts then action needed, calls %d, got %+v, %v", calls, saved, err)
	}
}
