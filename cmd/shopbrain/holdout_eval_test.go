package main

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/bosocmputer/account_ocr_gemini/internal/booking"
	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

func TestHoldoutPartialReplayScoresOnlyApprovedDocuments(t *testing.T) {
	approved, err := readEvaluationManifest(strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	scope, err := readEvaluationScope(strings.NewReader(sample), false)
	if err != nil {
		t.Fatal(err)
	}
	first := scope.Shops[0].Documents[0]
	second := first
	second.GroupID = "another-document"
	scope.Shops[0].Documents = []evaluationDocument{second, first}
	outcome := func(id string) booking.HoldoutObservation {
		return booking.HoldoutObservation{ShopID: scope.Shops[0].ID, GroupID: id, PageCount: 1,
			State: booking.DraftReady, Pages: approved.Shops[0].Documents[0].Label.Pages}
	}
	capture := holdoutCapture{Version: holdoutCaptureVersion, Scope: scope,
		Result:   holdoutResult{Model: "fixture", Basis: holdoutBasis},
		Outcomes: []booking.HoldoutObservation{outcome(second.GroupID), outcome(first.GroupID)},
	}
	if _, err := capture.score(approved, false); err == nil {
		t.Fatal("strict replay accepted an incomplete review")
	}
	result, err := capture.score(approved, true)
	if err != nil || result.Coverage == nil || result.Coverage.Reviewed != 1 || result.Coverage.Captured != 2 ||
		result.Metrics.Shops[scope.Shops[0].ID].Cases != 1 {
		t.Fatalf("partial results counted unreviewed documents: %+v, %v", result, err)
	}
	capture.Result.Basis = invoiceDedupHoldoutBasis
	if old, err := capture.score(approved, true); err != nil || old.Basis != invoiceDedupHoldoutBasis {
		t.Fatalf("replay should preserve the previous evaluation basis: %+v, %v", old, err)
	}
	approved.Shops[0].Documents[0].FileSHA256 = []string{strings.Repeat("f", 64)}
	if _, err := capture.score(approved, true); err == nil {
		t.Fatal("partial replay accepted different original bytes")
	}
}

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
		Result: holdoutResult{Model: "fixture", Basis: legacyHoldoutBasis, PageCap: 1, Metrics: report}}
	replayed, err := capture.score(approved, false)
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
		if _, err := capture.score(other, false); err == nil {
			t.Fatal("scored labels for a different capture scope")
		}
	}
	capture.Outcomes = nil
	if _, err := capture.score(approved, false); err == nil {
		t.Fatal("scored a capture missing a document outcome")
	}
}

func TestHoldoutGeminiCostIncludesThinkingAndCacheWithoutPricingMissingCalls(t *testing.T) {
	rates, err := parseHoldoutGeminiRates("0.25,0.025,1.50")
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"1,2", "1,NaN,2", "1,0,-1", "1,0,Inf"} {
		if _, err := parseHoldoutGeminiRates(invalid); err == nil {
			t.Fatalf("invalid rates accepted: %q", invalid)
		}
	}
	usage := &booking.HoldoutGeminiUsage{
		OCR:      booking.HoldoutGeminiOperation{Calls: 1, CallsWithUsage: 1, InputTokens: 1000, CachedInputTokens: 200, OutputTokens: 100, TotalTokens: 1200},
		Proposal: booking.HoldoutGeminiOperation{Calls: 1, CallsWithUsage: 1, InputTokens: 500, OutputTokens: 100, TotalTokens: 600},
	}
	result := holdoutResult{Coverage: &holdoutReviewCoverage{}, Metrics: booking.HoldoutReport{GeminiUsage: usage, VerifiedReadyDrafts: 2}}
	cost := result.estimateGeminiCost(rates)
	if !cost.Complete || math.Abs(cost.OCRUSD-0.000505) > 1e-12 || math.Abs(cost.ProposalUSD-0.000275) > 1e-12 ||
		cost.USDPerVerifiedDraft == nil || math.Abs(*cost.USDPerVerifiedDraft-0.00039) > 1e-12 {
		t.Fatalf("unexpected spend estimate: %+v", cost)
	}
	result.Coverage.UsageMissingDocuments = 1
	if cost := result.estimateGeminiCost(rates); cost.Complete || cost.USDPerVerifiedDraft != nil || cost.KnownTotalUSD == 0 {
		t.Fatalf("missing documents should not convert known costs into a complete estimate: %+v", cost)
	}
	result.Coverage.UsageMissingDocuments = 0
	usage.OCR.Calls++
	if cost := result.estimateGeminiCost(rates); cost.Complete || cost.USDPerVerifiedDraft != nil || cost.KnownTotalUSD == 0 {
		t.Fatalf("missing calls should not convert known costs into a complete estimate: %+v", cost)
	}
	usage.OCR.Calls--
	result.Metrics.VerifiedReadyDrafts = 0
	if cost := result.estimateGeminiCost(rates); !cost.Complete || cost.USDPerVerifiedDraft != nil {
		t.Fatalf("there is no cost per verified draft before review: %+v", cost)
	}
	result.Metrics.GeminiUsage = nil
	if cost := result.estimateGeminiCost(rates); cost.Complete || cost.USDPerVerifiedDraft != nil || cost.CallsWithUsage != 0 {
		t.Fatalf("legacy usage is unknown: %+v", cost)
	}
}

