package booking

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEvidenceRetriesOnlyMissingPages(t *testing.T) {
	store, ctx := testStore(t)
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	pages := []BlobPage{{ID: "p1"}, {ID: "p2"}, {ID: "p3"}}
	seen := map[string]int{}
	newReader := func(s *Store) *EvidenceReader {
		return &EvidenceReader{
			Store: s, Model: "test-model",
			Manifest: func(_ context.Context, source Source) (Manifest, error) {
				return Manifest{Source: source, Pages: pages}, nil
			},
			Fetch: func(_ context.Context, _ string, page BlobPage) (Media, error) {
				return Media{Type: "image/png", Data: []byte(page.ID)}, nil
			},
			Extract: func(_ context.Context, media Media) (ExtractedPage, error) {
				seen[string(media.Data)]++
				if string(media.Data) == "p2" && seen["p2"] == 1 {
					return ExtractedPage{}, &ProcessingError{Code: "provider_rate_limited", Retryable: true}
				}
				return fixtureExtractedPage(), nil
			},
		}
	}
	_, err := newReader(store).Read(ctx, job.Source)
	var failure *ProcessingError
	if !errors.As(err, &failure) || failure.Code != "provider_rate_limited" {
		t.Fatalf("first attempt: %v", err)
	}
	if seen["p1"] != 1 || seen["p3"] != 0 {
		t.Fatalf("unexpected first attempt: %v", seen)
	}
	restarted := newReader(NewStore(store.jobs.Database()))
	id, err := restarted.Read(ctx, job.Source)
	if err != nil || id == "" {
		t.Fatalf("resume: %q, %v", id, err)
	}
	evidence, err := store.GetEvidence(ctx, "shop-a", id)
	if err != nil || evidence.Source != job.Source || len(evidence.Pages) != 3 ||
		evidence.Pages[0].FileID != "p1" || evidence.Pages[2].FileID != "p3" {
		t.Fatalf("evidence missing or out of order: %+v, %v", evidence, err)
	}
	if seen["p1"] != 1 || seen["p2"] != 2 || seen["p3"] != 1 {
		t.Fatalf("completed OCR repeated: %v", seen)
	}
	if _, err := store.GetEvidence(ctx, "shop-b", id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other shop could read evidence: %v", err)
	}
	again, err := restarted.Read(ctx, job.Source)
	if err != nil || again != id || seen["p1"] != 1 || seen["p3"] != 1 {
		t.Fatalf("repeat read: %q, %v, calls %v", again, err, seen)
	}
}

func TestEvidenceDetectsChangedBytesBeforeCompleting(t *testing.T) {
	store, ctx := testStore(t)
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	data := []byte("first")
	reads := 0
	reader := &EvidenceReader{
		Store: store, Model: "test-model",
		Manifest: func(_ context.Context, source Source) (Manifest, error) {
			return Manifest{Source: source, Pages: []BlobPage{{ID: "p1"}}}, nil
		},
		Fetch: func(context.Context, string, BlobPage) (Media, error) {
			return Media{Type: "image/png", Data: data}, nil
		},
		Extract: func(context.Context, Media) (ExtractedPage, error) {
			reads++
			return ExtractedPage{}, &ProcessingError{Code: "provider_rate_limited", Retryable: true}
		},
	}
	if _, err := reader.Read(ctx, job.Source); err == nil {
		t.Fatal("expected first attempt to fail")
	}
	data = []byte("changed")
	_, err := reader.Read(ctx, job.Source)
	var failure *ProcessingError
	if !errors.As(err, &failure) || failure.Code != "source_changed" || reads != 1 {
		t.Fatalf("changed content was sent for OCR: %d, %v", reads, err)
	}
}

func fixtureExtractedPage() ExtractedPage {
	fields := make(map[string]Observed)
	for _, field := range evidenceFieldNames {
		fields[field] = Observed{State: ObservationMissing}
	}
	fields["document_number"] = Observed{State: ObservationFound, Text: "B-020"}
	fields["total"] = Observed{State: ObservationFound, Text: "107.00"}
	return ExtractedPage{Fields: fields, InputTokens: 101, OutputTokens: 54}
}

func TestDecodePageRejectsFieldsOutsideEvidenceContract(t *testing.T) {
	input, err := json.Marshal(struct {
		Fields map[string]Observed `json:"fields"`
	}{fixtureExtractedPage().Fields})
	if err != nil {
		t.Fatal(err)
	}
	result, err := decodePage(input)
	if err != nil || result.Fields["total"].Text != "107.00" {
		t.Fatalf("valid facts: %+v, %v", result, err)
	}
	for _, invalid := range []string{
		strings.Replace(string(input), `"total":`, `"journal_entry":`, 1),
		strings.Replace(string(input), `"text":"107.00"`, `"text":107.00`, 1),
		string(input) + "{}",
		strings.Replace(string(input), `"state":"found"`, `"state":"trusted"`, 1),
	} {
		if _, err := decodePage([]byte(invalid)); err == nil {
			t.Fatalf("accepted invalid response shape: %s", invalid)
		}
	}
}
