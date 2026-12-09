package booking

import (
	"context"
	"errors"
	"net/http"
	"time"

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
}

func (r *DraftRecalculation) matches(documentID string, version int64, confirmedDate string) bool {
	return r != nil && r.DocumentID == documentID && r.ExpectedVersion == version && r.ConfirmedDate == confirmedDate
}

func (h Handlers) recalculateDraft(c *gin.Context, shopID string, version int64, confirmedDate string) {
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
	if job.Recalculation.matches(documentID, version, confirmedDate) {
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
	if !canRecalculate(job, draft) || draft.Version != version {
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
	queued, err := h.Store.queueRecalculation(ctx, job, draft, actor, confirmedDate, time.Now())
	if err != nil {
		writeError(c, err)
		return
	}
	h.writeJob(c, http.StatusAccepted, queued)
}

func canRecalculate(job Job, draft Draft) bool {
	return job.Status == StatusCompleted && draft.DocumentID != "" && draft.State != DraftGrouping && draft.Reason != originalJournalRequired && draft.Save == nil
}

func (s *Store) queueRecalculation(ctx context.Context, job Job, draft Draft, actor, confirmedDate string, now time.Time) (Job, error) {
	now = now.UTC()
	recalc := DraftRecalculation{
		DocumentID: draft.DocumentID, RootID: job.rootDraftID(draft.DocumentID), PreviousID: draft.ID,
		DraftID: uuid.NewString(), ExpectedVersion: draft.Version, Actor: actor, ConfirmedDate: confirmedDate,
	}
	event := Event{
		Sequence: job.Revision + 1, Stage: StageDraft, Status: StatusQueued, Attempt: job.Attempt,
		At: now, Reason: "draft_recalculation_requested", DocumentID: recalc.DocumentID, DraftVersion: draft.Version, Actor: actor,
	}
	if confirmedDate != "" {
		event.Reason = "document_date_confirmed"
	}
	filter := jobScope(job.Source.ShopID, job.ID)
	filter["revision"] = job.Revision
	var updated Job
	err := s.jobs.FindOneAndUpdate(ctx, filter, bson.M{
		"$set": bson.M{"recalculation": recalc, "status": StatusQueued, "stage_attempt": 0,
			"next_attempt_at": now, "updated_at": now, "interactive": true},
		"$inc":  bson.M{"revision": 1},
		"$push": bson.M{"events": event},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		current, err := s.Get(ctx, job.Source.ShopID, job.ID)
		if err == nil && !current.Recalculation.matches(recalc.DocumentID, recalc.ExpectedVersion, recalc.ConfirmedDate) {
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
	// Re-read only old, ungrouped vouchers whose previous proposal could not
	// be used. This preserves old versions and avoids a new OCR call on normal revisions.
	if s.RefreshEvidence != nil && evidence.Schema != evidenceSchemaVersion &&
		job.Grouping == nil && len(evidence.Pages) == 1 &&
		isPaymentVoucher(previous.DocumentType) && previous.Reason == "no_valid_proposal" {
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
	if recalc.ConfirmedDate != "" {
		draft.DateConfirmation = &DocumentDateConfirmation{Date: recalc.ConfirmedDate, Actor: recalc.Actor}
	} else {
		draft.DateConfirmation = previous.DateConfirmation
	}
	return draft.ID, s.computeDraft(ctx, evidence, draft, recalc.DocumentID, job.Grouping != nil)
}
