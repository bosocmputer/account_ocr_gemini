package booking

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type readAction string

const (
	readCancel readAction = "cancel"
	readRetry  readAction = "retry"
	draftRetry readAction = "retry_draft"
)

type readActionRequest struct {
	ShopID           string     `json:"shopid"`
	Action           readAction `json:"action"`
	ExpectedRevision int64      `json:"expected_revision"`
}

func availableReadActions(job Job) []readAction {
	if job.Stage != StageEvidence {
		return nil
	}
	switch job.Status {
	case StatusQueued, StatusRunning, StatusRetryWait:
		return []readAction{readCancel}
	case StatusCancelled:
		return []readAction{readRetry}
	case StatusNeedsAction:
		// A content pin mismatch requires a new source version, even if the
		// catalog still reports the old manifest version.
		if len(job.Events) > 0 && job.Events[len(job.Events)-1].Reason != "source_changed" {
			return []readAction{readRetry}
		}
	}
	return nil
}

func canRetryDraft(job Job) bool {
	if job.Stage != StageDraft || job.Status != StatusNeedsAction || !identifier.MatchString(job.EvidenceID) || len(job.Events) == 0 {
		return false
	}
	switch job.Events[len(job.Events)-1].Reason {
	case "posting_chart_unavailable", "shop_knowledge_unavailable", "draft_store_unavailable", "stage_timeout", "attempt_limit",
		"gemini_unavailable", "gemini_credentials_invalid", "gemini_model_unavailable", "provider_rate_limited", "provider_incomplete_output", "provider_invalid_output":
		return true
	default:
		return false
	}
}

func (h Handlers) writeJob(c *gin.Context, status int, job Job) {
	view := struct {
		Job
		ReadActions   []readAction `json:"read_actions,omitempty"`
		CanRetryDraft bool         `json:"can_retry_draft,omitempty"`
	}{Job: job}
	if h.ReviewActor != nil {
		view.ReadActions = availableReadActions(job)
		view.CanRetryDraft = canRetryDraft(job)
	}
	c.JSON(status, view)
}

func (h Handlers) readAction(c *gin.Context) {
	var req readActionRequest
	if !readBookingRequest(c, &req) || !h.allowed(c, req.ShopID) {
		return
	}
	id := c.Param("id")
	if !identifier.MatchString(id) || req.ExpectedRevision < 1 || (req.Action != readCancel && req.Action != readRetry && req.Action != draftRetry) {
		writeError(c, ErrInput)
		return
	}
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, req.ShopID, id)
	if err != nil {
		writeError(c, err)
		return
	}
	allowed := slices.Contains(availableReadActions(job), req.Action) || (req.Action == draftRetry && canRetryDraft(job))
	if req.ExpectedRevision != job.Revision || !allowed {
		writeError(c, ErrVersionConflict)
		return
	}
	if req.Action != readCancel {
		if err := h.checkCurrentSource(ctx, job.Source); err != nil {
			writeError(c, err)
			return
		}
	}
	actor, err := h.actor(c)
	if err != nil {
		writeError(c, err)
		return
	}
	updated, err := h.Store.changeJobStage(ctx, job, req.Action, actor, time.Now())
	if err != nil {
		writeError(c, err)
		return
	}
	h.writeJob(c, http.StatusOK, updated)
}

func (s *Store) changeJobStage(ctx context.Context, job Job, action readAction, actor string, now time.Time) (Job, error) {
	now = now.UTC()
	event := Event{
		Sequence: job.Revision + 1, Stage: job.Stage, Status: StatusCancelled,
		Attempt: job.Attempt, At: now, Actor: actor, Reason: "cancelled_by_user",
	}
	set := bson.M{"updated_at": now, "status": StatusCancelled}
	unset := bson.M{"lease_until": "", "next_attempt_at": ""}
	if action != readCancel {
		event.Status, event.Reason = StatusQueued, "retry_requested"
		if action == draftRetry {
			event.Reason = "draft_retry_requested"
		}
		set = bson.M{"updated_at": now, "status": StatusQueued, "stage_attempt": 0, "next_attempt_at": now, "interactive": true}
		delete(unset, "next_attempt_at")
	}
	filter := jobScope(job.Source.ShopID, job.ID)
	filter["stage"], filter["status"], filter["revision"] = job.Stage, job.Status, job.Revision
	var updated Job
	err := s.jobs.FindOneAndUpdate(ctx, filter, bson.M{
		"$set": set, "$unset": unset, "$inc": bson.M{"revision": 1}, "$push": bson.M{"events": event},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return Job{}, ErrVersionConflict
	}
	if err == nil {
		s.logJobEvent(ctx, updated, event)
	}
	return updated, err
}

func (s *Store) watchReadLease(ctx context.Context, lease Lease, cancel context.CancelCauseFunc) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	filter := leaseScope(lease)
	opts := options.FindOne().SetProjection(bson.M{"_id": 1})
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			read, stop := context.WithTimeout(ctx, time.Second)
			err := s.jobs.FindOne(read, filter, opts).Err()
			stop()
			if errors.Is(err, mongo.ErrNoDocuments) {
				cancel(ErrLeaseLost)
				return
			}
		}
	}
}
