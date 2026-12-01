package booking

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestWholeAttachmentKeepsOriginalBytes(t *testing.T) {
	for _, entry := range []struct {
		media Media
		pages []int
	}{
		{Media{Type: "application/pdf", Data: testPDF()}, []int{1, 2}},
		{Media{Type: "image/png", Data: []byte("image fixture")}, []int{1}},
	} {
		got, err := copySelectedPages(t.Context(), entry.media, entry.pages)
		if err != nil || got.Type != entry.media.Type || !bytes.Equal(got.Data, entry.media.Data) {
			t.Fatalf("complete %s attachment was repackaged: %v", entry.media.Type, err)
		}
	}
}

func TestAttachmentDownloadContainsOnlyLinkedDocumentPages(t *testing.T) {
	store, ctx := testStore(t)
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	dir := t.TempDir()
	partA, partB, combined := filepath.Join(dir, "a.pdf"), filepath.Join(dir, "b.pdf"), filepath.Join(dir, "combined.pdf")
	if err := os.WriteFile(partA, testPDF(), 0600); err != nil {
		t.Fatal(err)
	}
	other := bytes.Replace(testPDF(), []byte("144 144"), []byte("192 192"), 1)
	if err := os.WriteFile(partB, other, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := pdfCommand(ctx, "pdfunite", partA, partB, combined); err != nil {
		t.Fatal(err)
	}
	pdf, err := os.ReadFile(combined)
	if err != nil {
		t.Fatal(err)
	}
	const fileID = "source-four-page-pdf"
	var ocrCalls, fetches int
	reader := &EvidenceReader{
		Store: store, Model: "fixture-model",
		Manifest: func(context.Context, Source) (Manifest, error) {
			return Manifest{Source: job.Source, Pages: []BlobPage{{ID: fileID}}}, nil
		},
		Fetch: func(context.Context, string, BlobPage) (Media, error) {
			fetches++
			return Media{Type: "application/pdf", Data: pdf}, nil
		},
		Extract: func(context.Context, Media) (ExtractedPage, error) {
			ocrCalls++
			p := fixtureExtractedPage()
			p.Fields["document_type"] = Observed{State: ObservationFound, Text: "ใบลดหนี้"}
			p.Fields["document_number"] = Observed{State: ObservationFound, Text: []string{"A", "B"}[(ocrCalls-1)%2]}
			return p, nil
		},
	}
	drafter := DraftService{Store: store}
	worker := NewWorker(store, testProcessor{read: reader.Read, draft: drafter.Draft})
	process := func() {
		t.Helper()
		if ran, err := worker.RunOne(ctx, "shop-a"); !ran || err != nil {
			t.Fatalf("worker ran=%v err=%v", ran, err)
		}
	}
	process()
	process()
	process()
	grouped, err := store.SetGrouping(ctx, "shop-a", job.ID, 0, [][]int{{1, 3}, {2, 4}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	process()
	process()
	original := LedgerJournal{ID: "journal-a", DocNo: "PV-100", UpdatedAt: time.Now().UTC().Truncate(time.Millisecond)}
	router := gin.New()
	Handlers{Store: store, AttachmentReader: reader, Authorize: func(context.Context, string, string) error { return nil },
		Resolve: func(context.Context, string, []string) (map[string]Source, error) {
			return map[string]Source{job.Source.GroupID: job.Source}, nil
		}, ReviewActor: func(context.Context, string) (string, error) { return "accountant", nil },
		OriginalLedger: func(context.Context, string, string) (LedgerJournal, error) { return original, nil },
	}.Register(router.Group("/billscan/api/v1/booking"))
	root := "/jobs/" + job.ID + "/documents/" + grouped.Grouping.Documents[1].ID
	req := `{"shopid":"shop-a","journal_id":"journal-a","docno":"PV-100","expected_version":1,"expected_link_revision":0}`
	if response := requestBooking(router, "PUT", root+"/original-journal", "accountant", req); response.Code != http.StatusOK {
		t.Fatalf("link: %d %s", response.Code, response.Body)
	}
	const query = "?shopid=shop-a&link_revision=1"
	response := requestBooking(router, "GET", root+"/attachment-files"+query, "accountant", "")
	var files []struct{ Pages []int }
	if err := json.Unmarshal(response.Body.Bytes(), &files); response.Code != http.StatusOK || err != nil || len(files) != 1 || !slices.Equal(files[0].Pages, []int{2, 4}) {
		t.Fatalf("unexpected attachment plan: %d %s %v", response.Code, response.Body, err)
	}

	response = requestBooking(router, "GET", root+"/attachment-files/1"+query, "accountant", "")
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/pdf" || !strings.Contains(response.Header().Get("Cache-Control"), "no-store") || ocrCalls != 4 {
		t.Fatalf("unexpected download: %d %v ocr=%d", response.Code, response.Header(), ocrCalls)
	}
	if !strings.Contains(response.Header().Get("Content-Disposition"), grouped.Grouping.Documents[1].ID[:8]) {
		t.Fatalf("download name does not identify the selected document: %s", response.Header().Get("Content-Disposition"))
	}
	output := filepath.Join(dir, "download.pdf")
	if err := os.WriteFile(output, response.Body.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := pdfCommand(ctx, "pdfinfo", "-f", "1", "-l", "2", output)
	if err != nil || !strings.Contains(string(info), "144 x 144") || !strings.Contains(string(info), "192 x 192") || !strings.Contains(string(info), "Pages:           2") {
		t.Fatalf("wrong source pages: %s %v", info, err)
	}
	for i, from := range []string{"2", "4"} {
		selected := []string{"1", "2"}[i]
		a, b := filepath.Join(dir, "before-"+from), filepath.Join(dir, "after-"+from)
		if _, err := pdfCommand(ctx, "pdftoppm", "-r", "40", "-f", from, "-l", from, "-singlefile", combined, a); err != nil {
			t.Fatal(err)
		}
		if _, err := pdfCommand(ctx, "pdftoppm", "-r", "40", "-f", selected, "-l", selected, "-singlefile", output, b); err != nil {
			t.Fatal(err)
		}
		before, errA := os.ReadFile(a + ".ppm")
		after, errB := os.ReadFile(b + ".ppm")
		if errA != nil || errB != nil || !bytes.Equal(before, after) {
			t.Fatalf("rendered page %s changed: %v / %v", from, errA, errB)
		}
	}
	lastFetches := fetches
	if foreign := requestBooking(router, "GET", root+"/attachment-files/1?shopid=shop-b&link_revision=1", "accountant", ""); foreign.Code != http.StatusNotFound || fetches != lastFetches {
		t.Fatalf("foreign request touched source: %d downloads=%d", foreign.Code, fetches)
	}
	original.UpdatedAt = original.UpdatedAt.Add(time.Minute)
	if changed := requestBooking(router, "GET", root+"/attachment-files/1"+query, "accountant", ""); changed.Code != http.StatusConflict || fetches != lastFetches {
		t.Fatalf("stale journal received a file: %d downloads=%d", changed.Code, fetches)
	}
	original.UpdatedAt = original.UpdatedAt.Add(-time.Minute)
	pdf = append(slices.Clone(pdf), []byte("\n% replaced after OCR\n")...)
	if changed := requestBooking(router, "GET", root+"/attachment-files/1"+query, "accountant", ""); changed.Code != http.StatusConflict {
		t.Fatalf("changed source bytes could be downloaded: HTTP %d", changed.Code)
	}
}
