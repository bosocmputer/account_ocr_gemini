package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bosocmputer/account_ocr_gemini/internal/booking"
	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

func TestPrepareHoldoutLimitsOriginalsToAllowedGroups(t *testing.T) {
	allowed, err := parseHoldoutGroups("approved-a, approved-b")
	if err != nil {
		t.Fatal(err)
	}
	journals := []shopbrain.Journal{{DocumentRef: "outside"}, {DocumentRef: "approved-b"}, {DocumentRef: "approved-b-copy"}, {DocumentRef: "approved-a"}}
	var groups []string
	for _, journal := range holdoutReviewDocuments(journals, allowed) {
		groups = append(groups, journal.DocumentRef)
	}
	if !slices.Equal(groups, []string{"approved-b", "approved-a"}) {
		t.Fatalf("unexpected review groups: %v", groups)
	}
	if len(holdoutReviewDocuments(journals, nil)) != len(journals) {
		t.Fatal("unscoped preparation must keep its current selection")
	}
	for _, invalid := range []string{"", "approved-a,", "approved-a, approved-a", "approved a"} {
		if _, err := parseHoldoutGroups(invalid); err == nil {
			t.Fatalf("accepted invalid group scope %q", invalid)
		}
	}
}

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

func TestHoldoutAdjustmentFormatsDistinguishCreditAndDebitNotes(t *testing.T) {
	formats := adjustmentHoldoutFormats([]shopbrain.Template{
		{DocCode: "CN", DocFormat: "CN-YY-####", Description: "รับคืนสินค้า / ใบลดหนี้"},
		{DocCode: "DN", DocFormat: "DN-YY-####", Description: "Debit\tNote"},
		{DocCode: "BOTH", Description: "ใบลดหนี้ / ใบเพิ่มหนี้"},
		{DocCode: "SHARED", Description: "ใบลดหนี้"},
		{DocCode: "SHARED", Description: "ใบเพิ่มหนี้"},
		{DocCode: "INV", Description: "ใบแจ้งหนี้"},
	})
	if formats["CN"] != "credit_note" || formats["DN"] != "debit_note" || formats["INV"] != "" ||
		formats["BOTH"] != "" || formats["SHARED"] != "" || formats["CN-YY-####"] != "" {
		t.Fatalf("adjustments must be matched by unambiguous document format code: %v", formats)
	}
}

func TestHoldoutFindsAdjustmentInGenericJournalDescriptions(t *testing.T) {
	for _, tc := range []struct{ format, journal, name, want string }{
		{"", "บันทึกใบลดหนี้รับคืนสินค้า", "scan.pdf", holdoutCreditNote},
		{"", "", "debit_note_001.pdf", holdoutDebitNote},
		{holdoutCreditNote, "บันทึกใบเพิ่มหนี้", "scan.pdf", ""},
		{"", "เอกสารประกอบ", "ใบลดหนี้-ใบเพิ่มหนี้.pdf", ""},
		{"", "บันทึกการซื้อ", "invoice.pdf", ""},
	} {
		if got := adjustmentHoldoutKind(tc.format, tc.journal, tc.name); got != tc.want {
			t.Fatalf("expected %q, got %q for the adjustment metadata", tc.want, got)
		}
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
