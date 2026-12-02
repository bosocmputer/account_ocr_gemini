package booking

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

const (
	maxReviewLines = 200
	maxExactSatang = int64(1<<53 - 1)
)

var (
	ErrDraftPending = errors.New("booking draft pending")
	ErrReviewLines  = errors.New("invalid reviewed journal lines")
)

type DraftReview struct {
	ID      string                  `bson:"_id" json:"review_id"`
	ShopID  string                  `bson:"shopid" json:"-"`
	DraftID string                  `bson:"draft_id" json:"-"`
	Version int64                   `bson:"version" json:"version"`
	Lines   []shopbrain.BookingLine `bson:"lines" json:"lines"`
	Actor   string                  `bson:"actor" json:"actor"`
	At      time.Time               `bson:"at" json:"at"`
}

type reviewLine struct {
	Code         string `json:"account_code"`
	Side         string `json:"side"`
	AmountSatang int64  `json:"amount_satang"`
}

func postingAccountNames(chart []shopbrain.Account) map[string]string {
	accounts := make(map[string]string, len(chart))
	for _, account := range chart {
		if account.AllowsPosting() && account.Name != "" {
			accounts[account.Code] = account.Name
		}
	}
	return accounts
}

func validateReviewLines(lines []reviewLine, chart []shopbrain.Account) ([]shopbrain.BookingLine, error) {
	if len(lines) < 2 || len(lines) > maxReviewLines {
		return nil, ErrReviewLines
	}
	accounts := postingAccountNames(chart)
	result := make([]shopbrain.BookingLine, 0, len(lines))
	totals := map[string]int64{"D": 0, "C": 0}
	for _, line := range lines {
		name, known := accounts[line.Code]
		total, side := totals[line.Side]
		if !known || !side || line.AmountSatang <= 0 || line.AmountSatang > maxExactSatang-total {
			return nil, ErrReviewLines
		}
		totals[line.Side] += line.AmountSatang
		result = append(result, shopbrain.BookingLine{Code: line.Code, Name: name, Side: line.Side, AmountSatang: line.AmountSatang})
	}
	if totals["D"] == 0 || totals["D"] != totals["C"] {
		return nil, ErrReviewLines
	}
	return result, nil
}

func (s *Store) reviewCollection() *mongo.Collection {
	return s.jobs.Database().Collection("booking_draft_reviews")
}

func (s *Store) draftReview(ctx context.Context, draft Draft, id string) (DraftReview, error) {
	var review DraftReview
	err := s.reviewCollection().FindOne(ctx, bson.M{"_id": id, "shopid": draft.Source.ShopID, "draft_id": draft.ID}).Decode(&review)
	return review, err
}

func (job Job) rootDraftID(documentID string) string {
	if job.Grouping != nil && documentID != "" {
		for _, document := range job.Grouping.Documents {
			if document.ID == documentID {
				return document.DraftID
			}
		}
		return ""
	}
	return job.DraftID
}

func (job Job) activeDraftID(rootID string) string {
	if head := job.DraftHeads[rootID]; head != "" {
		return head
	}
	return rootID
}

func (s *Store) documentDraft(ctx context.Context, job Job, documentID string) (Draft, error) {
	grouped := job.Grouping != nil && documentID != ""
	draftID := job.activeDraftID(job.rootDraftID(documentID))
	if draftID == "" {
		if grouped {
			return Draft{}, ErrNotFound
		}
		return Draft{}, ErrDraftPending
	}
	draft, err := s.GetDraft(ctx, job.Source.ShopID, draftID)
	if grouped && errors.Is(err, ErrNotFound) {
		return Draft{}, ErrDraftPending
	}
	if err != nil {
		return Draft{}, err
	}
	if draft.Source != job.Source || draft.EvidenceID != job.EvidenceID || (documentID != "" && documentID != draft.DocumentID) {
		return Draft{}, ErrNotFound
	}
	if head := job.ReviewHeads[draft.ID]; head != "" {
		review, err := s.draftReview(ctx, draft, head)
		if err != nil {
			return Draft{}, err
		}
		draft.Review, draft.Version = &review, review.Version
	}
	draft.Save = job.saveFor(draft.DocumentID)
	return draft, nil
}

