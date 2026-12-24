package booking

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var (
	ErrUnauthenticated = errors.New("booking authentication required")
	ErrForbidden       = errors.New("booking permission denied")
)

// ResolveSources returns file groups from the canonical source after
// authentication. It may omit groups that are missing or not ready.
type ResolveSources func(context.Context, string, []string) (map[string]Source, error)

type Handlers struct {
	Store               *Store
	Authorize           func(context.Context, string, string) error
	AuthorizePosting    func(context.Context, string, string) error
	Resolve             ResolveSources
	CheckSourceReview   func(context.Context, Source) error
	JournalLinked       func(context.Context, Source, string, string) (bool, error)
	ReviewActor         func(context.Context, string) (string, error)
	ReviewAccounts      func(context.Context, string) ([]shopbrain.Account, error)
	Ledger              func(context.Context, string, string) ([]LedgerJournal, error)
	OriginalLedger      func(context.Context, string, string) (LedgerJournal, error)
	OriginalWithholding func(context.Context, string, string) (LedgerJournal, error)
	OriginalAdjustment  func(context.Context, string, string) (LedgerJournal, error)
	OriginalPayment     func(context.Context, string, string) (LedgerJournal, error)
	PaymentJournals     func(context.Context, string, string, string, string) ([]LedgerJournal, error)
	TaxInvoiceJournals  func(context.Context, string, []string) ([]LedgerJournal, error)
	AttachmentReader    *EvidenceReader
	OnLedgerConfirmed   func(shopID string)
	DisablePosting      bool
}

func (h Handlers) Register(routes *gin.RouterGroup) {
	if h.Store.Instrumentation != nil {
		routes.Use(h.Store.Instrumentation.traceHTTP)
	}
	routes.POST("/jobs", h.submit)
	routes.GET("/jobs", h.currentJob)
	routes.POST("/jobs/status", h.sourceStatus)
	routes.GET("/jobs/:id", h.job)
	routes.PUT("/jobs/:id/grouping", h.grouping)
	routes.GET("/jobs/:id/evidence", h.evidence)
	routes.GET("/jobs/:id/usage", h.jobUsage)
	routes.GET("/jobs/:id/draft", h.draft)
	routes.GET("/jobs/:id/documents/:document_id/draft", h.draft)
	routes.GET("/jobs/:id/documents/:document_id/draft/versions", h.draftHistory)
	if h.ReviewActor != nil && h.CheckSourceReview != nil {
		routes.PUT("/sources/:group/review", h.reviewSource)
	}
	if h.ReviewActor != nil {
		routes.POST("/jobs/:id/actions", h.readAction)
		routes.POST("/jobs/:id/documents/:document_id/actions", h.documentAction)
	}
	if h.ReviewActor != nil && h.OriginalLedger != nil {
		routes.PUT("/jobs/:id/documents/:document_id/original-journal", h.linkOriginalJournal)
		if h.AttachmentReader != nil {
			routes.GET("/jobs/:id/documents/:document_id/attachment-files", h.attachmentFiles)
			routes.GET("/jobs/:id/documents/:document_id/attachment-files/:file", h.attachmentDownload)
		}
		if h.OriginalWithholding != nil {
			routes.GET("/jobs/:id/documents/:document_id/withholding-check", h.withholdingCheck)
		}
		if h.OriginalAdjustment != nil {
			routes.GET("/jobs/:id/documents/:document_id/adjustment-check", h.adjustmentCheck)
		}
		if h.OriginalPayment != nil && h.PaymentJournals != nil {
			routes.GET("/jobs/:id/documents/:document_id/payment-check", h.paymentCheck)
		}
	}
	if h.ReviewActor != nil && h.ReviewAccounts != nil {
		routes.PATCH("/jobs/:id/documents/:document_id/draft", h.review)
	}
	if h.ReviewActor != nil && h.Ledger != nil {
		routes.GET("/saves", h.groupSaves)
		routes.POST("/jobs/:id/documents/:document_id/confirmations", h.confirmation)
	}
	routes.GET("/batches/:id", h.batch)
}

