package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/bosocmputer/account_ocr_gemini/internal/booking"
	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

const sample = `{"shops":[{"shop_id":"shop-fixture","cutoff":"2026-09-01","documents":[{"group_id":"group-fixture","file_sha256":["0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"],"label":{"pages":[{"document_number":{"state":"found","text":"P-1"}}],"state":"ready_for_review"}}]}]}`

func TestEvaluationManifestRequiresReviewedSourcesAndExplicitScope(t *testing.T) {
	manifest, err := readEvaluationManifest(strings.NewReader(sample))
	if err != nil || len(manifest.Shops) != 1 || len(manifest.Shops[0].Documents) != 1 {
		t.Fatalf("reviewed case rejected: %v", err)
	}
	for _, input := range []string{
		strings.Replace(sample, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "unverified", 1),
		strings.Replace(sample, `"pages":[{"document_number":{"state":"found","text":"P-1"}}],`, "", 1),
		strings.Replace(sample, "2026-09-01", "October", 1),
		strings.Replace(sample, `"group_id":`, `"blob_url":`, 1),
		sample + "{}",
	} {
		if _, err := readEvaluationManifest(strings.NewReader(input)); err == nil {
			t.Fatal("accepted a manifest without a valid reviewed source and scope")
		}
	}
}

func TestHoldoutReplayMatchesLiveScoringIncludingFailedOCR(t *testing.T) {
	approved, err := readEvaluationManifest(strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	scope, err := readEvaluationScope(strings.NewReader(sample), false)
	if err != nil || scope.Shops[0].Documents[0].Label.State != "" {
		t.Fatalf("capture should keep scope without any labels: %v", err)
	}
	var outcomes []booking.HoldoutObservation
	eval := booking.HoldoutEvaluator{
		Extract: func(context.Context, booking.Media) (booking.ExtractedPage, error) {
			return booking.ExtractedPage{}, errors.New("provider failed")
		},
		Drafts: booking.DraftService{Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			t.Fatal("drafting after provider failure")
			return shopbrain.BookingAdvice{}, nil
		}},
		Observe: func(outcome booking.HoldoutObservation) { outcomes = append(outcomes, outcome) },
	}
	shop, doc := approved.Shops[0], approved.Shops[0].Documents[0]
	report, err := eval.Run(context.Background(), []booking.HoldoutCase{{ShopID: shop.ID, GroupID: doc.GroupID,
		Files: [][]byte{{0xff, 0xd8, 0xff, 0xe0}}, Label: doc.Label}}, booking.HoldoutLimits{Pages: 1})
	if err != nil {
		t.Fatal(err)
	}
	capture := holdoutCapture{Version: holdoutCaptureVersion, Scope: scope, Outcomes: outcomes,
		Result: holdoutResult{Model: "fixture", Basis: holdoutBasis, PageCap: 1, Metrics: report}}
	replayed, err := capture.score(approved)
	if err != nil || !reflect.DeepEqual(replayed.Metrics, report) || report.Shops[shop.ID].Expected.Labels != 1 {
		t.Fatalf("replay did not preserve live failures and denominators: %+v (%v)", replayed.Metrics, err)
	}
	for _, input := range []string{
		strings.Replace(sample, "2026-09-01", "2026-10-01", 1),
		strings.Replace(sample, "01234567", "12345678", 1),
		strings.Replace(sample, "group-fixture", "another-group", 1),
	} {
		other, err := readEvaluationManifest(strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := capture.score(other); err == nil {
			t.Fatal("scored labels for a different capture scope")
		}
	}
	capture.Outcomes = nil
	if _, err := capture.score(approved); err == nil {
		t.Fatal("scored a capture missing a document outcome")
	}
}
