package booking

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	originalJournalRequired   = "original_journal_required"
	reviewWithholdingEvidence = "review_withholding_evidence"
)

var (
	ErrOriginalChanged       = errors.New("original booking journal changed")
	ErrOriginalUnverified    = errors.New("original booking journal has an unverified save")
	ErrRelatedActionRequired = errors.New("document requires an action against an original journal")
)

type OriginalJournalLink struct {
	ID          string    `bson:"journal_id" json:"journal_id"`
	DocNo       string    `bson:"docno" json:"docno"`
	Date        time.Time `bson:"docdate" json:"docdate,omitzero"`
	BookCode    string    `bson:"bookcode" json:"bookcode,omitempty"`
	DocumentRef string    `bson:"documentref,omitempty" json:"-"`
	VersionAt   time.Time `bson:"journal_version_at" json:"-"`
	Revision    int64     `bson:"revision" json:"revision"`
	Actor       string    `bson:"actor" json:"actor"`
	LinkedAt    time.Time `bson:"linked_at" json:"linked_at"`
}

type RelatedDocument struct {
	NextAction          string               `json:"next_action"`
	Status              string               `json:"status"`
	CanLink             bool                 `json:"can_link"`
	CanExport           bool                 `json:"can_export,omitempty"`
	CanCheckWithholding bool                 `json:"can_check_withholding,omitempty"`
	CanCheckAdjustment  bool                 `json:"can_check_adjustment,omitempty"`
	CanCheckPayment     bool                 `json:"can_check_payment,omitempty"`
	Original            *OriginalJournalLink `json:"original_journal,omitempty"`
}

const reviewPaymentEvidence = "review_payment_evidence"

func relatedAction(documentType string) string {
	name := strings.ToLower(documentType)
	switch {
	case strings.Contains(name, "ใบลดหนี้"), strings.Contains(name, "credit note"):
		return "review_credit_adjustment"
	case strings.Contains(name, "ใบเพิ่มหนี้"), strings.Contains(name, "debit note"):
		return "review_debit_adjustment"
	case strings.Contains(name, "หนังสือรับรองการหักภาษี"), strings.Contains(name, "หนังสือรับรองหัก"), strings.Contains(name, "50 ทวิ"), strings.Contains(name, "50ทวิ"),
		strings.Contains(name, "withholding tax certificate"):
		return reviewWithholdingEvidence
	case strings.Contains(name, "สลิป"), strings.Contains(name, "หลักฐานการโอนเงิน"), strings.Contains(name, "หลักฐานโอนเงิน"), strings.Contains(name, "หลักฐานการชำระเงิน"),
		strings.Contains(name, "หลักฐานชำระเงิน"), strings.Contains(name, "ใบเสร็จรับเงินค่าชำระหนี้"), strings.Contains(name, "transfer slip"),
		strings.Contains(name, "payment confirmation"), strings.Contains(name, "proof of payment"):
		return reviewPaymentEvidence
	default:
		return ""
	}
}

type originalJournalRequest struct {
	ShopID               string `json:"shopid"`
	JournalID            string `json:"journal_id"`
	DocNo                string `json:"docno"`
	ExpectedVersion      int64  `json:"expected_version"`
	ExpectedLinkRevision *int64 `json:"expected_link_revision"`
}

func canLinkOriginal(job Job, draft Draft) bool {
	return job.Status == StatusCompleted && draft.DocumentID != "" && draft.Reason == originalJournalRequired && draft.Save == nil
}

type linkedDocument struct {
	job   Job
	draft Draft
	link  OriginalJournalLink
}

func (h Handlers) prepareLinkedDocument(c *gin.Context) (linkedDocument, bool) {
	shopID := c.Query("shopid")
	if !h.allowed(c, shopID) {
		return linkedDocument{}, false
	}
	revision, err := strconv.ParseInt(c.Query("link_revision"), 10, 64)
	if err != nil || revision < 1 {
		writeError(c, ErrInput)
		return linkedDocument{}, false
	}
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, shopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return linkedDocument{}, false
	}
	documentID := c.Param("document_id")
	draft, err := h.Store.documentDraft(ctx, job, documentID)
	if err != nil {
		writeError(c, err)
		return linkedDocument{}, false
	}
	link := job.OriginalJournals[documentID]
	if !canLinkOriginal(job, draft) || link.Revision != revision {
		writeError(c, ErrVersionConflict)
		return linkedDocument{}, false
	}
	return linkedDocument{job: job, draft: draft, link: link}, true
}

