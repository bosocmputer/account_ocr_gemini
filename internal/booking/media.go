package booking

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	maxMediaBytes = 12 << 20
	maxPDFPages   = 200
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
	dir, err := os.MkdirTemp("", "booking-pdf-")
	if err != nil {
		return mediaPages{}, &ProcessingError{Code: "pdf_reader_unavailable", Retryable: true}
	}
	closePages := func() { _ = os.RemoveAll(dir) }
	original := filepath.Join(dir, "original.pdf")
	if err := os.WriteFile(original, source.Data, 0600); err != nil {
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
			number := strconv.Itoa(page)
			pattern := filepath.Join(dir, "page-%d.pdf")
			out := filepath.Join(dir, fmt.Sprintf("page-%d.pdf", page))
			if _, err := pdfCommand(ctx, "pdfseparate", "-f", number, "-l", number, original, pattern); err != nil {
				return Media{}, err
			}
			defer os.Remove(out)
			return readPDFFile(out)
		},
	}, nil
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

func pdfPageCount(ctx context.Context, filename string) (int, error) {
	info, err := pdfCommand(ctx, "pdfinfo", filename)
	if err != nil {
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
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"LANG=C", "LC_ALL=C"}
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, exec.ErrNotFound) {
		return nil, &ProcessingError{Code: "pdf_reader_unavailable"}
	}
	if err != nil {
		return nil, &ProcessingError{Code: "pdf_unreadable"}
	}
	return output, nil
}
