package booking

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const processCrashCheckpoint = "booking fixture entered its second OCR request"

func TestBookingWorkerRecoversAfterProcessKill(t *testing.T) {
	if mode := os.Getenv("BOOKING_CRASH_FIXTURE_MODE"); mode != "" {
		runCrashFixtureWorker(t, mode)
		return
	}
	for _, binary := range []string{"pdfinfo", "pdfseparate"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s is required for the PDF crash fixture", binary)
		}
	}
	store, ctx := testStore(t)
	waitForLease := os.Getenv("BOOKING_TEST_WAIT_FOR_WORKER_LEASE") == "1"
	if waitForLease {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(t.Context(), stageLease+30*time.Second)
		defer cancel()
	}
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	scratch := t.TempDir()
	worker := func(mode string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBookingWorkerRecoversAfterProcessKill$", "-test.v")
		cmd.Env = append(os.Environ(), "TMPDIR="+scratch, "BOOKING_CRASH_FIXTURE_MODE="+mode, "BOOKING_CRASH_FIXTURE_DB="+store.jobs.Database().Name())
		return cmd
	}
	first := worker("block")
	stdout, err := first.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	first.Stderr = &stderr
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	finished := false
	defer func() {
		if !finished {
			_ = first.Process.Kill()
			_ = first.Wait()
		}
	}()
	scanner := bufio.NewScanner(stdout)
	var firstOutput []string
	for scanner.Scan() {
		if line := scanner.Text(); line == processCrashCheckpoint {
			break
		} else {
			firstOutput = append(firstOutput, line)
		}
	}
	if scanner.Text() != processCrashCheckpoint {
		err := first.Wait()
		finished = true
		t.Fatalf("worker never reached the in-flight page: %v, %v, %s\n%s", err, scanner.Err(), strings.Join(firstOutput, "\n"), &stderr)
	}
	stalled, err := store.Get(ctx, "shop-a", job.ID)
	if err != nil || stalled.Status != StatusRunning || stalled.Stage != StageEvidence || stalled.LeaseUntil == nil {
		t.Fatalf("expected active checkpointed worker: %+v, %v", stalled, err)
	}
	if count, err := store.pageCollection().CountDocuments(ctx, bson.M{"shopid": "shop-a"}); err != nil || count != 1 {
		t.Fatalf("first page was not persisted before termination: %d, %v", count, err)
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var killed *exec.ExitError
	err = first.Wait()
	finished = true
	if !errors.As(err, &killed) {
		t.Fatalf("the original process did not terminate as expected: %v", err)
	}
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
		t.Fatalf("the crashed worker left named PDF scratch files: %d, %v", len(entries), err)
	}
	if _, err := store.Claim(ctx, "shop-a", stalled.LeaseUntil.Add(-time.Millisecond), stageLease); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a replacement claimed an unexpired lease: %v", err)
	}
	second := worker("recover")
	if waitForLease {
		timer := time.NewTimer(time.Until(*stalled.LeaseUntil))
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	} else {
		second.Env = append(second.Env, "BOOKING_CRASH_FIXTURE_AT="+stalled.LeaseUntil.Format(time.RFC3339Nano))
	}
	if output, err := second.CombinedOutput(); err != nil {
		t.Fatalf("replacement worker failed: %v\n%s", err, output)
	}
	result, err := store.Get(ctx, "shop-a", job.ID)
	if err != nil || result.Status != StatusCompleted || result.EvidenceID == "" || result.DraftID == "" {
		t.Fatalf("job did not recover: %+v, %v", result, err)
	}
	if err := store.Advance(ctx, Lease{Job: stalled}, "late-stale-result", stalled.LeaseUntil.Add(time.Second)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("the stopped worker's old lease could still publish: %v", err)
	}
	evidence, err := store.GetEvidence(ctx, "shop-a", result.EvidenceID)
	if err != nil || len(evidence.Pages) != 2 || evidence.Pages[0].ReadID == "" || evidence.Pages[1].ReadID == "" || evidence.Pages[0].ReadID == evidence.Pages[1].ReadID {
		t.Fatalf("replayed evidence lost page identity: %+v, %v", evidence, err)
	}
	draft, err := store.GetDraft(ctx, "shop-a", result.DraftID)
	if err != nil || draft.State != DraftReady {
		t.Fatalf("could not open the restored draft: %+v, %v", draft, err)
	}
	if count, err := store.draftsCollection().CountDocuments(ctx, bson.M{"shopid": "shop-a"}); err != nil || count != 1 {
		t.Fatalf("expected exactly one draft: %d, %v", count, err)
	}
	expired := 0
	for _, event := range result.Events {
		if event.Reason == "lease_expired" && event.Stage == StageEvidence {
			expired++
		}
	}
	if expired != 1 {
		t.Fatalf("restart missing from the persisted timeline: %+v", result.Events)
	}
	t.Logf("process %d terminated during page 2; process %d reused page 1, read page 2 once and published one draft", first.Process.Pid, second.Process.Pid)
}

func runCrashFixtureWorker(t *testing.T, mode string) {
	t.Helper()
	ctx := t.Context()
	db := os.Getenv("BOOKING_CRASH_FIXTURE_DB")
	id, found := strings.CutPrefix(db, "booking_test_")
	if _, err := uuid.Parse(id); !found || err != nil || (mode != "block" && mode != "recover") {
		t.Fatal("run the crash worker against the test fixture database only")
	}
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(bookingTestMongoURI(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	store := NewStore(client.Database(db))
	bill := testPDF()
	calls := 0
	reader := EvidenceReader{Store: store, Model: "process-crash-fixture",
		Manifest: func(_ context.Context, source Source) (Manifest, error) {
			return Manifest{Source: source, Pages: []BlobPage{{ID: "two-page-pdf"}}}, nil
		},
		Fetch: func(context.Context, string, BlobPage) (Media, error) {
			return Media{Type: "application/pdf", Data: bill}, nil
		},
		Extract: func(ctx context.Context, _ Media) (ExtractedPage, error) {
			calls++
			if mode == "block" && calls == 2 {
				fmt.Println(processCrashCheckpoint)
				<-ctx.Done()
				return ExtractedPage{}, ctx.Err()
			}
			return fixtureExtractedPage(), nil
		},
	}
	drafts := DraftService{Store: store, Advise: func(_ context.Context, _ string, b shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		return shopbrain.BookingAdvice{Source: shopbrain.BookingHistory, Lines: []shopbrain.BookingLine{
			{Code: "5100", Side: "D", AmountSatang: b.TotalSatang}, {Code: "1100", Side: "C", AmountSatang: b.TotalSatang},
		}}, nil
	}}
	worker := NewWorker(store, testProcessor{read: reader.Read, draft: drafts.Draft})
	if value := os.Getenv("BOOKING_CRASH_FIXTURE_AT"); mode == "recover" && value != "" {
		at, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			t.Fatal(err)
		}
		worker.now = func() time.Time { return at }
	}
	if ran, err := worker.RunOne(ctx, "shop-a"); !ran || err != nil || mode == "block" {
		t.Fatalf("unexpected OCR stage result: %v, %v", ran, err)
	}
	if calls != 1 {
		t.Fatalf("the replacement called OCR %d times, expected only the uncommitted page", calls)
	}
	if ran, err := worker.RunOne(ctx, "shop-a"); !ran || err != nil {
		t.Fatalf("draft stage did not complete: %v, %v", ran, err)
	}
}
