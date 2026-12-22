package booking

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
)

func TestDraftOnlyPilotRejectsNewSaveReservations(t *testing.T) {
	h := Handlers{
		Store: &Store{},
		Authorize: func(context.Context, string, string) error {
			return nil
		},
		ReviewActor: func(context.Context, string) (string, error) { return "accountant", nil },
		Ledger: func(context.Context, string, string) ([]LedgerJournal, error) {
			t.Fatal("draft-only mode looked up a journal while reserving a save")
			return nil, nil
		},
		DisablePosting: true,
	}
	router := gin.New()
	h.Register(router.Group("/billscan/api/v1/booking"))
	body := `{"shopid":"shop-a","action":"begin_save","expected_version":1,"journal":{}}`
	path := "/jobs/job-a/documents/doc-a/actions"
	if r := requestBooking(router, http.MethodPost, path, "accountant", body); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "booking_post_disabled") {
		t.Fatalf("draft-only pilot accepted a save reservation: %d %s", r.Code, r.Body)
	}
	if r := requestBooking(router, http.MethodPost, path, "", body); r.Code != http.StatusUnauthorized {
		t.Fatalf("the posting switch bypassed authorization: %d %s", r.Code, r.Body)
	}
}

func TestJournalProofPreservesReservationsWhenLegacyWithholdingTotalMatches(t *testing.T) {
	journal := LedgerJournal{
		DocNo: "PV001", BookCode: "PV", DocDate: time.Date(2026, 11, 26, 7, 0, 0, 0, time.UTC),
		WHT: []LedgerWHT{{Details: []LedgerWHTLine{{Amount: 1.15}, {Amount: 1.85}}}},
	}
	want, err := journalProof(journal)
	if err != nil {
		t.Fatal(err)
	}
	for _, amount := range []float64{0, 3, 3.01, 3.004, -3} {
		journal.WHT[0].LegacyAmount = &amount
		got, err := journalProof(journal)
		if amount == 0 || amount == 3 {
			if err != nil || got != want {
				t.Fatalf("equivalent header total changed a saved reservation: %v", err)
			}
		} else if err != ErrLedgerMismatch {
			t.Fatalf("accepted conflicting header total %v: %v", amount, err)
		}
	}
}

func TestNewReferenceProofKeepsLegacyReservationDigest(t *testing.T) {
	date := time.Date(2026, 11, 26, 7, 0, 0, 0, time.UTC)
	journal := LedgerJournal{DocNo: "PV001", BookCode: "PV", DocDate: date}
	oldProof, err := journalProof(journal)
	if err != nil {
		t.Fatal(err)
	}
	journal.ExternalRef, journal.ExternalRefDate = "INV-1", &date
	proof, err := journalProof(journal)
	legacy := SaveAttempt{Proof: oldProof}
	current := SaveAttempt{Proof: proof, ReferenceProof: journalReferenceProof(journal)}
	journal.ExternalRef = "INV-2"
	other := journalReferenceProof(journal)
	if err != nil || !legacy.matchesProof(proof, other) || current.matchesProof(proof, other) {
		t.Fatalf("legacy and new attempts did not enforce their respective reference checks: %v", err)
	}
}

func TestBookingTaxChecksUseExactVatAndWithholdingTotals(t *testing.T) {
	vat, wht := int64(700), int64(300)
	draft := Draft{VAT: TaxReview{AmountSatang: &vat}, WHT: TaxReview{AmountSatang: &wht}}
	journal := LedgerJournal{VAT: []LedgerVAT{{Amount: 7.01}, {Amount: -0.01}}, WHT: []LedgerWHT{{Details: []LedgerWHTLine{{Amount: 1.1}, {Amount: 1.9}}}}}
	if checks, err := journalTaxChecks(journal, draft); err != nil || len(checks) != 0 {
		t.Fatalf("matching signed VAT and multi-line withholding should pass: %+v, %v", checks, err)
	}
	journal.WHT[0].Details[1].Amount = 1.89
	if checks, err := journalTaxChecks(journal, draft); err != nil || len(checks) != 1 || checks[0].State != "different" || checks[0].Entered != 299 {
		t.Fatalf("expected one-satang difference to require review: %+v, %v", checks, err)
	}
}