func TestHoldoutReplayRecomputesReviewedCountsAndUsageFromCapturedCases(t *testing.T) {
	approved, err := readEvaluationManifest(strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	scope, err := readEvaluationScope(strings.NewReader(sample), false)
	if err != nil {
		t.Fatal(err)
	}
	shop := &approved.Shops[0]
	doc := &shop.Documents[0]
	doc.Label.Pages[0]["document_type"] = booking.Observed{State: booking.ObservationFound, Text: "ใบเสร็จรับเงิน"}
	doc.Label.Pages[0]["document_date"] = booking.Observed{State: booking.ObservationFound, Text: "2026-11-30"}
	doc.Label.Pages[0]["total"] = booking.Observed{State: booking.ObservationFound, Text: "10.00"}
	doc.Label.Pages[0]["seller_tax_id"] = booking.Observed{State: booking.ObservationMissing}
	doc.Label.Pages[0]["buyer_tax_id"] = booking.Observed{State: booking.ObservationMissing}
	doc.Label.Lines = []shopbrain.BookingLine{{Code: "100", Side: "D", AmountSatang: 1000}, {Code: "200", Side: "C", AmountSatang: 1000}}
	zero := int64(0)
	doc.Label.VAT = &booking.HoldoutTaxLabel{Amount: &zero}
	doc.Label.WHT = &booking.HoldoutTaxLabel{Amount: &zero}
	noTax := booking.TaxReview{State: booking.TaxNotApplicable, AmountSatang: &zero}
	usage := &booking.HoldoutGeminiUsage{OCR: booking.HoldoutGeminiOperation{Calls: 1, CallsWithUsage: 1, TotalTokens: 120}}
	capture := holdoutCapture{Version: holdoutCaptureVersion, Scope: scope,
		Result: holdoutResult{Model: "fixture", Basis: holdoutBasis, PageCap: 1, Metrics: booking.HoldoutReport{
			VerifiedReadyDrafts: 3, GeminiUsage: usage,
		}},
		Outcomes: []booking.HoldoutObservation{{ShopID: shop.ID, GroupID: doc.GroupID, PageCount: 1, Pages: doc.Label.Pages,
			State: doc.Label.State, Lines: doc.Label.Lines, VAT: noTax, WHT: noTax, GeminiUsage: usage}},
	}
	result, err := capture.score(approved, false)
	if err != nil || result.Metrics.VerifiedReadyDrafts != 1 || result.Metrics.GeminiUsage == nil || result.Metrics.GeminiUsage.OCR != usage.OCR {
		t.Fatalf("replay duplicated token totals or kept stale review counts: %+v, %v", result.Metrics, err)
	}
	capture.Outcomes[0].GeminiUsage = nil
	result, err = capture.score(approved, false)
	if err != nil || result.Metrics.VerifiedReadyDrafts != 1 || result.Metrics.GeminiUsage != nil || result.Coverage.UsageMissingDocuments != 1 {
		t.Fatalf("legacy capture should keep usage unknown: %+v, %v", result.Metrics, err)
	}
}
