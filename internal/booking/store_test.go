package booking

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const fixtureVersion = "7850bb3764ace641d2dffc43bbc82eb6641229575389895b3df60f5098ce7ea5"

func bookingTestMongoURI(t *testing.T) string {
	t.Helper()
	uri := os.Getenv("BOOKING_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("BOOKING_TEST_MONGO_URI is unset")
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "mongodb" || net.ParseIP(parsed.Hostname()) == nil ||
		!net.ParseIP(parsed.Hostname()).IsLoopback() || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" {
		t.Fatal("use a disposable MongoDB on a loopback IP")
	}
	return uri
}

func testStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	uri := bookingTestMongoURI(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("booking_test_" + uuid.NewString())
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := db.Drop(cleanup); err != nil {
			t.Errorf("drop fixture: %v", err)
		}
		if err := client.Disconnect(cleanup); err != nil {
			t.Errorf("close fixture: %v", err)
		}
	})
	store := NewStore(db)
	if err := store.EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	return store, ctx
}

func submitFixture(t *testing.T, ctx context.Context, s *Store, shop string, now time.Time) Job {
	t.Helper()
	job, err := s.Submit(ctx, Source{ShopID: shop, GroupID: "images-1", Version: fixtureVersion}, now)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestSubmitSameVersionReturnsSameJob(t *testing.T) {
	s, ctx := testStore(t)
	now := time.Now().UTC()
	source := Source{ShopID: "shop-a", GroupID: "images-1", Version: fixtureVersion}
	var done sync.WaitGroup
	jobs := make(chan Job, 12)
	for range cap(jobs) {
		done.Go(func() {
			job, err := s.Submit(ctx, source, now)
			if err != nil {
				t.Error(err)
				return
			}
			jobs <- job
		})
	}
	done.Wait()
	close(jobs)

	var id string
	for job := range jobs {
		if id == "" {
			id = job.ID
		}
		if job.ID != id || job.Status != StatusQueued || len(job.Events) != 1 {
			t.Fatalf("expected one unchanged queued job, got %+v", job)
		}
	}
	other := submitFixture(t, ctx, s, "shop-b", now)
	if other.ID == id {
		t.Fatal("a second shop received the first shop's job")
	}
	if _, err := s.Get(ctx, "shop-b", id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-shop lookup: %v", err)
	}
}

func TestResumeKeepsCompletedStages(t *testing.T) {
	s, ctx := testStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	job := submitFixture(t, ctx, s, "shop-a", now)
	lease, err := s.Claim(ctx, job.Source.ShopID, now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	startDraft := now.Add(time.Second)
	if err := s.Advance(ctx, lease, "evidence-1", startDraft); err != nil {
		t.Fatal(err)
	}

	restarted := NewStore(s.jobs.Database())
	drafting, err := restarted.Claim(ctx, "shop-a", startDraft, time.Minute)
	if err != nil || drafting.Job.Stage != StageDraft || drafting.Job.EvidenceID != "evidence-1" {
		t.Fatalf("worker did not start at saved evidence: %+v, %v", drafting.Job, err)
	}
	resumeAt := startDraft.Add(time.Minute)
	resumed, err := restarted.Claim(ctx, "shop-a", resumeAt, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Job.ID != job.ID || resumed.Job.Stage != StageDraft || resumed.Job.EvidenceID != "evidence-1" {
		t.Fatalf("recovered the wrong stage: %+v", resumed.Job)
	}
	if err := restarted.Advance(ctx, resumed, "draft-1", resumeAt); err != nil {
		t.Fatal(err)
	}
	saved, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Status != StatusCompleted || saved.DraftID != "draft-1" || len(saved.Events) != 6 {
		t.Fatalf("incomplete history: %+v", saved)
	}
	for i, e := range saved.Events {
		if e.Sequence != int64(i+1) {
			t.Fatalf("event %d has out-of-order sequence %d", i, e.Sequence)
		}
	}
}

func TestExpiredLeaseCannotCommit(t *testing.T) {
	s, ctx := testStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	job := submitFixture(t, ctx, s, "shop-a", now)
	first, err := s.Claim(ctx, "shop-a", now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	expiry := now.Add(time.Minute)
	if err := s.Advance(ctx, first, "expired-result", expiry); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired worker wrote evidence: %v", err)
	}
	second, err := s.Claim(ctx, "shop-a", expiry, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if first.Job.Attempt == second.Job.Attempt {
		t.Fatal("claim reused a worker's attempt")
	}
	if err := s.Advance(ctx, first, "late-result", expiry); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("old lease wrote after re-claim: %v", err)
	}
	actual, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil || actual.EvidenceID != "" || actual.Stage != StageEvidence {
		t.Fatalf("late result changed the job: %+v, %v", actual, err)
	}
}

func TestBookingRetryWaitsAndKeepsReason(t *testing.T) {
	s, ctx := testStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	job := submitFixture(t, ctx, s, "shop-a", now)
	lease, err := s.Claim(ctx, "shop-a", now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	retryAt := now.Add(10 * time.Second)
	if err := s.Defer(ctx, lease, "provider_rate_limited", now, retryAt); err != nil {
		t.Fatal(err)
	}
	waiting, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil || waiting.Status != StatusRetryWait || waiting.Events[2].Reason != "provider_rate_limited" {
		t.Fatalf("missing retry detail: %+v, %v", waiting, err)
	}
	if _, err := s.Claim(ctx, "shop-a", retryAt.Add(-time.Millisecond), time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("worker claimed a retry before it was due: %v", err)
	}
	if _, err := s.Claim(ctx, "shop-a", retryAt, time.Minute); err != nil {
		t.Fatalf("due retry was not claimable: %v", err)
	}
}
