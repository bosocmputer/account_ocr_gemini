package booking

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"go.mongodb.org/mongo-driver/bson"
)

func TestReviewedSourceRecalculatesDraftWithConfirmedFacts(t *testing.T) {
	store, ctx := testStore(t)
	job, evidenceID := bookingEvidenceFixture(t, store, ctx, "OCT-01")
	lease, err := store.Claim(ctx, job.Source.ShopID, time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Advance(ctx, lease, evidenceID, time.Now()); err != nil {
		t.Fatal(err)
	}
	var advised shopbrain.BookingBill
	drafter := DraftService{Store: store, Advise: func(_ context.Context, _ string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		advised = bill
		return shopbrain.BookingAdvice{Source: shopbrain.BookingHistory, Lines: []shopbrain.BookingLine{
			{Code: "cash", Side: "C", AmountSatang: 10700}, {Code: "expense", Side: "D", AmountSatang: 10700},
		}}, nil
	}}
	failDraft := false
	worker := NewWorker(store, testProcessor{draft: func(ctx context.Context, job Job) (string, error) {
		if failDraft {
			return "", &ProcessingError{Code: "test_provider_failure"}
		}
		return drafter.Draft(ctx, job)
	}})
	run := func() Job {
		t.Helper()
		if ran, err := worker.RunOne(ctx, job.Source.ShopID); !ran || err != nil {
			t.Fatalf("run worker: %t %v", ran, err)
		}
		current, err := store.Get(ctx, job.Source.ShopID, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	current := run()
	total, vat := int64(10700), int64(700)
	review := SourceReview{Actor: "operator", At: time.Now().UTC(), Facts: SourceFacts{
		Number: "CONFIRMED", Date: "2026-10-17", Seller: "Reviewed Seller", Total: &total, VAT: &vat,
	}}
	if _, err := store.saveSourceReview(ctx, job.Source, current.Revision-1, review); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale review should conflict, got %v", err)
	}
	queued, err := store.saveSourceReview(ctx, job.Source, current.Revision, review)
	if err != nil || queued.SourceReview == nil || queued.Status != StatusQueued {
		t.Fatalf("review did not queue the existing draft: %+v %v", queued, err)
	}
	duplicate, err := store.saveSourceReview(ctx, job.Source, current.Revision, review)
	if err != nil || duplicate.Revision != queued.Revision {
		t.Fatalf("a retry changed the job: %+v %v", duplicate, err)
	}
	failDraft = true
	failed := run()
	prior, err := store.documentDraft(ctx, failed, "")
	if err != nil || prior.Version != 1 || !hasUnappliedSourceReview(failed, prior) {
		t.Fatalf("a failed recalculation should retain the previous draft: %+v %v", prior, err)
	}
	// A save can pass the HTTP checks before the new review, then lose its
	// revision check after recalculation fails and leaves the same draft head.
	attempt := SaveAttempt{ID: "stale-reservation", DocumentID: prior.DocumentID, DraftID: prior.ID,
		DraftVersion: prior.Version, DocNo: "PV-1", State: SaveAwaiting, StartedAt: time.Now().UTC()}
	if _, reserved, err := store.reserveSave(ctx, current, prior, attempt); reserved || !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("the earlier draft must not acquire a reservation: reserved=%t err=%v", reserved, err)
	}
	staleRetry, err := store.saveSourceReview(ctx, job.Source, queued.Revision, review)
	if err != nil || staleRetry.Revision != failed.Revision {
		t.Fatalf("a delayed duplicate should not start another recalculation: %+v %v", staleRetry, err)
	}
	failDraft = false
	retry, err := store.saveSourceReview(ctx, job.Source, failed.Revision, review)
	if err != nil || retry.Status != StatusQueued || retry.Revision <= failed.Revision {
		t.Fatalf("a fresh retry should requeue: %+v %v", retry, err)
	}
	current = run()
	repeated, err := store.saveSourceReview(ctx, job.Source, current.Revision, review)
	if err != nil || repeated.Revision != current.Revision {
		t.Fatalf("submitting a successfully applied review should reuse the draft: %+v %v", repeated, err)
	}
	draft, err := store.documentDraft(ctx, current, "")
	if err != nil || draft.Version != 2 || hasUnappliedSourceReview(current, draft) || draft.SourceReview == nil || draft.SourceReview.Actor != "operator" ||
		draft.Number != "CONFIRMED" || advised.Date != "2026-10-17" || advised.SellerName != "Reviewed Seller" ||
		advised.TotalSatang != total || observedSatang(advised.VATSatang) != vat || draft.EvidenceID != evidenceID {
		t.Fatalf("draft did not use the confirmed facts and retained evidence: %+v; advice input %+v; error %v", draft, advised, err)
	}
}

func TestCatalogReviewChecksBookedAndFileVersion(t *testing.T) {
	store, ctx := testStore(t)
	rows := store.jobs.Database().Collection("fixture_sources")
	catalog := NewCatalog(rows, "blob.example")
	const shopID = "review-shop"
	const groupID = "review-group"
	_, err := rows.InsertOne(ctx, bson.M{"shopid": shopID, "guidfixed": groupID, "imagereferences": []BlobPage{
		{ID: "file-1", URL: "https://blob.example/dev/review-shop/receipt.pdf"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	sources, err := catalog.Resolve(ctx, shopID, []string{groupID})
	if err != nil {
		t.Fatal(err)
	}
	source := sources[groupID]
	if err := catalog.CheckReviewable(ctx, source); err != nil {
		t.Fatalf("valid source was rejected: %v", err)
	}
	stale := source
	stale.Version = fixtureVersion
	if err := catalog.CheckReviewable(ctx, stale); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("stale file version must fail: %v", err)
	}
	_, err = rows.UpdateOne(ctx, bson.M{"guidfixed": groupID}, bson.M{"$set": bson.M{"references": bson.A{bson.M{"guidfixed": "journal-1"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.CheckReviewable(ctx, source); !errors.Is(err, ErrLedgerExists) {
		t.Fatalf("booked source must be read only: %v", err)
	}
}