func (h Handlers) verifiedLinkedLedger(ctx context.Context, selected linkedDocument, read func(context.Context, string, string) (LedgerJournal, error)) (LedgerJournal, error) {
	job, link := selected.job, selected.link
	if err := h.checkCurrentSource(ctx, job.Source); err != nil {
		return LedgerJournal{}, err
	}
	ledger, err := read(ctx, job.Source.ShopID, link.ID)
	if errors.Is(err, ErrNotFound) {
		return LedgerJournal{}, ErrOriginalChanged
	}
	if err != nil {
		return LedgerJournal{}, err
	}
	current, err := h.originalJournalSnapshot(ctx, job.Source.ShopID, link.ID, ledger)
	if errors.Is(err, ErrNotFound) || (err == nil && !link.sameJournal(current)) {
		return LedgerJournal{}, ErrOriginalChanged
	}
	if err != nil {
		return LedgerJournal{}, err
	}
	latest, err := h.Store.Get(ctx, job.Source.ShopID, job.ID)
	if err == nil && latest.Revision != job.Revision {
		err = ErrVersionConflict
	}
	return ledger, err
}

func (h Handlers) linkOriginalJournal(c *gin.Context) {
	var req originalJournalRequest
	if !readBookingRequest(c, &req) || !h.allowed(c, req.ShopID) {
		return
	}
	if !identifier.MatchString(req.JournalID) || req.DocNo == "" || len(req.DocNo) > 128 || req.ExpectedVersion < 1 || req.ExpectedLinkRevision == nil || *req.ExpectedLinkRevision < 0 {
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
	if draft.Version != req.ExpectedVersion || !canLinkOriginal(job, draft) {
		writeError(c, ErrVersionConflict)
		return
	}
	if err := h.checkCurrentSource(ctx, job.Source); err != nil {
		writeError(c, err)
		return
	}
	current, err := h.currentOriginalJournal(ctx, req.ShopID, req.JournalID)
	if err != nil {
		writeError(c, err)
		return
	}
	if current.DocNo != req.DocNo {
		writeError(c, ErrOriginalChanged)
		return
	}
	prior := job.OriginalJournals[draft.DocumentID]
	if prior.sameJournal(current) {
		c.JSON(http.StatusOK, h.relatedDocumentView(draft, true, "linked", &prior))
		return
	}
	if prior.Revision != *req.ExpectedLinkRevision {
		writeError(c, ErrVersionConflict)
		return
	}
	actor, err := h.actor(c)
	if err != nil {
		writeError(c, err)
		return
	}
	current.Actor, current.LinkedAt, current.Revision = actor, time.Now().UTC(), prior.Revision+1
	if err := h.Store.setOriginalJournal(ctx, job, draft, current); err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, h.relatedDocumentView(draft, true, "linked", &current))
}

func (s *Store) setOriginalJournal(ctx context.Context, job Job, draft Draft, link OriginalJournalLink) error {
	filter := jobScope(job.Source.ShopID, job.ID)
	filter["revision"] = job.Revision
	event := Event{
		Sequence: job.Revision + 1, Stage: job.Stage, Status: job.Status, Attempt: job.Attempt,
		At: link.LinkedAt, Reason: "original_journal_linked", ResultID: link.ID, Actor: link.Actor,
		DocumentID: draft.DocumentID, DraftVersion: draft.Version,
	}
	result, err := s.jobs.UpdateOne(ctx, filter, bson.M{
		"$set": bson.M{"original_journals." + draft.DocumentID: link, "updated_at": link.LinkedAt},
		"$inc": bson.M{"revision": 1}, "$push": bson.M{"events": event},
	})
	if err != nil {
		return err
	}
	if result.MatchedCount != 1 {
		return ErrVersionConflict
	}
	s.logJobEvent(ctx, job, event)
	return nil
}