// publishReview atomically selects one version and records its audit event on
// the job. A regrouping must win or lose the same revision check.
func (s *Store) publishReview(ctx context.Context, job Job, draft Draft, lines []shopbrain.BookingLine, actor string, now time.Time) (Draft, error) {
	initial := job
	selected := initial.activeDraftID(initial.rootDraftID(draft.DocumentID))
	currentHead := job.ReviewHeads[draft.ID]
	review := DraftReview{
		ID: uuid.NewString(), ShopID: job.Source.ShopID, DraftID: draft.ID,
		Version: draft.Version + 1, Lines: lines, Actor: actor, At: now.UTC(),
	}
	if _, err := s.reviewCollection().InsertOne(ctx, review); err != nil {
		return Draft{}, err
	}
	for range 8 {
		filter := jobScope(job.Source.ShopID, job.ID)
		filter["revision"] = job.Revision
		event := Event{
			Sequence: job.Revision + 1, Stage: job.Stage, Status: job.Status, Attempt: job.Attempt,
			At: review.At, Reason: "draft_reviewed", ResultID: review.ID,
			DocumentID: draft.DocumentID, DraftVersion: review.Version, Actor: review.Actor,
		}
		result, err := s.jobs.UpdateOne(ctx, filter, bson.M{
			"$set":  bson.M{"review_heads." + draft.ID: review.ID, "updated_at": review.At},
			"$inc":  bson.M{"revision": 1},
			"$push": bson.M{"events": event},
		})
		if err != nil {
			// The write may have succeeded even if its acknowledgement was lost.
			return Draft{}, err
		}
		if result.MatchedCount == 1 {
			s.logJobEvent(ctx, job, event)
			draft.Review, draft.Version = &review, review.Version
			return draft, nil
		}
		job, err = s.Get(ctx, initial.Source.ShopID, initial.ID)
		if err != nil {
			return Draft{}, err
		}
		if job.saveFor(draft.DocumentID) != nil {
			_, _ = s.reviewCollection().DeleteOne(ctx, bson.M{"_id": review.ID, "shopid": review.ShopID})
			return Draft{}, ErrSaveLocked
		}
		if job.activeDraftID(job.rootDraftID(draft.DocumentID)) != selected || groupingVersion(job) != groupingVersion(initial) ||
			job.Status != initial.Status || job.ReviewHeads[draft.ID] != currentHead {
			_, _ = s.reviewCollection().DeleteOne(ctx, bson.M{"_id": review.ID, "shopid": review.ShopID})
			return Draft{}, ErrVersionConflict
		}
	}
	_, _ = s.reviewCollection().DeleteOne(ctx, bson.M{"_id": review.ID, "shopid": review.ShopID})
	return Draft{}, ErrContention
}

func groupingVersion(job Job) int64 {
	if job.Grouping == nil {
		return 0
	}
	return job.Grouping.Version
}

type reviewRequest struct {
	ShopID          string       `json:"shopid"`
	ExpectedVersion int64        `json:"expected_version"`
	Lines           []reviewLine `json:"lines"`
}

func (h Handlers) review(c *gin.Context) {
	var req reviewRequest
	if !readBookingRequest(c, &req) || !h.allowed(c, req.ShopID) {
		return
	}
	if req.ExpectedVersion < 1 {
		writeError(c, ErrInput)
		return
	}
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, req.ShopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	draft, err := h.Store.documentDraft(ctx, job, c.Param("document_id"))
	if err != nil {
		writeError(c, err)
		return
	}
	if req.ExpectedVersion != draft.Version || job.Status != StatusCompleted || draft.State == DraftGrouping {
		writeError(c, ErrVersionConflict)
		return
	}
	if draft.Reason == originalJournalRequired {
		writeError(c, ErrRelatedActionRequired)
		return
	}
	if draft.Save != nil {
		writeError(c, ErrSaveLocked)
		return
	}
	if err := h.checkCurrentSource(ctx, job.Source); err != nil {
		writeError(c, err)
		return
	}
	chart, err := h.ReviewAccounts(ctx, req.ShopID)
	if err != nil {
		writeError(c, err)
		return
	}
	lines, err := validateReviewLines(req.Lines, chart)
	if err != nil {
		writeError(c, err)
		return
	}
	actor, err := h.actor(c)
	if err != nil {
		writeError(c, err)
		return
	}
	draft, err = h.Store.publishReview(ctx, job, draft, lines, actor, time.Now())
	if err != nil {
		writeError(c, err)
		return
	}
	draft.CanRecalculate = canRecalculate(job, draft)
	c.JSON(http.StatusOK, draft)
}
