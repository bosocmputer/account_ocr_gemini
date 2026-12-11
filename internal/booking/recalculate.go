package booking

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type DraftRecalculation struct {
	DocumentID      string `bson:"document_id" json:"document_id"`
	RootID          string `bson:"root_id" json:"-"`
	PreviousID      string `bson:"previous_draft_id" json:"-"`
	DraftID         string `bson:"draft_id" json:"-"`
	ExpectedVersion int64  `bson:"expected_version" json:"-"`
	Actor           string `bson:"actor" json:"-"`
	ConfirmedDate   string `bson:"confirmed_date,omitempty" json:"-"`
	HistoryOnly     bool   `bson:"history_only,omitempty" json:"history_only,omitempty"`
}

func (r *DraftRecalculation) matches(documentID string, version int64, confirmedDate string, historyOnly bool) bool {
	return r != nil && r.DocumentID == documentID && r.ExpectedVersion == version && r.ConfirmedDate == confirmedDate && r.HistoryOnly == historyOnly
}

func (h Handlers) recalculateDraft(c *gin.Context, shopID string, version int64, confirmedDate string, historyOnly bool) {
	if confirmedDate != "" {
		date, err := time.Parse(time.DateOnly, confirmedDate)
		if err != nil || date.Year() < 1900 || date.Year() > 2199 {
			writeError(c, ErrInput)
			return
		}
	}
	documentID := c.Param("document_id")
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, shopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	if job.Recalculation.matches(documentID, version, confirmedDate, historyOnly) {
		h.writeJob(c, http.StatusAccepted, job)
		return
	}
	draft, err := h.Store.documentDraft(ctx, job, documentID)
	if err != nil {
		writeError(c, err)
		return
	}
	if draft.Save != nil {
		writeError(c, ErrSaveLocked)
		return
	}
	if !canRecalculate(job, draft) || draft.Version != version ||
		historyOnly && (job.Grouping != nil && len(job.Grouping.Documents) != 1 || draft.State != DraftReady || draft.Advice.Source != DraftAI || draft.Review != nil) {
		writeError(c, ErrVersionConflict)
		return
	}
	if err := h.checkCurrentSource(ctx, job.Source); err != nil {
		writeError(c, err)
		return
	}
	actor, err := h.actor(c)
	if err != nil {
		writeError(c, err)
		return
	}
	queued, err := h.Store.queueRecalculation(ctx, job, draft, actor, confirmedDate, historyOnly, time.Now())
	if err != nil {
		writeError(c, err)
		return
	}
	h.writeJob(c, http.StatusAccepted, queued)
}

func canRecalculate(job Job, draft Draft) bool {
	return job.Status == StatusCompleted && draft.DocumentID != "" && draft.State != DraftGrouping && draft.Reason != originalJournalRequired && draft.Save == nil
}

func (s *Store) queueRecalculation(ctx context.Context, job Job, draft Draft, actor, confirmedDate string, historyOnly bool, now time.Time) (Job, error) {
	return s.queueRecalculationWithReview(ctx, job, draft, actor, confirmedDate, historyOnly, now, nil)
}

