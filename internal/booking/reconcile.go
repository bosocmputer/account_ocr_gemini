package booking

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	SaveAwaiting  = "awaiting_confirmation"
	SaveReview    = "requires_review"
	SaveConfirmed = "confirmed"
)

var (
	ErrPostingDisabled   = errors.New("booking posting is disabled")
	ErrLedgerMismatch    = errors.New("posted journal does not match the save intent")
	ErrLedgerExists      = errors.New("journal number already in use")
	ErrSaveLocked        = errors.New("booking save already reserved")
	ErrTaxReviewRequired = errors.New("booking tax differences require acknowledgement")
)

type SaveAttempt struct {
	ID               string         `bson:"save_attempt_id" json:"save_attempt_id"`
	DocumentID       string         `bson:"document_id" json:"document_id"`
	DraftID          string         `bson:"draft_id" json:"-"`
	DraftVersion     int64          `bson:"draft_version" json:"draft_version"`
	DocNo            string         `bson:"docno" json:"docno"`
	Proof            string         `bson:"proof" json:"-"`
	ReferenceProof   string         `bson:"reference_proof,omitempty" json:"-"`
	State            string         `bson:"state" json:"state"`
	Actor            string         `bson:"actor" json:"actor"`
	StartedAt        time.Time      `bson:"started_at" json:"started_at"`
	ReconcileAfter   *time.Time     `bson:"reconcile_after,omitempty" json:"-"`
	AutoCheckUntil   *time.Time     `bson:"auto_check_until,omitempty" json:"auto_check_until,omitempty"`
	JournalID        string         `bson:"journal_id,omitempty" json:"journal_id,omitempty"`
	JournalVersionAt *time.Time     `bson:"journal_version_at,omitempty" json:"journal_version_at,omitempty"`
	TaxReview        []saveTaxCheck `bson:"tax_review,omitempty" json:"tax_review,omitempty"`
}

type saveTaxCheck struct {
	Tax       string `bson:"tax" json:"tax"`
	State     string `bson:"state" json:"state"`
	Observed  *int64 `bson:"observed_satang,omitempty" json:"observed_satang,omitempty"`
	Estimated *int64 `bson:"estimated_satang,omitempty" json:"estimated_satang,omitempty"`
	Entered   int64  `bson:"entered_satang" json:"entered_satang"`
}

func (a SaveAttempt) matchesProof(proof, referenceProof string) bool {
	return a.Proof == proof && (a.ReferenceProof == "" || a.ReferenceProof == referenceProof)
}

func (j Job) saveFor(documentID string) *SaveAttempt {
	for _, attempt := range j.SaveAttempts {
		if attempt.DocumentID == documentID {
			return &attempt
		}
	}
	return nil
}

type groupSave struct {
	JobID string      `json:"job_id"`
	Save  SaveAttempt `json:"save"`
}