func TestBookingRequiresReviewOfEstimatedVATEvenWhenFormMatches(t *testing.T) {
	estimated := int64(4579)
	draft := Draft{Advice: shopbrain.BookingAdvice{EstimatedVAT: &estimated}, VAT: TaxReview{State: DraftInformation, AmountObservation: ObservationMissing}}
	for _, tc := range []struct {
		amount float64
		satang int64
	}{{0, 0}, {45.79, 4579}} {
		checks, err := journalTaxChecks(LedgerJournal{VAT: []LedgerVAT{{Amount: tc.amount}}}, draft)
		if err != nil || len(checks) != 1 || checks[0].State != "estimated" || checks[0].Observed != nil ||
			checks[0].Estimated == nil || *checks[0].Estimated != estimated || checks[0].Entered != tc.satang {
			t.Fatalf("estimate lost or represented as an observed VAT amount: %+v, %v", checks, err)
		}
	}
}

func TestBackgroundReconciliationConfirmsPostedJournalWithoutBrowser(t *testing.T) {
	s, ctx := testStore(t)
	job := submitFixture(t, ctx, s, "shop-a", time.Now())
	now := time.Now().UTC().Truncate(time.Millisecond)
	due := now.Add(-time.Second)
	ledgerRow := LedgerJournal{ID: "journal-a", CreatedAt: now, DocNo: "PV001", BookCode: "PV", DocDate: now, DocumentRef: job.Source.GroupID}
	proof, err := journalProof(ledgerRow)
	if err != nil {
		t.Fatal(err)
	}
	attempt := SaveAttempt{ID: "reservation", DocumentID: "doc-a", Proof: proof, State: SaveAwaiting, Actor: "accountant", DocNo: ledgerRow.DocNo,
		StartedAt: now.Add(-time.Minute), ReconcileAfter: &due}
	if _, err := s.jobs.UpdateOne(ctx, jobScope("shop-a", job.ID), bson.M{"$set": bson.M{"status": StatusCompleted, "stage": StageDraft, "save_attempts": []SaveAttempt{attempt}}}); err != nil {
		t.Fatal(err)
	}
	reads, invalidations := 0, 0
	var visibleJournal *LedgerJournal
	linked := false
	h := Handlers{Store: NewStore(s.jobs.Database()), JournalLinked: func(context.Context, Source, string, string) (bool, error) { return linked, nil }, Ledger: func(_ context.Context, shop, number string) ([]LedgerJournal, error) {
		reads++
		if shop != "shop-a" || number != ledgerRow.DocNo {
			t.Fatalf("read the wrong ledger scope: %s %s", shop, number)
		}
		if visibleJournal == nil {
			return nil, nil
		}
		return []LedgerJournal{*visibleJournal}, nil
	}, OnLedgerConfirmed: func(shop string) {
		if shop != "shop-a" {
			t.Fatalf("wrong invalidation scope: %q", shop)
		}
		invalidations++
	}}
	if err := h.reconcileDueSaves(ctx, now); err != nil {
		t.Fatal(err)
	}
	partlyVisible := ledgerRow
	partlyVisible.BookCode = "PENDING"
	visibleJournal = &partlyVisible
	if err := h.reconcileDueSaves(ctx, now); err != nil {
		t.Fatal(err)
	}
	if reads != 1 || invalidations != 0 {
		t.Fatalf("queue immediately repeated an inconclusive lookup: reads %d, invalidations %d", reads, invalidations)
	}
	if err := h.reconcileDueSaves(ctx, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	stillPending, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil || stillPending.saveFor(attempt.DocumentID).State != SaveAwaiting || invalidations != 0 {
		t.Fatalf("partially visible journal should stay pending: %+v, %v", stillPending, err)
	}
	oldJournal := ledgerRow
	oldJournal.CreatedAt = attempt.StartedAt.Add(-time.Second)
	oldJournal.UpdatedAt = now
	visibleJournal = &oldJournal
	if err := h.reconcileDueSaves(ctx, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	stillPending, err = s.Get(ctx, "shop-a", job.ID)
	if err != nil || stillPending.saveFor(attempt.DocumentID).State != SaveAwaiting || invalidations != 0 {
		t.Fatalf("a preexisting matching journal was mistaken for this save: %+v, %v", stillPending, err)
	}
	unknownCreation := ledgerRow
	unknownCreation.CreatedAt = time.Time{}
	unknownCreation.UpdatedAt = now
	visibleJournal = &unknownCreation
	if err := h.reconcileDueSaves(ctx, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	stillPending, err = s.Get(ctx, "shop-a", job.ID)
	if err != nil || stillPending.saveFor(attempt.DocumentID).State != SaveAwaiting || invalidations != 0 {
		t.Fatalf("an edit timestamp alone cannot prove a new posting: %+v, %v", stillPending, err)
	}
	visibleJournal = &ledgerRow
	if err := h.reconcileDueSaves(ctx, now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	stillPending, err = s.Get(ctx, "shop-a", job.ID)
	if err != nil || stillPending.saveFor(attempt.DocumentID).State != SaveAwaiting || invalidations != 0 {
		t.Fatal("GL became visible before the reverse image link")
	}
	linked = true
	if err := h.reconcileDueSaves(ctx, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	result, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := result.saveFor(attempt.DocumentID)
	last := result.Events[len(result.Events)-1]
	if got == nil || got.State != SaveConfirmed || got.JournalID != ledgerRow.ID || got.Actor != attempt.Actor || reads != 6 || invalidations != 1 || last.Reason != "save_confirmed" || last.Actor != "ระบบ" {
		t.Fatalf("background verification did not preserve the reservation and audit trail: %+v, %+v, reads %d, invalidations %d", got, last, reads, invalidations)
	}
}

func TestBookingRecoversSaveAfterMissingResponse(t *testing.T) {
	s, ctx := testStore(t)
	job, evidenceID := bookingEvidenceFixture(t, s, ctx, "S-01")
	lease, err := s.Claim(ctx, "shop-a", time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(ctx, lease, evidenceID, time.Now()); err != nil {
		t.Fatal(err)
	}
	drafter := DraftService{Store: s, Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		return shopbrain.BookingAdvice{Source: shopbrain.BookingRule, Lines: []shopbrain.BookingLine{
			{Code: "500", Side: "D", AmountSatang: 10700}, {Code: "200", Side: "C", AmountSatang: 10700},
		}}, nil
	}}
	if ran, err := NewWorker(s, testProcessor{draft: drafter.Draft}).RunOne(ctx, "shop-a"); !ran || err != nil {
		t.Fatalf("create draft: %t %v", ran, err)
	}
	ledger := s.jobs.Database().Collection("fixture_canonical_journals")
	refreshes := 0
	linked := false
	newRouter := func(disablePosting bool) *gin.Engine {
		router := gin.New()
		Handlers{
			Store:          NewStore(s.jobs.Database()),
			DisablePosting: disablePosting,
			Authorize: func(_ context.Context, token, shop string) error {
				if shop != "shop-a" || (token != "shop-a" && token != "accountant-a" && token != "accountant-b") {
					return ErrForbidden
				}
				return nil
			},
			Resolve: func(context.Context, string, []string) (map[string]Source, error) {
				return map[string]Source{job.Source.GroupID: job.Source}, nil
			},
			ReviewActor: func(_ context.Context, token string) (string, error) { return token, nil },
			ReviewAccounts: func(context.Context, string) ([]shopbrain.Account, error) {
				t.Error("locked draft consulted the chart of accounts")
				return nil, nil
			},
			Ledger: NewJournalReader(ledger).FindByNumber,
			JournalLinked: func(_ context.Context, source Source, id, no string) (bool, error) {
				return linked && source == job.Source && id == "fixed-guid" && no != "", nil
			},
			OnLedgerConfirmed: func(shop string) {
				if shop != "shop-a" {
					t.Errorf("invalidated another shop: %s", shop)
				}
				refreshes++
			},
		}.Register(router.Group("/billscan/api/v1/booking"))
		return router
	}
	router := newRouter(false)
	prefix := "/jobs/" + job.ID
	var draft Draft
	rec := requestBooking(router, "GET", prefix+"/draft?shopid=shop-a", "shop-a", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &draft); rec.Code != http.StatusOK || err != nil || draft.DocumentID == "" {
		t.Fatalf("draft: %d %s %v", rec.Code, rec.Body, err)
	}
	path := prefix + "/documents/" + draft.DocumentID
	at := time.Date(2026, 11, 26, 7, 0, 0, 0, time.UTC)
	vatType, vatTotal := 0, 107.0
	journal := LedgerJournal{
		DocNo: "PV001", DocumentRef: job.Source.GroupID, DocDate: at, BookCode: "PV",
		ExternalRef: "INV-ORIGINAL", ExternalRefDate: &at,
		Lines: []LedgerLine{{Code: "500", Debit: 107}, {Code: "200", Credit: 107}},
		VAT:   []LedgerVAT{{Number: "S-01", Date: at, Base: 100, Rate: 7, Amount: 7, CalcType: &vatType, TotalAmount: &vatTotal}},
		WHT:   []LedgerWHT{{Number: "WH1", Date: at, Details: []LedgerWHTLine{{Base: 100, Rate: 3, Amount: 3}}}},
	}
	makeRequest := func(draftVersion int, journal LedgerJournal, acknowledged bool) string {
		raw, err := json.Marshal(map[string]any{"shopid": "shop-a", "action": "begin_save", "expected_version": draftVersion, "journal": journal, "tax_review_acknowledged": acknowledged})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if withoutAck := requestBooking(router, "POST", path+"/actions", "shop-a", makeRequest(1, journal, false)); withoutAck.Code != http.StatusUnprocessableEntity || !strings.Contains(withoutAck.Body.String(), "tax_review_required") {
		t.Fatalf("unreviewed tax amounts can create a save reservation: %d %s", withoutAck.Code, withoutAck.Body)
	}
	request := makeRequest(1, journal, true)
	type reservationReply struct {
		actor   string
		status  int
		attempt SaveAttempt
		err     error
	}
	replies := make(chan reservationReply, 2)
	for _, actor := range []string{"accountant-a", "accountant-b"} {
		go func() {
			response := requestBooking(router, "POST", path+"/actions", actor, request)
			reply := reservationReply{actor: actor, status: response.Code}
			reply.err = json.Unmarshal(response.Body.Bytes(), &reply.attempt)
			replies <- reply
		}()
	}
	winner, returning := <-replies, <-replies
	if winner.status == http.StatusOK {
		winner, returning = returning, winner
	}
	if winner.err != nil || returning.err != nil || winner.status != http.StatusCreated || returning.status != http.StatusOK ||
		winner.attempt.ID == "" || returning.attempt.ID != winner.attempt.ID || winner.attempt.Actor != winner.actor || returning.attempt.Actor != winner.actor {
		t.Fatalf("two accountants should share only the winning reservation: %+v / %+v", winner, returning)
	}
	again := requestBooking(router, "POST", path+"/actions", returning.actor, request)
	var attempt SaveAttempt
	if err := json.Unmarshal(again.Body.Bytes(), &attempt); again.Code != http.StatusOK || err != nil || attempt.ID != winner.attempt.ID || attempt.State != SaveAwaiting {
		t.Fatalf("durable attempt: %d %s %v", again.Code, again.Body, err)
	}
	if attempt.AutoCheckUntil == nil || !attempt.AutoCheckUntil.Equal(attempt.StartedAt.Add(saveReconcileWindow)) {
		t.Fatalf("the reservation did not expose its automatic check window: %+v", attempt)
	}
	status, err := s.sourceStatuses(ctx, "shop-a", []string{job.Source.GroupID}, map[string]Source{job.Source.GroupID: job.Source})
	if err != nil || len(status) != 1 || len(status[0].Documents) != 1 || status[0].Documents[0].AutoCheckUntil == nil || !status[0].Documents[0].AutoCheckUntil.Equal(*attempt.AutoCheckUntil) {
		t.Fatalf("the source queue did not expose the same save window: %+v %v", status, err)
	}
	if checks := attempt.TaxReview; len(checks) != 1 || checks[0].Tax != "withholding" || checks[0].State != "different" ||
		checks[0].Observed == nil || *checks[0].Observed != 0 || checks[0].Entered != 300 || attempt.Actor != winner.actor {
		t.Fatalf("the verified reservation is missing the review evidence: %+v", attempt)
	}
	if retry := requestBooking(newRouter(false), "POST", path+"/actions", "shop-a", makeRequest(1, journal, false)); retry.Code != http.StatusOK {
		t.Fatalf("existing reservation must be resumable without asking for new acknowledgement: %d %s", retry.Code, retry.Body)
	}
	if rec := requestBooking(router, "PATCH", path+"/draft", "shop-a", `{"shopid":"shop-a","expected_version":1,"lines":[]}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "save_locked") {
		t.Fatalf("a reserved draft could be edited: %d %s", rec.Code, rec.Body)
	}
	if rec := requestBooking(router, "PUT", prefix+"/grouping", "shop-a", `{"shopid":"shop-a","expected_version":0,"documents":[[1]]}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "save_locked") {
		t.Fatalf("a reserved draft could be regrouped: %d %s", rec.Code, rec.Body)
	}
	confirmation := `{"shopid":"shop-a","save_attempt_id":"` + attempt.ID + `"}`
	if rec := requestBooking(router, "POST", path+"/confirmations", "shop-a", confirmation); rec.Code != http.StatusAccepted {
		t.Fatalf("missing ledger should remain unconfirmed: %d %s", rec.Code, rec.Body)
	}
	waiting, err := s.JournalApprovals(ctx, "shop-a")
	key := journal.DocNo
	if mark, found := waiting[key]; err != nil || !found || len(waiting) != 1 || mark.JournalID != "" {
		t.Fatalf("incomplete attempt not fenced from learning: %+v, %v", waiting, err)
	}
	if rec := requestBooking(router, "POST", path+"/confirmations", "shop-b", confirmation); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-shop confirmation: %d %s", rec.Code, rec.Body)
	}

	// The canonical API committed a record, but its response did not reach
	// the browser. The replacement BillScan process must read that record.
	journal.ID, journal.CreatedAt = "fixed-guid", time.Now().UTC()
	journal.VAT[0].Amount = 6
	raw, err := bson.Marshal(journal)
	if err != nil {
		t.Fatal(err)
	}
	var row bson.M
	if err := bson.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	row["shopid"] = "shop-a"
	if _, err := ledger.InsertOne(ctx, row); err != nil {
		t.Fatal(err)
	}
	router = newRouter(true)
	passive := `{"shopid":"shop-a","action":"check_posted_snapshot","save_attempt_id":"` + attempt.ID + `"}`
	if early := requestBooking(router, "POST", path+"/actions", "shop-a", passive); early.Code != http.StatusAccepted || !strings.Contains(early.Body.String(), `"state":"awaiting_confirmation"`) {
		t.Fatalf("automatic check should keep a partially visible journal pending: %d %s", early.Code, early.Body)
	}
	if jobAfter, err := s.Get(ctx, "shop-a", job.ID); err != nil || jobAfter.saveFor(draft.DocumentID).State != SaveAwaiting || jobAfter.saveFor(draft.DocumentID).ReconcileAfter == nil || refreshes != 0 {
		t.Fatalf("automatic check disabled the background follow-up: %+v %v", jobAfter, err)
	}
	mismatch := requestBooking(router, "POST", path+"/confirmations", "shop-a", confirmation)
	if mismatch.Code != http.StatusConflict || !strings.Contains(mismatch.Body.String(), "ledger_mismatch") {
		t.Fatalf("mismatching VAT was confirmed: %d %s", mismatch.Code, mismatch.Body)
	}
	if refreshes != 0 {
		t.Fatal("an unmatched journal triggered learning")
	}
	reopened, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil || reopened.saveFor(draft.DocumentID) == nil || reopened.saveFor(draft.DocumentID).State != SaveReview || reopened.Events[len(reopened.Events)-1].Reason != "ledger_mismatch" {
		t.Fatalf("mismatch was not checkpointed: %+v %v", reopened, err)
	}
	reconcile := `{"shopid":"shop-a","action":"request_reconciliation","save_attempt_id":"` + attempt.ID + `"}`
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": journal.ID}, bson.M{"$set": bson.M{"vats.0.vatamount": 7.0, "vats.0.totalamount": 108.0}}); err != nil {
		t.Fatal(err)
	}
	if wrongTotal := requestBooking(router, "POST", path+"/actions", "shop-a", reconcile); wrongTotal.Code != http.StatusConflict || refreshes != 0 {
		t.Fatalf("different VAT total was confirmed: %d %s", wrongTotal.Code, wrongTotal.Body)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": journal.ID}, bson.M{"$set": bson.M{"vats.0.totalamount": vatTotal, "vats.0.vatcalctype": 1}}); err != nil {
		t.Fatal(err)
	}
	if wrongType := requestBooking(router, "POST", path+"/actions", "shop-a", reconcile); wrongType.Code != http.StatusConflict || refreshes != 0 {
		t.Fatalf("different VAT calculation type was confirmed: %d %s", wrongType.Code, wrongType.Body)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": journal.ID}, bson.M{"$set": bson.M{"vats.0.vatcalctype": vatType}, "$unset": bson.M{"documentref": ""}}); err != nil {
		t.Fatal(err)
	}
	if missingRef := requestBooking(router, "POST", path+"/actions", "shop-a", reconcile); missingRef.Code != http.StatusConflict || refreshes != 0 {
		t.Fatalf("a ledger row without the reserved source was confirmed: %d %s", missingRef.Code, missingRef.Body)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": journal.ID}, bson.M{"$set": bson.M{"documentref": job.Source.GroupID, "taxes.0.taxamount": 4.0}}); err != nil {
		t.Fatal(err)
	}
	if taxMismatch := requestBooking(router, "POST", path+"/actions", "shop-a", reconcile); taxMismatch.Code != http.StatusConflict || refreshes != 0 {
		t.Fatalf("conflicting withholding totals were confirmed: %d %s", taxMismatch.Code, taxMismatch.Body)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": journal.ID}, bson.M{"$set": bson.M{"taxes.0.taxamount": 3.0, "exdocrefno": "OTHER-INVOICE"}}); err != nil {
		t.Fatal(err)
	}
	if badRef := requestBooking(router, "POST", path+"/actions", "shop-a", reconcile); badRef.Code != http.StatusConflict || refreshes != 0 {
		t.Fatalf("different document reference was confirmed: %d %s", badRef.Code, badRef.Body)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": journal.ID}, bson.M{"$set": bson.M{"exdocrefno": journal.ExternalRef, "exdocrefdate": at.AddDate(0, 0, 1)}}); err != nil {
		t.Fatal(err)
	}
	if badDate := requestBooking(router, "POST", path+"/actions", "shop-a", reconcile); badDate.Code != http.StatusConflict || refreshes != 0 {
		t.Fatalf("different reference date was confirmed: %d %s", badDate.Code, badDate.Body)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": journal.ID}, bson.M{"$set": bson.M{"exdocrefdate": at.Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if unlinked := requestBooking(router, "POST", path+"/actions", returning.actor, reconcile); unlinked.Code != http.StatusConflict || refreshes != 0 {
		t.Fatal("missing image link allowed confirmation")
	}
	if marks, err := s.JournalApprovals(ctx, "shop-a"); err != nil || marks[key].JournalID != "" {
		t.Fatal("unlinked entry available for learning")
	}
	linked = true
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": journal.ID}, bson.M{"$set": bson.M{"iscancel": true}}); err != nil {
		t.Fatal(err)
	}
	reader := NewJournalReader(ledger)
	if rows, err := reader.FindByNumber(ctx, "shop-a", journal.DocNo); err != nil || len(rows) != 1 || !rows[0].Cancelled {
		t.Fatalf("a canceled journal's number must stay occupied: %v", err)
	}
	if _, err := reader.FindByID(ctx, "shop-a", journal.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a canceled journal was returned as active: %v", err)
	}
	if canceled := requestBooking(router, "POST", path+"/actions", returning.actor, reconcile); canceled.Code != http.StatusConflict || refreshes != 0 {
		t.Fatalf("a canceled journal was confirmed: %d %s", canceled.Code, canceled.Body)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": journal.ID}, bson.M{"$set": bson.M{"iscancel": false}}); err != nil {
		t.Fatal(err)
	}
	final := requestBooking(router, "POST", path+"/actions", returning.actor, passive)
	var confirmed SaveAttempt
	if err := json.Unmarshal(final.Body.Bytes(), &confirmed); final.Code != http.StatusOK || err != nil ||
		confirmed.State != SaveConfirmed || confirmed.JournalID != journal.ID || confirmed.ID != attempt.ID {
		t.Fatalf("not confirmed from canonical data: %d %s %v", final.Code, final.Body, err)
	}
	if count, err := ledger.CountDocuments(ctx, bson.M{"shopid": "shop-a"}); err != nil || count != 1 {
		t.Fatalf("number of actual GL records: %d, %v", count, err)
	}
	if marks, err := s.JournalApprovals(ctx, "shop-a"); err != nil || marks[key].JournalID != journal.ID || !marks[key].VersionAt.Equal(*confirmed.JournalVersionAt) {
		t.Fatalf("verified entry still fenced: %+v, %v", marks, err)
	}
	// A group can be opened again after its source changes. Recovery still
	// finds the previously reserved attempt from the old source version.
	if _, err := s.Submit(ctx, Source{ShopID: "shop-a", GroupID: job.Source.GroupID, Version: strings.Repeat("b", 64)}, time.Now()); err != nil {
		t.Fatal(err)
	}
	search := "/saves?shopid=shop-a&group_id=" + job.Source.GroupID
	if rec := requestBooking(router, "GET", search, "shop-a", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), attempt.ID) || !strings.Contains(rec.Body.String(), job.ID) {
		t.Fatalf("missing saved result for original group: %d %s", rec.Code, rec.Body)
	}
	if rec := requestBooking(router, "GET", search, "shop-b", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-shop saved result: %d %s", rec.Code, rec.Body)
	}
	if rec := requestBooking(router, "POST", path+"/actions", "shop-a", request); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "booking_post_disabled") {
		t.Fatalf("read-only pilot did not reject a save intent: %d %s", rec.Code, rec.Body)
	}
	if rec := requestBooking(router, "POST", path+"/confirmations", "shop-a", confirmation); rec.Code != http.StatusOK || refreshes != 1 {
		t.Fatalf("ledger verification did not invalidate exactly once: %d, %d", rec.Code, refreshes)
	}
}

func TestPendingSaveReservesTheLedgerNumberAcrossJobsInSameShop(t *testing.T) {
	s, ctx := testStore(t)
	reserve := func(shop, group string) error {
		job, err := s.Submit(ctx, Source{ShopID: shop, GroupID: group, Version: fixtureVersion}, time.Now())
		if err != nil {
			return err
		}
		_, err = s.jobs.UpdateOne(ctx, jobScope(shop, job.ID), bson.M{"$set": bson.M{"status": StatusCompleted}})
		if err != nil {
			return err
		}
		job.Status = StatusCompleted
		draft := Draft{ID: group + "-draft", DocumentID: group + "-doc", Version: 1}
		_, _, err = s.reserveSave(ctx, job, draft, SaveAttempt{
			ID: job.ID, DocumentID: draft.DocumentID, DraftID: draft.ID, DraftVersion: 1,
			StartedAt: time.Now(), State: SaveAwaiting, DocNo: "PV001",
		})
		return err
	}
	if err := reserve("shop-a", "group-1"); err != nil {
		t.Fatal(err)
	}
	if err := reserve("shop-a", "group-2"); err != ErrLedgerExists {
		t.Fatalf("number reserved by two jobs in the same shop: %v", err)
	}
	if err := reserve("shop-b", "group-3"); err != nil {
		t.Fatalf("number leaked across shops: %v", err)
	}
}

func TestJournalProofChecksBranchAndCanReopenOldReservations(t *testing.T) {
	row := LedgerJournal{DocNo: "PV1", BookCode: "PV", DocDate: time.Now(), PartyType: 1,
		Creditor: LedgerParty{Code: "C", CustomerType: 2, BranchNumber: "00001"},
		WHT:      []LedgerWHT{{BranchCode: "00001", Organization: 1}}}
	current, err := journalProof(row)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := journalProofFor(row, "unprefixed")
	if err != nil || current == legacy {
		t.Fatal("missing proof version")
	}
	check := func(wantMatch bool) {
		t.Helper()
		got, e := journalProofFor(row, current)
		if e != nil || (got == current) != wantMatch {
			t.Fatalf("unexpected branch comparison: %v", e)
		}
		old, e := journalProofFor(row, legacy)
		if e != nil || old != legacy {
			t.Fatal("legacy reservation changed")
		}
	}
	check(true)
	row.Creditor.BranchNumber = "00002"
	check(false)
	row.Creditor.BranchNumber = "00001"
	row.WHT[0].BranchCode = "00002"
	check(false)
	row.WHT[0].BranchCode = ""
	check(false)
	row.WHT[0].BranchCode = "00001"
	check(true)
}

func TestJournalProofPreservesPreviousVATReservations(t *testing.T) {
	journal := LedgerJournal{DocNo: "PV001", BookCode: "PV", DocDate: time.Now(),
		VAT: []LedgerVAT{{Number: "INV-01", Base: 100, Rate: 7, Amount: 7}}}
	legacy, err := journalProof(journal)
	if err != nil || !strings.HasPrefix(legacy, branchProofPrefix) {
		t.Fatalf("expected branch proof for an old client: %q %v", legacy, err)
	}
	calc, total := 0, 107.0
	journal.VAT[0].CalcType, journal.VAT[0].TotalAmount = &calc, &total
	if old, err := journalProofFor(journal, legacy); err != nil || old != legacy {
		t.Fatalf("VAT fields changed the old reservation: %q %v", old, err)
	}
	newProof, err := journalProof(journal)
	if err != nil || !strings.HasPrefix(newProof, vatProofPrefix) {
		t.Fatalf("expected a versioned VAT proof: %q %v", newProof, err)
	}
	journal.VAT[0].CalcType = nil
	if _, err := journalProofFor(journal, newProof); err == nil {
		t.Fatal("missing calculation type was accepted as the explicit zero value")
	}
}
