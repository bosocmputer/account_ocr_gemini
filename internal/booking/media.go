package booking

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	maxMediaBytes       = 12 << 20
	maxPDFPages         = 200
	pdfPasswordRequired = "pdf_password_required"
)

type BlobFetcher struct {
	catalog *Catalog
	client  *http.Client
}

func NewBlobFetcher(catalog *Catalog) *BlobFetcher {
	return &BlobFetcher{
		catalog: catalog,
		client: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (f *BlobFetcher) Fetch(ctx context.Context, shopID string, file BlobPage) (Media, error) {
	if _, ok := f.catalog.blobIdentity(shopID, file.URL); !ok {
		return Media{}, &ProcessingError{Code: "source_not_allowed"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, file.URL, nil)
	if err != nil {
		return Media{}, &ProcessingError{Code: "source_not_allowed"}
	}
	response, err := f.client.Do(request)
	if err != nil {
		return Media{}, &ProcessingError{Code: "source_download_failed", Retryable: true}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Media{}, &ProcessingError{
			Code:      "source_download_failed",
			Retryable: response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500,
		}
	}
	if response.ContentLength > maxMediaBytes {
		return Media{}, &ProcessingError{Code: "file_too_large"}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxMediaBytes+1))
	if err != nil {
		return Media{}, &ProcessingError{Code: "source_download_failed", Retryable: true}
	}
	return supportedMedia(data)
}

func supportedMedia(data []byte) (Media, error) {
	if len(data) > maxMediaBytes {
		return Media{}, &ProcessingError{Code: "file_too_large"}
	}
	switch kind := http.DetectContentType(data); kind {
	case "application/pdf", "image/jpeg", "image/png", "image/webp":
		return Media{Type: kind, Data: data}, nil
	default:
		return Media{}, &ProcessingError{Code: "unsupported_media"}
	}
}

type mediaPages struct {
	count int
	read  func(context.Context, int) (Media, error)
	close func()
}

func openMediaPages(ctx context.Context, source Media) (mediaPages, error) {
	if source.Type != "application/pdf" {
		return mediaPages{
			count: 1,
			read:  func(context.Context, int) (Media, error) { return source, nil },
			close: func() {},
		}, nil
	}
	original, err := os.CreateTemp("", "booking-pdf-")
	if err != nil {
		return mediaPages{}, &ProcessingError{Code: "pdf_reader_unavailable", Retryable: true}
	}
	closePages := func() { _ = original.Close() }
	// Poppler needs a seekable PDF. Remove the directory entry before writing
	// so the kernel releases the file even if the worker dies without cleanup.
	if err := os.Remove(original.Name()); err != nil {
		closePages()
		return mediaPages{}, &ProcessingError{Code: "pdf_reader_unavailable", Retryable: true}
	}
	if _, err := original.WriteAt(source.Data, 0); err != nil {
		closePages()
		return mediaPages{}, &ProcessingError{Code: "pdf_reader_unavailable", Retryable: true}
	}
	count, err := pdfPageCount(ctx, original)
	if err != nil {
		closePages()
		return mediaPages{}, err
	}
	return mediaPages{
		count: count,
		close: closePages,
		read: func(ctx context.Context, page int) (Media, error) {
			return separatePDFPage(ctx, original, page)
		},
	}, nil
}

func separatePDFPage(ctx context.Context, original *os.File, page int) (Media, error) {
	if _, err := original.Seek(0, io.SeekStart); err != nil {
		return Media{}, &ProcessingError{Code: "pdf_reader_unavailable", Retryable: true}
	}
	number := strconv.Itoa(page)
	cmd := newPDFCommand(ctx, "pdfseparate", "-f", number, "-l", number, "/dev/stdin", "/dev/stdout")
	var pageOutput limitedPDFOutput
	cmd.Stdin, cmd.Stdout = original, &pageOutput
	err := cmd.Run()
	if pageOutput.tooLarge {
		return Media{}, &ProcessingError{Code: "pdf_page_too_large"}
	}
	if err := pdfCommandError(ctx, err); err != nil {
		return Media{}, err
	}
	data := pageOutput.contents.Bytes()
	if len(data) == 0 {
		return Media{}, &ProcessingError{Code: "pdf_page_unreadable"}
	}
	return Media{Type: "application/pdf", Data: data}, nil
}

type limitedPDFOutput struct {
	contents bytes.Buffer
	tooLarge bool
}

func (o *limitedPDFOutput) Write(p []byte) (int, error) {
	if len(p) > maxMediaBytes-o.contents.Len() {
		o.tooLarge = true
		return 0, &ProcessingError{Code: "pdf_page_too_large"}
	}
	return o.contents.Write(p)
}

func readPDFFile(path string) (Media, error) {
	file, err := os.Open(path)
	if err != nil {
		return Media{}, &ProcessingError{Code: "pdf_page_unreadable"}
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxMediaBytes+1))
	if err != nil || len(data) == 0 {
		return Media{}, &ProcessingError{Code: "pdf_page_unreadable"}
	}
	if len(data) > maxMediaBytes {
		return Media{}, &ProcessingError{Code: "pdf_page_too_large"}
	}
	return Media{Type: "application/pdf", Data: data}, nil
}

func pdfPageCount(ctx context.Context, original *os.File) (int, error) {
	cmd := newPDFCommand(ctx, "pdfinfo", "/dev/stdin")
	cmd.Stdin = original
	info, runErr := cmd.Output()
	if err := pdfCommandError(ctx, runErr); err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(string(info), "\n") {
		label, value, found := strings.Cut(line, ":")
		if found && label == "Pages" {
			count, err := strconv.Atoi(strings.TrimSpace(value))
			if err == nil && count > 0 {
				if count > maxPDFPages {
					return 0, &ProcessingError{Code: "pdf_too_many_pages"}
				}
				return count, nil
			}
		}
	}
	return 0, &ProcessingError{Code: "pdf_unreadable"}
}

func pdfCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	output, runErr := newPDFCommand(ctx, name, args...).Output()
	if err := pdfCommandError(ctx, runErr); err != nil {
		return nil, err
	}
	return output, nil
}

func newPDFCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"LANG=C", "LC_ALL=C"}
	return cmd
}

func pdfCommandError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, exec.ErrNotFound) {
		return &ProcessingError{Code: "pdf_reader_unavailable"}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && bytes.Contains(exit.Stderr, []byte("Command Line Error: Incorrect password\n")) {
		return &ProcessingError{Code: pdfPasswordRequired}
	}
	if err != nil {
		return &ProcessingError{Code: "pdf_unreadable"}
	}
	return nil
}
