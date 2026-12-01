package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/bosocmputer/account_ocr_gemini/internal/booking"
	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

func TestPrepareHoldoutPrefersUncoveredCases(t *testing.T) {
	candidates := []candidateForReview{
		{tags: []string{"purchase", "image", "posted_vat"}},
		{tags: []string{"sale", "pdf", "posted_vat"}},
		{tags: []string{"purchase", "image", "posted_withholding"}},
	}
	if n := nextHoldoutCandidate(candidates, map[string]int{"purchase": 1, "image": 1}); n != 1 {
		t.Fatalf("expected an unseen sale and PDF, got %d", n)
	}
	if n := nextHoldoutCandidate(candidates, map[string]int{"sale": 1, "pdf": 1, "posted_vat": 1}); n != 2 {
		t.Fatalf("expected an unseen withholding case, got %d", n)
	}
}

func TestPrepareHoldoutKeepsPrivateSourcesAndRequiresIndependentLabels(t *testing.T) {
	original := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	info, err := booking.InspectHoldoutFile(context.Background(), original)
	if err != nil || info.Pages != 1 {
		t.Fatalf("image page inspection failed: %+v, %v", info, err)
	}
	dir := filepath.Join(t.TempDir(), "private")
	doc, err := writeReviewDocument(dir, candidateForReview{
		journal: shopbrain.Journal{DocNo: "REFERENCE", DocumentRef: "fixture-group"},
		tags:    []string{"purchase", "image"},
	}, []privateSourceFile{{info, original}}, 1)
	if err != nil || len(doc.FileSHA256) != 1 || doc.FileSHA256[0] != info.Digest {
		t.Fatalf("prepared source hash mismatch: %+v, %v", doc, err)
	}
	for name, mode := range map[string]os.FileMode{".": 0700, "original-01.jpg": 0600, "posted-reference.json": 0600} {
		stat, err := os.Stat(filepath.Join(dir, name))
		if err != nil || stat.Mode().Perm() != mode {
			t.Fatalf("unexpected permissions at %s: %v, %v", name, stat, err)
		}
	}
	bundle := evaluationManifest{Shops: []evaluationShop{{ID: "shop", Cutoff: "2026-09-01", Documents: []evaluationDocument{doc}}}}
	data, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readEvaluationManifest(bytes.NewReader(data)); err == nil {
		t.Fatal("an unreviewed source was accepted as ground truth")
	}
}