func (s *Store) queueRecalculationWithReview(ctx context.Context, job Job, draft Draft, actor, confirmedDate string, historyOnly bool, now time.Time, review *SourceReview) (Job, error) {
	now = now.UTC()
	recalc := DraftRecalculation{
		DocumentID: draft.DocumentID, RootID: job.rootDraftID(draft.DocumentID), PreviousID: draft.ID,
		DraftID: uuid.NewString(), ExpectedVersion: draft.Version, Actor: actor, ConfirmedDate: confirmedDate, HistoryOnly: historyOnly,
	}
	event := Event{
		Sequence: job.Revision + 1, Stage: StageDraft, Status: StatusQueued, Attempt: job.Attempt,
		At: now, Reason: "draft_recalculation_requested", DocumentID: recalc.DocumentID, DraftVersion: draft.Version, Actor: actor,
	}
	if confirmedDate != "" {
		event.Reason = "document_date_confirmed"
	} else if historyOnly {
		event.Reason = "booking_history_check_requested"
	}
	filter := jobScope(job.Source.ShopID, job.ID)
	filter["revision"] = job.Revision
	update := bson.M{"recalculation": recalc, "status": StatusQueued, "stage_attempt": 0,
		"next_attempt_at": now, "updated_at": now, "interactive": true}
	if review != nil {
		event.Reason = "source_document_reviewed"
		update["source_review"] = review
	}
	var updated Job
	err := s.jobs.FindOneAndUpdate(ctx, filter, bson.M{
		"$set":  update,
		"$inc":  bson.M{"revision": 1},
		"$push": bson.M{"events": event},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		current, err := s.Get(ctx, job.Source.ShopID, job.ID)
		if err == nil && (!current.Recalculation.matches(recalc.DocumentID, recalc.ExpectedVersion, recalc.ConfirmedDate, recalc.HistoryOnly) ||
			(review != nil && !sameSourceReview(current.SourceReview, *review))) {
			err = ErrVersionConflict
		}
		return current, err
	}
	if err == nil {
		s.logJobEvent(ctx, updated, event)
	}
	return updated, err
}

func (s DraftService) recalculate(ctx context.Context, job Job, evidence Evidence) (string, error) {
	recalc := job.Recalculation
	if _, err := s.Store.GetDraft(ctx, job.Source.ShopID, recalc.DraftID); err == nil {
		return recalc.DraftID, nil
	} else if !errors.Is(err, ErrNotFound) {
		return "", &ProcessingError{Code: "draft_store_unavailable", Retryable: true}
	}
	previous, err := s.Store.GetDraft(ctx, job.Source.ShopID, recalc.PreviousID)
	if err != nil {
		return "", &ProcessingError{Code: "draft_store_unavailable", Retryable: true}
	}
	// Upgrade older single-page evidence only when the reviewer requests a
	// recalculation and the existing result cannot supply a required field.
	refreshVoucher := isPaymentVoucher(previous.DocumentType) && previous.Reason == "no_valid_proposal"
	refreshWithholding := recalc.ConfirmedDate == "" && legacyWithholdingRateMissing(evidence.Schema, previous.WHT)
	if !recalc.HistoryOnly && s.RefreshEvidence != nil && evidence.Schema != evidenceSchemaVersion &&
		job.Grouping == nil && len(evidence.Pages) == 1 && (refreshVoucher || refreshWithholding) {
		evidenceID, err := s.RefreshEvidence(ctx, job.Source)
		if err != nil {
			return "", err
		}
		refreshed, err := s.Store.GetEvidence(ctx, job.Source.ShopID, evidenceID)
		if err != nil || refreshed.Source != job.Source || len(refreshed.Pages) != 1 {
			return "", &ProcessingError{Code: "draft_evidence_missing"}
		}
		evidence = refreshed
	}
	if job.Grouping != nil {
		var ordinals []int
		for _, document := range job.Grouping.Documents {
			if document.ID == recalc.DocumentID {
				ordinals = document.Pages
				break
			}
		}
		if len(ordinals) == 0 {
			return "", &ProcessingError{Code: "grouping_invalid"}
		}
		subset, err := documentEvidence(evidence, ordinals)
		if err != nil {
			return "", err
		}
		evidence = subset
	}
	draft := Draft{
		ID: recalc.DraftID, Source: evidence.Source, EvidenceID: evidence.ID,
		PreviousID: recalc.PreviousID, Version: recalc.ExpectedVersion + 1,
	}
	if job.Grouping == nil {
		draft.SourceReview = job.SourceReview
	}
	if recalc.ConfirmedDate != "" {
		draft.DateConfirmation = &DocumentDateConfirmation{Date: recalc.ConfirmedDate, Actor: recalc.Actor}
	} else if draft.SourceReview == nil || draft.SourceReview.Facts.Date == "" || sameSourceReview(previous.SourceReview, *draft.SourceReview) {
		draft.DateConfirmation = previous.DateConfirmation
	}
	if recalc.HistoryOnly {
		return s.refreshDraftHistory(ctx, evidence, previous, draft)
	}
	return draft.ID, s.computeDraft(ctx, evidence, draft, recalc.DocumentID, job.Grouping != nil)
}

func legacyWithholdingRateMissing(schema string, withholding TaxReview) bool {
	// Evidence schema 6 was the first to capture the printed withholding rate.
	version, err := strconv.Atoi(schema)
	return err == nil && version >= 1 && version < 6 &&
		withholding.State == DraftInformation && withholding.AmountObservation == ObservationFound &&
		withholding.Rate == nil && !withholding.MultipleRates &&
		observedSatang(withholding.AmountSatang) > 0 && observedSatang(withholding.BaseSatang) > 0
}

func (s DraftService) refreshDraftHistory(ctx context.Context, evidence Evidence, previous, next Draft) (string, error) {
	bill, facts, err := s.Store.readBill(ctx, evidence)
	if err != nil {
		return "", &ProcessingError{Code: "draft_store_unavailable", Retryable: true}
	}
	next.DocumentID = previous.DocumentID
	next.DateConfirmation = previous.DateConfirmation
	s.Fallback = nil
	if s.CheckLedger != nil {
		s.CheckLedger(evidence.Source.ShopID)
	}
	if err := s.draftFromBill(ctx, &next, bill, facts); err != nil {
		return "", err
	}
	if next.State != DraftReady || (next.Advice.Source != shopbrain.BookingHistory && next.Advice.Source != shopbrain.BookingRule) {
		status, comparisons := next.Advice.HistoryStatus, next.Advice.LaterComparisons
		if status == "" {
			status = previous.Advice.HistoryStatus
		}
		if previous.Advice.HistoryStatus == status && slices.Equal(previous.Advice.LaterComparisons, comparisons) {
			return previous.ID, nil
		}
		// Updated review context must keep the previous
		// amounts, accounts and Gemini attribution when no usable history was found.
		id, version := next.ID, next.Version
		next = previous
		next.ID, next.PreviousID, next.Version = id, previous.ID, version
		next.Advice.HistoryStatus = status
		next.Advice.LaterComparisons = comparisons
	}
	if err := insertMissing(ctx, s.Store.draftsCollection(), next.ID, next); err != nil {
		return "", &ProcessingError{Code: "draft_store_unavailable", Retryable: true}
	}
	return next.ID, nil
}
