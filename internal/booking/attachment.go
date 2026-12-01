package booking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
)

var ErrAttachmentUnavailable = errors.New("booking attachment cannot be prepared from the stored evidence")

type attachmentFile struct {
	Number int   `json:"file_number"`
	Pages  []int `json:"pages"`
	id     string
}

type attachmentSelection struct {
	job   Job
	link  OriginalJournalLink
	files []attachmentFile
}

func (h Handlers) prepareAttachment(c *gin.Context) (attachmentSelection, bool) {
	shopID := c.Query("shopid")
	if !h.allowed(c, shopID) {
		return attachmentSelection{}, false
	}
	revision, err := strconv.ParseInt(c.Query("link_revision"), 10, 64)
	if err != nil || revision < 1 {
		writeError(c, ErrInput)
		return attachmentSelection{}, false
	}
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, shopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return attachmentSelection{}, false
	}
	documentID := c.Param("document_id")
	draft, err := h.Store.documentDraft(ctx, job, documentID)
	if err != nil {
		writeError(c, err)
		return attachmentSelection{}, false
	}
	link := job.OriginalJournals[documentID]
	if !canLinkOriginal(job, draft) || link.Revision != revision {
		writeError(c, ErrVersionConflict)
		return attachmentSelection{}, false
	}
	if err := h.verifyAttachmentJournal(ctx, shopID, link); err != nil {
		writeError(c, err)
		return attachmentSelection{}, false
	}
	files, err := h.Store.selectedAttachmentPages(ctx, job, documentID)
	if err != nil {
		writeError(c, err)
		return attachmentSelection{}, false
	}
	return attachmentSelection{job: job, link: link, files: files}, true
}

func (h Handlers) verifyAttachmentJournal(ctx context.Context, shopID string, link OriginalJournalLink) error {
	current, err := h.currentOriginalJournal(ctx, shopID, link.ID)
	if errors.Is(err, ErrNotFound) || (err == nil && !link.sameJournal(current)) {
		return ErrOriginalChanged
	}
	return err
}

func (s *Store) selectedAttachmentPages(ctx context.Context, job Job, documentID string) ([]attachmentFile, error) {
	evidence, err := s.GetEvidence(ctx, job.Source.ShopID, job.EvidenceID)
	if err != nil {
		return nil, err
	}
	if evidence.Source != job.Source {
		return nil, ErrSourceChanged
	}
	if job.Grouping != nil {
		var ordinals []int
		for _, document := range job.Grouping.Documents {
			if document.ID == documentID {
				ordinals = document.Pages
				break
			}
		}
		evidence, err = documentEvidence(evidence, ordinals)
		if err != nil {
			return nil, ErrAttachmentUnavailable
		}
	}
	var files []attachmentFile
	for _, page := range evidence.Pages {
		if page.FileNumber < 1 || page.PageNumber < 1 || page.ErrorCode != "" || page.ReadID == "" || !identifier.MatchString(page.FileID) {
			return nil, ErrAttachmentUnavailable
		}
		if len(files) == 0 || files[len(files)-1].Number < page.FileNumber {
			files = append(files, attachmentFile{Number: page.FileNumber, Pages: []int{page.PageNumber}, id: page.FileID})
			continue
		}
		file := &files[len(files)-1]
		if file.Number != page.FileNumber || file.id != page.FileID || file.Pages[len(file.Pages)-1] >= page.PageNumber {
			return nil, ErrAttachmentUnavailable
		}
		file.Pages = append(file.Pages, page.PageNumber)
	}
	if len(files) == 0 {
		return nil, ErrAttachmentUnavailable
	}
	return files, nil
}

func (h Handlers) attachmentFiles(c *gin.Context) {
	selection, ok := h.prepareAttachment(c)
	if !ok {
		return
	}
	if err := h.checkCurrentSource(c.Request.Context(), selection.job.Source); err != nil {
		writeError(c, err)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, selection.files)
}

func (h Handlers) attachmentDownload(c *gin.Context) {
	number, err := strconv.Atoi(c.Param("file"))
	if err != nil || number < 1 {
		writeError(c, ErrInput)
		return
	}
	selection, ok := h.prepareAttachment(c)
	if !ok {
		return
	}
	for _, file := range selection.files {
		if file.Number == number {
			h.sendAttachment(c, selection, file)
			return
		}
	}
	writeError(c, ErrNotFound)
}

func (h Handlers) sendAttachment(c *gin.Context, selection attachmentSelection, file attachmentFile) {
	ctx := c.Request.Context()
	job := selection.job
	media, err := h.AttachmentReader.attachmentMedia(ctx, job.Source, file)
	if err != nil {
		writeError(c, err)
		return
	}
	extension := map[string]string{"application/pdf": "pdf", "image/jpeg": "jpg", "image/png": "png", "image/webp": "webp"}[media.Type]
	if extension == "" {
		writeError(c, ErrAttachmentUnavailable)
		return
	}
	latest, err := h.Store.Get(ctx, job.Source.ShopID, job.ID)
	if err != nil || latest.Revision != job.Revision {
		if err == nil {
			err = ErrVersionConflict
		}
		writeError(c, err)
		return
	}
	if err := h.verifyAttachmentJournal(ctx, job.Source.ShopID, selection.link); err != nil {
		writeError(c, err)
		return
	}
	documentID := c.Param("document_id")
	name := fmt.Sprintf("shop-brain-%s-%s-file-%d.%s", job.ID[:min(len(job.ID), 8)], documentID[:min(len(documentID), 8)], file.Number, extension)
	if h.Store.Logger != nil {
		fields := append(bookingJobAttributes(job), slog.String("document_id", documentID), slog.Int("file_number", file.Number), slog.Int("page_count", len(file.Pages)))
		h.Store.Logger.LogAttrs(ctx, slog.LevelInfo, "booking_attachment_prepared", appendTraceLogFields(fields, ctx, job)...)
	}
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, media.Type, media.Data)
}

func (r EvidenceReader) attachmentMedia(ctx context.Context, source Source, file attachmentFile) (Media, error) {
	manifest, err := r.Manifest(ctx, source)
	if errors.Is(err, ErrNotFound) || (err == nil && manifest.Source != source) {
		return Media{}, ErrSourceChanged
	}
	if err != nil {
		return Media{}, err
	}
	if file.Number > len(manifest.Pages) || manifest.Pages[file.Number-1].ID != file.id {
		return Media{}, ErrSourceChanged
	}
	media, err := r.Fetch(ctx, source.ShopID, manifest.Pages[file.Number-1])
	if err != nil {
		return Media{}, err
	}
	if err := r.Store.verifyFilePin(ctx, source.ShopID, sourceFileKey(source, file.Number), fileDigest(media.Data)); err != nil {
		return Media{}, err
	}
	return copySelectedPages(ctx, media, file.Pages)
}