type submitRequest struct {
	ShopID       string         `json:"shopid"`
	SubmissionID string         `json:"submission_id"`
	Groups       []GroupRequest `json:"groups"`
	RetryUnready bool           `json:"retry_unready,omitempty"`
}

func (h Handlers) submit(c *gin.Context) {
	var req submitRequest
	if !readBookingRequest(c, &req) || !h.allowed(c, req.ShopID) {
		return
	}
	ctx := c.Request.Context()
	// The single-document review sends one group. Uploads and batch recovery
	// opt into retry_unready even when only one member needs to be sent.
	interactive := len(req.Groups) == 1 && !req.RetryUnready
	batch, err := h.Store.beginBatch(ctx, req.ShopID, req.SubmissionID, req.Groups, interactive, time.Now())
	if err != nil {
		writeError(c, err)
		return
	}
	known := outcomeByGroup(batch)
	if len(known) < len(batch.Groups) || (req.RetryUnready && slices.ContainsFunc(batch.Outcomes, func(outcome Outcome) bool { return outcome.ErrorCode == "source_not_ready" })) {
		if err := h.acceptMissing(ctx, batch, known, req.RetryUnready); err != nil {
			writeError(c, err)
			return
		}
		batch, err = h.Store.GetBatch(ctx, req.ShopID, batch.ID)
		if err != nil {
			writeError(c, err)
			return
		}
		known = outcomeByGroup(batch)
	}
	// Outcomes can be persisted by several concurrent requests. Present
	// them in the original submission order regardless of insert timing.
	batch.Outcomes = make([]Outcome, 0, len(known))
	for _, group := range batch.Groups {
		if outcome, ok := known[group.GroupID]; ok {
			batch.Outcomes = append(batch.Outcomes, outcome)
		}
	}
	c.JSON(http.StatusAccepted, batch)
}

func readBookingRequest(c *gin.Context, target any) bool {
	body := http.MaxBytesReader(c.Writer, c.Request.Body, 128<<10)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		writeError(c, ErrInput)
		return false
	}
	return true
}

func (h Handlers) acceptMissing(ctx context.Context, batch Batch, known map[string]Outcome, retry bool) error {
	origin := JobOrigin{BatchID: batch.ID, RequestID: uuid.NewString(), TraceParent: traceParent(ctx)}
	pending := make([]string, 0, len(batch.Groups))
	for _, group := range batch.Groups {
		if outcome, ok := known[group.GroupID]; !ok || (retry && outcome.ErrorCode == "source_not_ready") {
			pending = append(pending, group.GroupID)
		}
	}
	sources, err := h.Resolve(ctx, batch.ShopID, pending)
	if err != nil {
		return err
	}
	for _, group := range batch.Groups {
		if prior, exists := known[group.GroupID]; exists && !(retry && prior.ErrorCode == "source_not_ready") {
			continue
		}
		outcome := Outcome{GroupID: group.GroupID}
		source, found := sources[group.GroupID]
		switch {
		case !found || source.ShopID != batch.ShopID || source.GroupID != group.GroupID:
			outcome.ErrorCode = "source_not_ready"
		case group.Version != "" && group.Version != strings.ToLower(source.Version):
			outcome.ErrorCode = "source_changed"
		default:
			job, err := h.Store.submit(ctx, source, time.Now(), &origin, batch.Interactive)
			if err != nil {
				return err
			}
			outcome.JobID = job.ID
		}
		if err := h.Store.recordOutcome(ctx, batch, outcome); err != nil {
			return err
		}
		h.Store.logIntake(ctx, origin, outcome, batch.Interactive)
	}
	return nil
}

