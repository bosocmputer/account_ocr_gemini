package booking

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type SourceStatus struct {
	GroupID               string           `json:"group_id"`
	SourceVersion         string           `json:"source_version,omitempty"`
	JobID                 string           `json:"job_id,omitempty"`
	Status                string           `json:"status"`
	Stage                 Stage            `json:"stage,omitempty"`
	Reason                string           `json:"reason,omitempty"`
	Documents             []DocumentStatus `json:"documents,omitempty"`
	UnstartedReadRevision int64            `json:"unstarted_read_revision,omitempty"`
}

type DocumentStatus struct {
	DocumentID     string     `json:"document_id,omitempty"`
	Number         string     `json:"document_number,omitempty"`
	Status         string     `json:"status"`
	Reason         string     `json:"reason,omitempty"`
	SaveAttemptID  string     `json:"save_attempt_id,omitempty"`
	AutoCheckUntil *time.Time `json:"auto_check_until,omitempty"`
	BookedDocNo    string     `json:"booked_docno,omitempty"`

	direction, partyCode string
}

type sourceStatusRequest struct {
	ShopID   string   `json:"shopid"`
	GroupIDs []string `json:"group_ids"`
}

func (h Handlers) sourceStatus(c *gin.Context) {
	var req sourceStatusRequest
	if !readBookingRequest(c, &req) || !h.allowed(c, req.ShopID) {
		return
	}
	if len(req.GroupIDs) == 0 || len(req.GroupIDs) > MaxGroups {
		writeError(c, ErrInput)
		return
	}
	seen := make(map[string]bool, len(req.GroupIDs))
	for _, id := range req.GroupIDs {
		if !identifier.MatchString(id) || seen[id] {
			writeError(c, ErrInput)
			return
		}
		seen[id] = true
	}
	ctx := c.Request.Context()
	sources, err := h.Resolve(ctx, req.ShopID, req.GroupIDs)
	if err != nil {
		writeError(c, err)
		return
	}
	status, err := h.Store.sourceStatuses(ctx, req.ShopID, req.GroupIDs, sources)
	if err != nil {
		writeError(c, err)
		return
	}
	h.markBookedInvoices(ctx, req.ShopID, status)
	c.JSON(http.StatusOK, status)
}

// markBookedInvoices names the journal that already uses a bill's tax invoice number.
// It follows the ledger's own rule: a purchase number is unique per creditor, a sales
// number is unique in the shop. A failed lookup leaves the list usable without the mark.
func (h Handlers) markBookedInvoices(ctx context.Context, shopID string, status []SourceStatus) {
	if h.TaxInvoiceJournals == nil {
		return
	}
	var numbers []string
	for _, row := range status {
		for _, document := range row.Documents {
			if document.checksInvoice() {
				numbers = append(numbers, document.Number)
			}
		}
	}
	if len(numbers) == 0 {
		return
	}
	slices.Sort(numbers)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	journals, err := h.TaxInvoiceJournals(ctx, shopID, slices.Compact(numbers))
	if err != nil {
		slog.Warn("booking_invoice_lookup_failed")
		return
	}
	for i := range status {
		for j := range status[i].Documents {
			document := &status[i].Documents[j]
			if !document.checksInvoice() {
				continue
			}
			for _, journal := range journals {
				if journal.DocumentRef != status[i].GroupID && document.sameInvoice(journal) {
					document.BookedDocNo = journal.DocNo
					break
				}
			}
		}
	}
}

func (d DocumentStatus) checksInvoice() bool {
	return d.Number != "" && d.SaveAttemptID == "" && (d.direction == "sale" || d.direction == "purchase" && d.partyCode != "")
}

func (d DocumentStatus) sameInvoice(journal LedgerJournal) bool {
	if (journal.PartyType == 1) != (d.direction == "purchase") || d.direction == "purchase" && journal.Creditor.Code != d.partyCode {
		return false
	}
	return slices.ContainsFunc(journal.VAT, func(vat LedgerVAT) bool { return vat.Number == d.Number })
}

