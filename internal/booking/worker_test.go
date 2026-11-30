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

func TestWorkerContinuesCheckpointedPagesWithoutUsingRetryBudget(t *testing.T) {
	s, ctx := testStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	job := submitFixture(t, ctx, s, "shop-a", now)
	calls := 0
	worker := NewWorker(s, testProcessor{
		read: func(context.Context, Source) (string, error) {
			calls++
			if calls <= 4 {
				return "", ErrMorePages
			}
			return "complete-evidence", nil
		},
	})
	worker.now = func() time.Time { return now }
	for i := 0; i < 5; i++ {
		if ran, err := worker.RunOne(ctx, "shop-a"); !ran || err != nil {
			t.Fatalf("stage continuation %d: %t, %v", i, ran, err)
		}
		now = now.Add(time.Minute)
	}
	saved, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil || saved.Stage != StageDraft || saved.EvidenceID != "complete-evidence" || calls != 5 {
		t.Fatalf("failed to finish reading: %+v, %v, calls %d", saved, err, calls)
	}
}

func TestEvidenceDispatchRotatesShopsAndLeavesDraftStagesReady(t *testing.T) {
	s, ctx := testStore(t)
	now := time.Now().UTC()
	a := submitFixture(t, ctx, s, "shop-a", now)
	b := submitFixture(t, ctx, s, "shop-b", now)
	if _, err := s.Submit(ctx, Source{ShopID: "shop-a", GroupID: "second", Version: fixtureVersion}, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	var sequence []string
	worker := NewWorker(s, testProcessor{
		read: func(_ context.Context, source Source) (string, error) {
			sequence = append(sequence, source.ShopID)
			return "evidence-for-" + source.GroupID, nil
		},
		draft: func(context.Context, Source, string) (string, error) {
			t.Fatal("OCR pilot picked up a draft stage")
			return "", nil
		},
	})
	dispatch := stageDispatcher{worker: worker, stage: StageEvidence}
	for i := 0; i < 3; i++ {
		if ran, err := dispatch.run(ctx); !ran || err != nil {
			t.Fatalf("dispatch %d: %t %v", i, ran, err)
		}
	}
	if len(sequence) != 3 || sequence[0] != "shop-a" || sequence[1] != "shop-b" || sequence[2] != "shop-a" {
		t.Fatalf("unfair turn order: %v", sequence)
	}
	if ran, err := dispatch.run(ctx); ran || err != nil {
		t.Fatalf("drafts should not count as OCR work: %t %v", ran, err)
	}
	for _, original := range []Job{a, b} {
		saved, err := s.Get(ctx, original.Source.ShopID, original.ID)
		if err != nil || saved.Stage != StageDraft || saved.Status != StatusQueued {
			t.Fatalf("completed OCR did not leave a ready draft stage: %+v %v", saved, err)
		}
	}
}

func TestBookingDispatchProcessesTheDraftAfterEvidence(t *testing.T) {
	s, ctx := testStore(t)
	job := submitFixture(t, ctx, s, "shop-a", time.Now())
	var stages []Stage
	worker := NewWorker(s, testProcessor{
		read: func(context.Context, Source) (string, error) {
			stages = append(stages, StageEvidence)
			return "evidence-1", nil
		},
		draft: func(_ context.Context, _ Source, evidenceID string) (string, error) {
			if evidenceID != "evidence-1" {
				t.Fatalf("unexpected downstream evidence %q", evidenceID)
			}
			stages = append(stages, StageDraft)
			return "draft-1", nil
		},
	})
	dispatch := stageDispatcher{worker: worker}
	for range 2 {
		if ran, err := dispatch.run(ctx); !ran || err != nil {
			t.Fatalf("dispatch: %t %v", ran, err)
		}
	}
	saved, err := s.Get(ctx, job.Source.ShopID, job.ID)
	if err != nil || len(stages) != 2 || stages[0] != StageEvidence || stages[1] != StageDraft ||
		saved.Status != StatusCompleted || saved.DraftID != "draft-1" {
		t.Fatalf("job did not finish after evidence and draft: %+v %v, stages %v", saved, err, stages)
	}
}