func (h Handlers) job(c *gin.Context) {
	shopID := c.Query("shopid")
	if !h.allowed(c, shopID) {
		return
	}
	job, err := h.Store.Get(c.Request.Context(), shopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	h.writeJob(c, http.StatusOK, job)
}

func (h Handlers) currentJob(c *gin.Context) {
	shopID, groupID := c.Query("shopid"), c.Query("group_id")
	if !h.allowed(c, shopID) {
		return
	}
	if !identifier.MatchString(groupID) {
		writeError(c, ErrInput)
		return
	}
	ctx := c.Request.Context()
	sources, err := h.Resolve(ctx, shopID, []string{groupID})
	if err != nil {
		writeError(c, err)
		return
	}
	source, ok := sources[groupID]
	if !ok || source.ShopID != shopID || source.GroupID != groupID {
		writeError(c, ErrNotFound)
		return
	}
	job, err := h.Store.FindSource(ctx, source)
	if errors.Is(err, ErrNotFound) {
		c.Status(http.StatusNoContent)
		return
	}
	if err != nil {
		writeError(c, err)
		return
	}
	h.writeJob(c, http.StatusOK, job)
}

type groupingRequest struct {
	ShopID          string  `json:"shopid"`
	ExpectedVersion *int64  `json:"expected_version"`
	Documents       [][]int `json:"documents"`
}

func (h Handlers) grouping(c *gin.Context) {
	var req groupingRequest
	if !readBookingRequest(c, &req) || !h.allowed(c, req.ShopID) {
		return
	}
	if req.ExpectedVersion == nil || *req.ExpectedVersion < 0 {
		writeError(c, ErrInput)
		return
	}
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, req.ShopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	if err := h.checkCurrentSource(ctx, job.Source); err != nil {
		writeError(c, err)
		return
	}
	job, err = h.Store.setGrouping(ctx, job, *req.ExpectedVersion, req.Documents, time.Now())
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, job)
}

func (h Handlers) draft(c *gin.Context) {
	shopID := c.Query("shopid")
	if !h.allowed(c, shopID) {
		return
	}
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, shopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	draft, err := h.Store.documentDraft(ctx, job, c.Param("document_id"))
	if err != nil {
		writeError(c, err)
		return
	}
	if requested := c.Query("version"); requested != "" {
		version, err := strconv.ParseInt(requested, 10, 64)
		if err != nil || version < 1 {
			writeError(c, ErrInput)
			return
		}
		archived, err := h.Store.historicDraft(ctx, job, draft, version)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, archived)
		return
	}
	draft.CanRecalculate = h.ReviewActor != nil && canRecalculate(job, draft)
	h.presentRelatedDocument(ctx, job, &draft)
	c.JSON(http.StatusOK, draft)
}

type pageEvidenceView struct {
	PageRef
	Ordinal int            `json:"ordinal"`
	Reading *ExtractedPage `json:"reading,omitempty"`
}

func (h Handlers) evidence(c *gin.Context) {
	shopID := c.Query("shopid")
	if !h.allowed(c, shopID) {
		return
	}
	offset, offsetErr := strconv.Atoi(c.DefaultQuery("offset", "0"))
	limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if offsetErr != nil || limitErr != nil || offset < 0 || limit < 1 || limit > 20 {
		writeError(c, ErrInput)
		return
	}
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, shopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	if job.EvidenceID == "" {
		c.JSON(http.StatusConflict, gin.H{"error": "evidence_pending"})
		return
	}
	evidence, err := h.Store.GetEvidence(ctx, shopID, job.EvidenceID)
	if err != nil {
		writeError(c, err)
		return
	}
	if evidence.Source != job.Source {
		writeError(c, ErrNotFound)
		return
	}
	start := min(offset, len(evidence.Pages))
	stop := min(start+limit, len(evidence.Pages))
	pages := make([]pageEvidenceView, 0, stop-start)
	for index, ref := range evidence.Pages[start:stop] {
		view := pageEvidenceView{PageRef: ref, Ordinal: start + index + 1}
		if ref.ReadID != "" {
			reading, err := h.Store.GetPage(ctx, shopID, ref.ReadID)
			if err != nil {
				writeError(c, err)
				return
			}
			view.Reading = &reading
		}
		pages = append(pages, view)
	}
	c.JSON(http.StatusOK, gin.H{
		"evidence_id": evidence.ID, "model": evidence.Model, "schema": evidence.Schema,
		"pages": pages, "total": len(evidence.Pages),
	})
}

