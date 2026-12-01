package booking

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

func copySelectedPages(ctx context.Context, original Media, selected []int) (Media, error) {
	pages, err := openMediaPages(ctx, original)
	if err != nil {
		return Media{}, err
	}
	defer pages.close()
	previous := 0
	for _, n := range selected {
		if n <= previous || n > pages.count {
			return Media{}, ErrAttachmentUnavailable
		}
		previous = n
	}
	switch {
	case len(selected) == 0:
		return Media{}, ErrAttachmentUnavailable
	case len(selected) == pages.count:
		return original, nil
	case len(selected) == 1:
		return pages.read(ctx, selected[0])
	default:
		return combineSelectedPages(ctx, pages, selected)
	}
}

func combineSelectedPages(ctx context.Context, source mediaPages, selected []int) (Media, error) {
	dir, err := os.MkdirTemp("", "booking-attachment-")
	if err != nil {
		return Media{}, err
	}
	defer os.RemoveAll(dir)
	files := make([]string, 0, len(selected)+1)
	size := 0
	for _, n := range selected {
		page, err := source.read(ctx, n)
		if err != nil {
			return Media{}, err
		}
		size += len(page.Data)
		if size > maxMediaBytes {
			return Media{}, ErrAttachmentUnavailable
		}
		path := filepath.Join(dir, fmt.Sprintf("page-%d.pdf", n))
		if err := os.WriteFile(path, page.Data, 0600); err != nil {
			return Media{}, err
		}
		files = append(files, path)
	}
	output := filepath.Join(dir, "attached-pages.pdf")
	if _, err := pdfCommand(ctx, "pdfunite", append(files, output)...); err != nil {
		return Media{}, err
	}
	return readPDFFile(output)
}
