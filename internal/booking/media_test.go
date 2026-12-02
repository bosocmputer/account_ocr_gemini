package booking

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBlobFetcherOnlyReadsScopedBoundedMedia(t *testing.T) {
	fetcher := NewBlobFetcher(NewCatalog(nil, "account.blob.core.windows.net"))
	calls := 0
	fetcher.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		headers := make(http.Header)
		body := io.NopCloser(strings.NewReader(""))
		switch {
		case strings.HasSuffix(req.URL.Path, "redirect"):
			headers.Set("Location", "https://other.example/elsewhere")
			return &http.Response{StatusCode: http.StatusFound, Header: headers, Body: body}, nil
		case strings.HasSuffix(req.URL.Path, "large"):
			return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: body, ContentLength: maxMediaBytes + 1}, nil
		}
		pdf := testPDF()
		return &http.Response{
			StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(pdf)),
			Header: headers, ContentLength: int64(len(pdf)),
		}, nil
	})
	for _, tc := range []struct {
		path string
		code string
	}{
		{"container/shop-b/pdf", "source_not_allowed"},
		{"container/shop-a/redirect", "source_download_failed"},
		{"container/shop-a/large", "file_too_large"},
	} {
		_, err := fetcher.Fetch(context.Background(), "shop-a", BlobPage{URL: "https://account.blob.core.windows.net/" + tc.path})
		var failure *ProcessingError
		if !errors.As(err, &failure) || failure.Code != tc.code {
			t.Fatalf("%s: %v", tc.path, err)
		}
	}
	media, err := fetcher.Fetch(context.Background(), "shop-a", BlobPage{URL: "https://account.blob.core.windows.net/container/shop-a/pdf"})
	if err != nil || media.Type != "application/pdf" || calls != 3 {
		t.Fatalf("bad scoped download: type %q, request count %d, err %v", media.Type, calls, err)
	}
}

func TestPDFSplitsIntoIndependentlyReadablePages(t *testing.T) {
	for _, utility := range []string{"pdfinfo", "pdfseparate"} {
		if _, err := exec.LookPath(utility); err != nil {
			t.Skipf("%s not installed", utility)
		}
	}
	media := Media{Type: "application/pdf", Data: testPDF()}
	pages, err := openMediaPages(context.Background(), media)
	if err != nil {
		t.Fatal(err)
	}
	defer pages.close()
	if pages.count != 2 {
		t.Fatalf("expected two pages, got %d", pages.count)
	}
	for n := 1; n <= pages.count; n++ {
		page, err := pages.read(context.Background(), n)
		if err != nil || page.Type != media.Type || !bytes.HasPrefix(page.Data, []byte("%PDF-")) {
			t.Fatalf("subdocument %d: %v", n, err)
		}
		split, err := openMediaPages(context.Background(), page)
		if err != nil {
			t.Fatal(err)
		}
		if split.count != 1 {
			t.Errorf("subdocument %d has %d pages", n, split.count)
		}
		split.close()
	}
}

func TestEncryptedPDFRemainsVisibleWithoutCallingOCR(t *testing.T) {
	for _, utility := range []string{"pdfinfo", "qpdf"} {
		if _, err := exec.LookPath(utility); err != nil {
			t.Skipf("%s not installed", utility)
		}
	}
	store, ctx := testStore(t)
	dir := t.TempDir()
	plain, locked := filepath.Join(dir, "plain.pdf"), filepath.Join(dir, "locked.pdf")
	if err := os.WriteFile(plain, testPDF(), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "qpdf", "--encrypt", "test-password", "owner-password", "256", "--", plain, locked).CombinedOutput(); err != nil {
		t.Fatalf("generate protected fixture: %v %s", err, out)
	}
	pdf, err := os.ReadFile(locked)
	if err != nil {
		t.Fatal(err)
	}
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	reader := EvidenceReader{
		Store: store, Model: "fixture",
		Manifest: func(_ context.Context, source Source) (Manifest, error) {
			return Manifest{Source: source, Pages: []BlobPage{{ID: "locked-file"}}}, nil
		},
		Fetch: func(context.Context, string, BlobPage) (Media, error) {
			return Media{Data: pdf, Type: "application/pdf"}, nil
		},
		Extract: func(context.Context, Media) (ExtractedPage, error) {
			t.Fatal("sent the password-protected PDF to OCR")
			return ExtractedPage{}, nil
		},
	}
	worker := NewWorker(store, testProcessor{read: reader.Read, draft: (DraftService{Store: store}).Draft})
	for range 2 {
		if ran, err := worker.RunOne(ctx, "shop-a"); err != nil || !ran {
			t.Fatalf("worker stage ran=%v, error=%v", ran, err)
		}
	}
	done, err := store.Get(ctx, "shop-a", job.ID)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := store.GetEvidence(ctx, "shop-a", done.EvidenceID)
	if err != nil || len(evidence.Pages) != 1 || evidence.Pages[0].ErrorCode != "pdf_password_required" || evidence.Pages[0].ReadID != "" {
		t.Fatalf("expected a visible password issue on the source: %+v, %v", evidence, err)
	}
	draft, err := store.GetDraft(ctx, "shop-a", done.DraftID)
	if err != nil || draft.State != DraftManual || draft.Reason != "pdf_password_required" || draft.Advice.Question == "" {
		t.Fatalf("draft should explain how to continue with a protected file: %+v, %v", draft, err)
	}
	_, err = openMediaPages(ctx, Media{Data: []byte("%PDF-1.7\ninvalid"), Type: "application/pdf"})
	var failure *ProcessingError
	if !errors.As(err, &failure) || failure.Code != "pdf_unreadable" {
		t.Fatalf("damaged PDF should stay distinct from a protected file: %v", err)
	}
}

func testPDF() []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 72 72] >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 144 144] >>",
	}
	offsets := make([]int, 0, len(objects))
	for i, o := range objects {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	start := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, start)
	return b.Bytes()
}