func (h Handlers) batch(c *gin.Context) {
	shopID := c.Query("shopid")
	if !h.allowed(c, shopID) {
		return
	}
	offset, offsetErr := strconv.Atoi(c.DefaultQuery("offset", "0"))
	limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", "50"))
	if offsetErr != nil || limitErr != nil {
		writeError(c, ErrInput)
		return
	}
	view, err := h.Store.BatchStatus(c.Request.Context(), shopID, c.Param("id"), offset, limit)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

func (h Handlers) jobUsage(c *gin.Context) {
	shopID := c.Query("shopid")
	if !h.allowed(c, shopID) {
		return
	}
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, shopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	operations, err := h.Store.providerUsage(ctx, shopID, job.ID)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"job_id": job.ID, "operations": operations})
}

func (h Handlers) allowed(c *gin.Context, shopID string) bool {
	return authorizeShop(c, shopID, h.Authorize)
}

func authorizeShop(c *gin.Context, shopID string, verify func(context.Context, string, string) error) bool {
	if !identifier.MatchString(shopID) {
		writeError(c, ErrInput)
		return false
	}
	token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		writeError(c, ErrUnauthenticated)
		return false
	}
	if err := verify(c.Request.Context(), strings.TrimSpace(token), shopID); err != nil {
		writeError(c, err)
		return false
	}
	return true
}

func writeError(c *gin.Context, err error) {
	code, message := http.StatusServiceUnavailable, "booking_unavailable"
	switch {
	case errors.Is(err, ErrInput):
		code, message = http.StatusBadRequest, "invalid_request"
	case errors.Is(err, ErrUnauthenticated):
		code, message = http.StatusUnauthorized, "unauthorized"
	case errors.Is(err, ErrForbidden):
		code, message = http.StatusForbidden, "forbidden"
	case errors.Is(err, ErrPostingDisabled):
		code, message = http.StatusForbidden, "booking_post_disabled"
	case errors.Is(err, ErrNotFound):
		code, message = http.StatusNotFound, "not_found"
	case errors.Is(err, ErrSubmissionConflict):
		code, message = http.StatusConflict, "submission_conflict"
	case errors.Is(err, ErrVersionConflict):
		code, message = http.StatusConflict, "version_conflict"
	case errors.Is(err, ErrDraftPending):
		code, message = http.StatusConflict, "draft_pending"
	case errors.Is(err, ErrSourceChanged):
		code, message = http.StatusConflict, "source_changed"
	case errors.Is(err, ErrReviewLines):
		code, message = http.StatusUnprocessableEntity, "invalid_review_lines"
	case errors.Is(err, ErrTaxReviewRequired):
		code, message = http.StatusUnprocessableEntity, "tax_review_required"
	case errors.Is(err, ErrLedgerMismatch):
		code, message = http.StatusConflict, "ledger_mismatch"
	case errors.Is(err, ErrLedgerExists):
		code, message = http.StatusConflict, "ledger_exists"
	case errors.Is(err, ErrSaveLocked):
		code, message = http.StatusConflict, "save_locked"
	case errors.Is(err, ErrOriginalChanged):
		code, message = http.StatusConflict, "original_journal_changed"
	case errors.Is(err, ErrOriginalUnverified):
		code, message = http.StatusConflict, "original_journal_unverified"
	case errors.Is(err, ErrRelatedActionRequired):
		code, message = http.StatusConflict, "related_action_required"
	case errors.Is(err, ErrAttachmentUnavailable):
		code, message = http.StatusConflict, "attachment_unavailable"
	}
	c.JSON(code, gin.H{"error": message})
}