func (h Handlers) currentOriginalJournal(ctx context.Context, shopID, id string) (OriginalJournalLink, error) {
	journal, err := h.OriginalLedger(ctx, shopID, id)
	if err != nil {
		return OriginalJournalLink{}, err
	}
	return h.originalJournalSnapshot(ctx, shopID, id, journal)
}

func (h Handlers) originalJournalSnapshot(ctx context.Context, shopID, id string, journal LedgerJournal) (OriginalJournalLink, error) {
	if journal.ID != id || strings.TrimSpace(journal.DocNo) == "" {
		return OriginalJournalLink{}, ErrNotFound
	}
	version := journal.UpdatedAt
	if version.IsZero() {
		version = journal.CreatedAt
	}
	if err := h.Store.requireOriginalJournalApproval(ctx, shopID, journal, version); err != nil {
		return OriginalJournalLink{}, err
	}
	return OriginalJournalLink{ID: journal.ID, DocNo: journal.DocNo, Date: ledgerDay(journal.DocDate), BookCode: journal.BookCode,
		DocumentRef: journal.DocumentRef, VersionAt: version.UTC()}, nil
}

func (s *Store) requireOriginalJournalApproval(ctx context.Context, shopID string, journal LedgerJournal, version time.Time) error {
	var job Job
	err := s.jobs.FindOne(ctx, bson.M{"shopid": shopID, "save_attempts.docno": journal.DocNo},
		options.FindOne().SetProjection(bson.M{"group_id": 1, "save_attempts": bson.M{"$elemMatch": bson.M{"docno": journal.DocNo}}})).Decode(&job)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(job.SaveAttempts) != 1 || job.Source.GroupID != journal.DocumentRef {
		return ErrOriginalUnverified
	}
	attempt := job.SaveAttempts[0]
	if attempt.State != SaveConfirmed || attempt.JournalVersionAt == nil || attempt.JournalID != journal.ID || version.Before(*attempt.JournalVersionAt) {
		return ErrOriginalUnverified
	}
	return nil
}

func (link OriginalJournalLink) sameJournal(current OriginalJournalLink) bool {
	return link.ID == current.ID && link.DocNo == current.DocNo && link.BookCode == current.BookCode && link.DocumentRef == current.DocumentRef &&
		link.Date.Equal(current.Date) && link.VersionAt.Equal(current.VersionAt)
}

func (h Handlers) relatedDocumentView(draft Draft, canLink bool, status string, original *OriginalJournalLink) *RelatedDocument {
	action := relatedAction(draft.DocumentType)
	linked := canLink && status == "linked"
	return &RelatedDocument{NextAction: action, CanLink: canLink, Status: status, Original: original,
		CanExport:           linked && h.AttachmentReader != nil,
		CanCheckWithholding: linked && action == reviewWithholdingEvidence && h.OriginalWithholding != nil,
		CanCheckAdjustment:  linked && isAdjustmentAction(action) && h.OriginalAdjustment != nil,
		CanCheckPayment:     linked && action == reviewPaymentEvidence && h.OriginalPayment != nil && h.PaymentJournals != nil}
}

func (h Handlers) presentRelatedDocument(ctx context.Context, job Job, draft *Draft) {
	if h.OriginalLedger == nil || draft.Reason != originalJournalRequired {
		return
	}
	canLink := h.ReviewActor != nil && canLinkOriginal(job, *draft)
	link, ok := job.OriginalJournals[draft.DocumentID]
	if !ok {
		draft.RelatedDocument = h.relatedDocumentView(*draft, canLink, "select_original", nil)
		return
	}
	current, err := h.currentOriginalJournal(ctx, job.Source.ShopID, link.ID)
	status := "linked"
	switch {
	case errors.Is(err, ErrOriginalUnverified):
		status = "original_unverified"
	case errors.Is(err, ErrNotFound):
		status = "original_missing"
	case err != nil:
		status = "original_unavailable"
	case !link.sameJournal(current):
		status = "original_changed"
	}
	draft.RelatedDocument = h.relatedDocumentView(*draft, canLink, status, &link)
}
