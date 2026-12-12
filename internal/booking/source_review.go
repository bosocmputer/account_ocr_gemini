package booking

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type SourceFacts struct {
	Number string `bson:"document_number,omitempty" json:"document_number,omitempty"`
	Date   string `bson:"document_date,omitempty" json:"document_date,omitempty"`
	Seller string `bson:"seller_name,omitempty" json:"seller_name,omitempty"`
	TaxID  string `bson:"seller_tax_id,omitempty" json:"seller_tax_id,omitempty"`
	Total  *int64 `bson:"total_satang,omitempty" json:"total_satang,omitempty"`
	VAT    *int64 `bson:"vat_satang,omitempty" json:"vat_satang,omitempty"`
}

type SourceReview struct {
	Facts SourceFacts `bson:"facts" json:"facts"`
	Actor string      `bson:"actor" json:"actor"`
	At    time.Time   `bson:"at" json:"at"`
}

func (f *SourceFacts) normalize() bool {
	f.Number = strings.TrimSpace(f.Number)
	f.Date = strings.TrimSpace(f.Date)
	f.Seller = strings.TrimSpace(f.Seller)
	f.TaxID = strings.TrimSpace(f.TaxID)
	if *f == (SourceFacts{}) || len([]rune(f.Number)) > 120 || len([]rune(f.Seller)) > 240 {
		return false
	}
	if f.Date != "" {
		date, err := time.Parse(time.DateOnly, f.Date)
		if err != nil || date.Year() < 1900 || date.Year() > 2199 {
			return false
		}
	}
	if f.TaxID != "" && (len(f.TaxID) != 13 || strings.IndexFunc(f.TaxID, func(r rune) bool { return r < '0' || r > '9' }) != -1) {
		return false
	}
	for _, amount := range []*int64{f.Total, f.VAT} {
		if amount != nil && (*amount < 0 || *amount > 999_999_999_999) {
			return false
		}
	}
	return f.Total == nil || f.VAT == nil || *f.VAT <= *f.Total
}

type sourceReviewRequest struct {
	ShopID   string      `json:"shopid"`
	Version  string      `json:"source_version"`
	Revision *int64      `json:"expected_revision"`
	Facts    SourceFacts `json:"facts"`
}

func (h Handlers) reviewSource(c *gin.Context) {
	var req sourceReviewRequest
	if !readBookingRequest(c, &req) || !h.allowed(c, req.ShopID) {
		return
	}
	source := Source{ShopID: req.ShopID, GroupID: c.Param("group"), Version: req.Version}
	if !source.valid() || req.Revision == nil || *req.Revision < 0 || !req.Facts.normalize() {
		writeError(c, ErrInput)
		return
	}
	ctx := c.Request.Context()
	actor, err := h.actor(c)
	if err != nil {
		writeError(c, err)
		return
	}
	if err := h.CheckSourceReview(ctx, source); err != nil {
		writeError(c, err)
		return
	}
	review := SourceReview{Facts: req.Facts, Actor: actor, At: time.Now().UTC()}
	job, err := h.Store.saveSourceReview(ctx, source, *req.Revision, review)
	if err != nil {
		writeError(c, err)
		return
	}
	h.writeJob(c, http.StatusAccepted, job)
}

func sameSourceReview(a *SourceReview, b SourceReview) bool {
	return a != nil && a.Actor == b.Actor && reflect.DeepEqual(a.Facts, b.Facts)
}

func hasUnappliedSourceReview(job Job, draft Draft) bool {
	review := job.SourceReview
	return job.Grouping == nil && draft.DocumentID != "" && review != nil &&
		(!sameSourceReview(draft.SourceReview, *review) || !draft.SourceReview.At.Equal(review.At))
}

func (s *Store) saveSourceReview(ctx context.Context, source Source, revision int64, review SourceReview) (Job, error) {
	job, err := s.FindSource(ctx, source)
	if errors.Is(err, ErrNotFound) && revision == 0 {
		job, err = s.submitWithReview(ctx, source, review.At, nil, true, &review)
		if err == nil && !sameSourceReview(job.SourceReview, review) {
			err = ErrVersionConflict
		}
		return job, err
	}
	if err != nil {
		return Job{}, err
	}
	repeated := sameSourceReview(job.SourceReview, review)
	// A delayed duplicate still acknowledges the original request. Only a
	// request based on the current revision can retry a failed calculation.
	if repeated && (job.Revision != revision || job.Status != StatusCompleted || job.Grouping != nil) {
		return job, nil
	}
	if job.Revision != revision || job.Grouping != nil {
		return Job{}, ErrVersionConflict
	}
	if job.Status == StatusCompleted {
		draft, err := s.documentDraft(ctx, job, "")
		if err != nil {
			return Job{}, err
		}
		if repeated && !hasUnappliedSourceReview(job, draft) {
			return job, nil
		}
		if !canRecalculate(job, draft) {
			return Job{}, ErrVersionConflict
		}
		return s.queueRecalculationWithReview(ctx, job, draft, review.Actor, "", false, review.At, &review)
	}
	if job.Status != StatusQueued || job.Stage != StageEvidence || job.Attempt != 0 {
		return Job{}, ErrDraftPending
	}
	filter := jobScope(source.ShopID, job.ID)
	filter["revision"] = revision
	event := Event{Sequence: revision + 1, Stage: job.Stage, Status: job.Status, At: review.At, Actor: review.Actor, Reason: "source_document_reviewed"}
	var updated Job
	err = s.jobs.FindOneAndUpdate(ctx, filter, bson.M{
		"$set":  bson.M{"source_review": review, "updated_at": review.At, "interactive": true},
		"$inc":  bson.M{"revision": 1},
		"$push": bson.M{"events": event},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&updated)
	if errors.Is(mapNotFound(err), ErrNotFound) {
		return Job{}, ErrVersionConflict
	}
	if err == nil {
		s.logJobEvent(ctx, updated, event)
	}
	return updated, err
}

func (f SourceFacts) apply(bill *shopbrain.BookingBill, read *billRead) {
	if f.Number != "" {
		bill.Number = f.Number
	}
	if f.Date != "" {
		bill.Date = f.Date
	}
	if f.Seller != "" {
		bill.SellerName = f.Seller
		read.sellerNameConflict = false
	}
	if f.TaxID != "" {
		bill.SellerTaxID = f.TaxID
	}
	if f.Total != nil {
		bill.TotalSatang = *f.Total
		read.totalReported = true
	}
	if f.VAT != nil {
		bill.VATSatang = f.VAT
	}
}