func (s *Store) JournalApprovals(ctx context.Context, shopID string) (map[string]shopbrain.JournalApproval, error) {
	filter := bson.M{"shopid": shopID, "save_attempts.docno": bson.M{"$exists": true}}
	cursor, err := s.jobs.Find(ctx, filter, options.Find().SetProjection(bson.M{
		"_id": 0, "save_attempts.docno": 1, "save_attempts.state": 1,
		"save_attempts.journal_id": 1, "save_attempts.journal_version_at": 1,
	}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	approvals := make(map[string]shopbrain.JournalApproval)
	for cursor.Next(ctx) {
		var job Job
		if err := cursor.Decode(&job); err != nil {
			return nil, err
		}
		for _, attempt := range job.SaveAttempts {
			value := shopbrain.JournalApproval{}
			if attempt.State == SaveConfirmed && attempt.JournalVersionAt != nil {
				value = shopbrain.JournalApproval{JournalID: attempt.JournalID, VersionAt: *attempt.JournalVersionAt}
			}
			approvals[attempt.DocNo] = value
		}
	}
	return approvals, cursor.Err()
}

func (h Handlers) groupSaves(c *gin.Context) {
	shopID, groupID := c.Query("shopid"), c.Query("group_id")
	if !h.allowed(c, shopID) {
		return
	}
	if !identifier.MatchString(groupID) {
		writeError(c, ErrInput)
		return
	}
	ctx := c.Request.Context()
	filter := bson.M{"shopid": shopID, "group_id": groupID, "save_attempts.0": bson.M{"$exists": true}}
	cursor, err := h.Store.jobs.Find(ctx, filter, options.Find().
		SetSort(bson.D{{Key: "updated_at", Value: -1}}).
		SetProjection(bson.M{"_id": 0, "job_id": 1, "save_attempts": 1}))
	if err != nil {
		writeError(c, err)
		return
	}
	var jobs []Job
	if err := cursor.All(ctx, &jobs); err != nil {
		writeError(c, err)
		return
	}
	attempts := make([]groupSave, 0)
	for _, job := range jobs {
		for _, attempt := range job.SaveAttempts {
			attempts = append(attempts, groupSave{JobID: job.ID, Save: attempt})
		}
	}
	c.JSON(http.StatusOK, attempts)
}

func (s *Store) reserveSave(ctx context.Context, job Job, draft Draft, attempt SaveAttempt) (SaveAttempt, bool, error) {
	initial := job
	selected := initial.activeDraftID(initial.rootDraftID(draft.DocumentID))
	for range 8 {
		if previous := job.saveFor(attempt.DocumentID); previous != nil {
			if previous.matchesProof(attempt.Proof, attempt.ReferenceProof) && previous.DraftVersion == attempt.DraftVersion && previous.DraftID == attempt.DraftID {
				return *previous, false, nil
			}
			return SaveAttempt{}, false, ErrSaveLocked
		}
		for _, other := range job.SaveAttempts {
			if other.DocNo == attempt.DocNo {
				return SaveAttempt{}, false, ErrLedgerExists
			}
		}
		if job.Status != StatusCompleted || job.activeDraftID(job.rootDraftID(draft.DocumentID)) != selected || groupingVersion(job) != groupingVersion(initial) ||
			job.ReviewHeads[draft.ID] != initial.ReviewHeads[draft.ID] || hasUnappliedSourceReview(job, draft) {
			return SaveAttempt{}, false, ErrVersionConflict
		}
		filter := jobScope(job.Source.ShopID, job.ID)
		filter["revision"] = job.Revision
		event := saveEvent(job, attempt, "save_reserved", attempt.Actor, attempt.StartedAt)
		result, err := s.jobs.UpdateOne(ctx, filter, bson.M{
			"$set": bson.M{"updated_at": attempt.StartedAt},
			"$inc": bson.M{"revision": 1},
			"$push": bson.M{
				"save_attempts": attempt,
				"events":        event,
			},
		})
		if mongo.IsDuplicateKeyError(err) {
			return SaveAttempt{}, false, ErrLedgerExists
		}
		if err != nil {
			return SaveAttempt{}, false, err
		}
		if result.MatchedCount == 1 {
			s.logJobEvent(ctx, job, event)
			return attempt, true, nil
		}
		job, err = s.Get(ctx, initial.Source.ShopID, initial.ID)
		if err != nil {
			return SaveAttempt{}, false, err
		}
	}
	return SaveAttempt{}, false, ErrContention
}

func saveEvent(job Job, attempt SaveAttempt, reason, actor string, now time.Time) Event {
	return Event{
		Sequence: job.Revision + 1, Stage: job.Stage, Status: job.Status, Attempt: job.Attempt,
		At: now, Reason: reason, ResultID: attempt.ID, DocumentID: attempt.DocumentID,
		DraftVersion: attempt.DraftVersion, Actor: actor,
	}
}

func (s *Store) recordSaveCheck(ctx context.Context, job Job, checked SaveAttempt, reason, actor string, now time.Time) (SaveAttempt, bool, error) {
	for range 8 {
		current := job.saveFor(checked.DocumentID)
		if current == nil || current.ID != checked.ID {
			return SaveAttempt{}, false, ErrNotFound
		}
		if current.State == SaveConfirmed || current.State == checked.State {
			return *current, false, nil
		}
		filter := jobScope(job.Source.ShopID, job.ID)
		filter["revision"] = job.Revision
		filter["save_attempts.save_attempt_id"] = checked.ID
		event := saveEvent(job, checked, reason, actor, now)
		result, err := s.jobs.UpdateOne(ctx, filter, bson.M{
			"$set":  bson.M{"save_attempts.$": checked, "updated_at": now},
			"$inc":  bson.M{"revision": 1},
			"$push": bson.M{"events": event},
		})
		if err != nil {
			return SaveAttempt{}, false, err
		}
		if result.MatchedCount == 1 {
			s.logJobEvent(ctx, job, event)
			return checked, true, nil
		}
		job, err = s.Get(ctx, job.Source.ShopID, job.ID)
		if err != nil {
			return SaveAttempt{}, false, err
		}
	}
	return SaveAttempt{}, false, ErrContention
}

func journalMatchesDraft(journal LedgerJournal, draft Draft) bool {
	approved := draft.Advice.Lines
	if draft.Review != nil {
		approved = draft.Review.Lines
	}
	if len(journal.Lines) != len(approved) || len(approved) < 2 || len(approved) > maxReviewLines {
		return false
	}
	counts := make(map[reviewLine]int, len(approved))
	for _, line := range approved {
		counts[reviewLine{Code: line.Code, Side: line.Side, AmountSatang: line.AmountSatang}]++
	}
	for _, line := range journal.Lines {
		debit, validDebit := ledgerSatang(line.Debit)
		credit, validCredit := ledgerSatang(line.Credit)
		if !validDebit || !validCredit || (debit > 0) == (credit > 0) {
			return false
		}
		key := reviewLine{Code: line.Code, Side: "D", AmountSatang: debit}
		if credit > 0 {
			key.Side, key.AmountSatang = "C", credit
		}
		if counts[key] == 0 {
			return false
		}
		counts[key]--
	}
	return true
}

func journalTaxChecks(journal LedgerJournal, draft Draft) ([]saveTaxCheck, error) {
	var vat, withholding int64
	for _, row := range journal.VAT {
		if !addSignedTax(&vat, row.Amount) {
			return nil, ErrInput
		}
	}
	for _, row := range journal.WHT {
		for _, detail := range row.Details {
			if !addSignedTax(&withholding, detail.Amount) {
				return nil, ErrInput
			}
		}
	}
	var checks []saveTaxCheck
	for _, entry := range []struct {
		tax     string
		review  TaxReview
		entered int64
	}{{"vat", draft.VAT, vat}, {"withholding", draft.WHT, withholding}} {
		review := entry.review
		check := saveTaxCheck{Tax: entry.tax, Observed: review.AmountSatang, Entered: entry.entered}
		switch {
		case entry.tax == "vat" && review.AmountSatang == nil && draft.Advice.EstimatedVAT != nil && *draft.Advice.EstimatedVAT > 0:
			check.State, check.Estimated = "estimated", draft.Advice.EstimatedVAT
		case review.AmountObservation == ObservationUnclear:
			check.State = ObservationUnclear
		case review.AmountSatang == nil:
			if review.State != "" || review.AmountObservation == ObservationMissing {
				check.State = ObservationMissing
			}
		case *review.AmountSatang != entry.entered:
			check.State = "different"
		}
		if check.State != "" {
			checks = append(checks, check)
		}
	}
	return checks, nil
}

func addSignedTax(total *int64, amount float64) bool {
	satang, ok := ledgerSatang(math.Abs(amount))
	if !ok {
		return false
	}
	if amount < 0 {
		satang = -satang
	}
	*total += satang
	return *total >= -maxExactSatang && *total <= maxExactSatang
}

type documentActionRequest struct {
	ShopID                string         `json:"shopid"`
	Action                string         `json:"action"`
	ExpectedVersion       int64          `json:"expected_version"`
	Journal               *LedgerJournal `json:"journal,omitempty"`
	SaveAttemptID         string         `json:"save_attempt_id,omitempty"`
	ConfirmedDate         string         `json:"confirmed_document_date,omitempty"`
	TaxReviewAcknowledged bool           `json:"tax_review_acknowledged,omitempty"`
}

func (h Handlers) documentAction(c *gin.Context) {
	var req documentActionRequest
	if !readBookingRequest(c, &req) || !h.allowed(c, req.ShopID) {
		return
	}
	switch {
	case h.Ledger != nil && req.Action == "begin_save" && req.Journal != nil && req.ExpectedVersion > 0 && req.SaveAttemptID == "" && req.ConfirmedDate == "":
		if h.DisablePosting {
			writeError(c, ErrPostingDisabled)
			return
		}
		if h.AuthorizePosting != nil && !authorizeShop(c, req.ShopID, h.AuthorizePosting) {
			return
		}
		h.beginSave(c, req)
	case h.Ledger != nil && (req.Action == "request_reconciliation" || req.Action == "check_posted_snapshot") && req.Journal == nil && identifier.MatchString(req.SaveAttemptID) && req.ConfirmedDate == "":
		h.reconcileSave(c, req.ShopID, req.SaveAttemptID, "", req.Action == "request_reconciliation")
	case req.Action == "recalculate_draft" && req.Journal == nil && req.ExpectedVersion > 0 && req.SaveAttemptID == "":
		h.recalculateDraft(c, req.ShopID, req.ExpectedVersion, req.ConfirmedDate, false)
	case req.Action == "refresh_history" && req.Journal == nil && req.ExpectedVersion > 0 && req.SaveAttemptID == "" && req.ConfirmedDate == "":
		h.recalculateDraft(c, req.ShopID, req.ExpectedVersion, "", true)
	default:
		writeError(c, ErrInput)
	}
}

func (h Handlers) beginSave(c *gin.Context, req documentActionRequest) {
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, req.ShopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	documentID := c.Param("document_id")
	draft, err := h.Store.documentDraft(ctx, job, documentID)
	if err != nil {
		writeError(c, err)
		return
	}
	if draft.Version != req.ExpectedVersion || job.Status != StatusCompleted || draft.State == DraftGrouping || hasUnappliedSourceReview(job, draft) {
		writeError(c, ErrVersionConflict)
		return
	}
	if draft.Reason == originalJournalRequired {
		writeError(c, ErrRelatedActionRequired)
		return
	}
	previous := job.saveFor(documentID)
	var proof string
	if previous == nil {
		proof, err = journalProof(*req.Journal)
	} else {
		proof, err = journalProofFor(*req.Journal, previous.Proof)
	}
	if err != nil {
		writeError(c, err)
		return
	}
	if req.Journal.DocumentRef != job.Source.GroupID || !journalMatchesDraft(*req.Journal, draft) {
		writeError(c, ErrLedgerMismatch)
		return
	}
	referenceProof := journalReferenceProof(*req.Journal)
	if previous != nil {
		if !previous.matchesProof(proof, referenceProof) || previous.DraftVersion != draft.Version {
			writeError(c, ErrSaveLocked)
			return
		}
		c.JSON(http.StatusOK, previous)
		return
	}
	taxChecks, err := journalTaxChecks(*req.Journal, draft)
	if err != nil {
		writeError(c, err)
		return
	}
	if len(taxChecks) > 0 && !req.TaxReviewAcknowledged {
		writeError(c, ErrTaxReviewRequired)
		return
	}
	if err := h.checkCurrentSource(ctx, job.Source); err != nil {
		writeError(c, err)
		return
	}
	ledger, err := h.Ledger(ctx, req.ShopID, req.Journal.DocNo)
	if err != nil {
		writeError(c, err)
		return
	}
	if len(ledger) != 0 {
		writeError(c, ErrLedgerExists)
		return
	}
	actor, err := h.actor(c)
	if err != nil {
		writeError(c, err)
		return
	}
	started := time.Now().UTC()
	checkAfter := started.Add(saveReconcileInterval)
	checkUntil := started.Add(saveReconcileWindow)
	attempt, reserved, err := h.Store.reserveSave(ctx, job, draft, SaveAttempt{
		ID: uuid.NewString(), DocumentID: documentID, DraftID: draft.ID, DraftVersion: draft.Version,
		DocNo: req.Journal.DocNo, Proof: proof, ReferenceProof: referenceProof, State: SaveAwaiting, Actor: actor, StartedAt: started, ReconcileAfter: &checkAfter, AutoCheckUntil: &checkUntil,
		TaxReview: taxChecks,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	if reserved {
		c.JSON(http.StatusCreated, attempt)
		return
	}
	c.JSON(http.StatusOK, attempt)
}

type confirmationRequest struct {
	ShopID        string `json:"shopid"`
	SaveAttemptID string `json:"save_attempt_id"`
	JournalID     string `json:"journal_id,omitempty"`
}

func (h Handlers) confirmation(c *gin.Context) {
	var req confirmationRequest
	if !readBookingRequest(c, &req) || !h.allowed(c, req.ShopID) {
		return
	}
	if !identifier.MatchString(req.SaveAttemptID) || (req.JournalID != "" && !identifier.MatchString(req.JournalID)) {
		writeError(c, ErrInput)
		return
	}
	h.reconcileSave(c, req.ShopID, req.SaveAttemptID, req.JournalID, true)
}

func (h Handlers) reconcileSave(c *gin.Context, shopID, attemptID, journalID string, recordMismatch bool) {
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, shopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	attempt := job.saveFor(c.Param("document_id"))
	if attempt == nil || attempt.ID != attemptID {
		writeError(c, ErrNotFound)
		return
	}
	if attempt.State == SaveConfirmed {
		if journalID != "" && journalID != attempt.JournalID {
			writeError(c, ErrLedgerMismatch)
			return
		}
		c.JSON(http.StatusOK, attempt)
		return
	}
	checked, found, err := h.checkLedgerSave(ctx, job, *attempt, journalID, recordMismatch, func() (string, error) { return h.actor(c) })
	if err != nil {
		writeError(c, err)
		return
	}
	if !found || checked.State == SaveAwaiting {
		c.JSON(http.StatusAccepted, checked)
		return
	}
	if checked.State == SaveReview {
		writeError(c, ErrLedgerMismatch)
		return
	}
	c.JSON(http.StatusOK, checked)
}

func (h Handlers) checkLedgerSave(ctx context.Context, job Job, attempt SaveAttempt, journalID string, recordMismatch bool, actor func() (string, error)) (SaveAttempt, bool, error) {
	shopID := job.Source.ShopID
	journals, err := h.Ledger(ctx, shopID, attempt.DocNo)
	if err != nil || len(journals) == 0 {
		return attempt, false, err
	}
	ledger := journals[0]
	proof, err := journalProofFor(ledger, attempt.Proof)
	reason := "save_confirmed"
	matches := len(journals) == 1 && !ledger.Cancelled && err == nil && attempt.matchesProof(proof, journalReferenceProof(ledger)) &&
		identifier.MatchString(ledger.ID) && (journalID == "" || ledger.ID == journalID) &&
		!attempt.StartedAt.IsZero() && !ledger.CreatedAt.IsZero() &&
		!ledger.CreatedAt.Before(attempt.StartedAt.Truncate(time.Millisecond))
	// The main API writes the GL entry before linking its image group.
	// Never release the learning fence while only one side is visible.
	linked := false
	if matches && h.JournalLinked != nil {
		linked, err = h.JournalLinked(ctx, job.Source, ledger.ID, attempt.DocNo)
		if err != nil {
			return attempt, false, err
		}
	}
	if !linked {
		if !recordMismatch {
			return attempt, true, nil
		}
		attempt.State, reason = SaveReview, "ledger_mismatch"
	} else {
		versionAt := ledger.UpdatedAt
		if versionAt.IsZero() {
			versionAt = ledger.CreatedAt
		}
		versionAt = versionAt.UTC()
		attempt.State, attempt.JournalID, attempt.JournalVersionAt = SaveConfirmed, ledger.ID, &versionAt
	}
	checkedBy, err := actor()
	if err != nil {
		return SaveAttempt{}, true, err
	}
	attempt.ReconcileAfter, attempt.AutoCheckUntil = nil, nil
	checked, changed, err := h.Store.recordSaveCheck(ctx, job, attempt, reason, checkedBy, time.Now().UTC())
	if err != nil {
		return SaveAttempt{}, true, err
	}
	if changed && checked.State == SaveConfirmed && h.OnLedgerConfirmed != nil {
		h.OnLedgerConfirmed(shopID)
	}
	return checked, true, nil
}

func (h Handlers) actor(c *gin.Context) (string, error) {
	token, _ := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	return h.ReviewActor(c.Request.Context(), strings.TrimSpace(token))
}

func (h Handlers) checkCurrentSource(ctx context.Context, source Source) error {
	sources, err := h.Resolve(ctx, source.ShopID, []string{source.GroupID})
	if err != nil {
		return err
	}
	if sources[source.GroupID] != source {
		return ErrSourceChanged
	}
	return nil
}