func (s *Store) sourceStatuses(ctx context.Context, shopID string, groups []string, sources map[string]Source) ([]SourceStatus, error) {
	status := make([]SourceStatus, len(groups))
	queries := make([]bson.M, 0, len(groups))
	for i, id := range groups {
		status[i] = SourceStatus{GroupID: id, Status: "source_not_ready"}
		source := sources[id]
		if source.ShopID != shopID || source.GroupID != id || !source.valid() {
			continue
		}
		queries = append(queries, sourceScope(source))
		status[i].Status, status[i].SourceVersion = "not_queued", source.Version
	}
	if len(queries) == 0 {
		return status, nil
	}
	rows, err := s.jobs.Find(ctx, bson.M{"shopid": shopID, "$or": queries}, options.Find().SetProjection(bson.M{
		"job_id": 1, "group_id": 1, "status": 1, "stage": 1, "draft_id": 1, "grouping": 1,
		"attempt": 1, "revision": 1,
		"draft_heads": 1, "save_attempts": 1, "events": bson.M{"$slice": -1},
	}))
	if err != nil {
		return nil, err
	}
	var jobs []Job
	if err := rows.All(ctx, &jobs); err != nil {
		return nil, err
	}
	byGroup := make(map[string]Job, len(jobs))
	draftIDs := make([]string, 0, len(jobs))
	for _, job := range jobs {
		byGroup[job.Source.GroupID] = job
		if job.Grouping != nil {
			for _, document := range job.Grouping.Documents {
				draftIDs = append(draftIDs, job.activeDraftID(document.DraftID))
			}
		} else if job.DraftID != "" {
			draftIDs = append(draftIDs, job.activeDraftID(job.DraftID))
		}
	}
	drafts, err := s.statusDrafts(ctx, shopID, draftIDs)
	if err != nil {
		return nil, err
	}
	for i := range status {
		row := &status[i]
		job, ok := byGroup[row.GroupID]
		if !ok {
			continue
		}
		row.JobID, row.Stage, row.Status = job.ID, job.Stage, string(job.Status)
		if job.Status == StatusQueued && job.Stage == StageEvidence && job.Attempt == 0 {
			row.UnstartedReadRevision = job.Revision
		}
		if len(job.Events) != 0 {
			row.Reason = job.Events[0].Reason
		}
		if job.Grouping != nil {
			for _, document := range job.Grouping.Documents {
				row.Documents = append(row.Documents, documentProgress(job, document.ID, drafts[job.activeDraftID(document.DraftID)]))
			}
		} else if draft, found := drafts[job.activeDraftID(job.DraftID)]; found {
			row.Documents = []DocumentStatus{documentProgress(job, draft.DocumentID, draft)}
		}
		if job.Status == StatusCompleted && len(row.Documents) != 0 {
			row.Status = summarizeDocuments(row.Documents)
		}
	}
	return status, nil
}

func (s *Store) statusDrafts(ctx context.Context, shopID string, ids []string) (map[string]Draft, error) {
	out := make(map[string]Draft, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	cursor, err := s.draftsCollection().Find(ctx, bson.M{"shopid": shopID, "_id": bson.M{"$in": ids}}, options.Find().SetProjection(bson.M{
		"_id": 1, "state": 1, "reason": 1, "document_id": 1, "document_number": 1,
		"advice.direction": 1, "advice.party_code": 1,
	}))
	if err != nil {
		return nil, err
	}
	var drafts []Draft
	if err := cursor.All(ctx, &drafts); err != nil {
		return nil, err
	}
	for _, draft := range drafts {
		out[draft.ID] = draft
	}
	return out, nil
}

func documentProgress(job Job, documentID string, draft Draft) DocumentStatus {
	state := draft.State
	if state == "" {
		state = "draft_pending"
	}
	view := DocumentStatus{DocumentID: documentID, Number: draft.Number, Status: state, Reason: draft.Reason,
		direction: draft.Advice.Direction, partyCode: draft.Advice.PartyCode}
	if save := job.saveFor(documentID); save != nil {
		view.Status, view.SaveAttemptID = save.State, save.ID
		view.Reason = ""
		if save.State == SaveAwaiting {
			view.AutoCheckUntil = save.AutoCheckUntil
		}
	}
	return view
}

func summarizeDocuments(documents []DocumentStatus) string {
	counts := make(map[string]int, len(documents))
	for _, document := range documents {
		counts[document.Status]++
	}
	for _, status := range []string{SaveReview, SaveAwaiting, DraftGrouping, DraftInformation, DraftManual, DraftReady, "draft_pending", SaveConfirmed} {
		if counts[status] != 0 {
			return status
		}
	}
	return "completed"
}
