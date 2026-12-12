package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bosocmputer/account_ocr_gemini/internal/booking"
)

const holdoutCaptureVersion = 1

type holdoutCapture struct {
	Version  int                          `json:"version"`
	Scope    evaluationManifest           `json:"scope"`
	Outcomes []booking.HoldoutObservation `json:"outcomes"`
	Result   holdoutResult                `json:"result"`
}

func openNewHoldoutCapture(path string) (*os.File, error) {
	parent, err := os.Stat(filepath.Dir(path))
	if filepath.Ext(path) != ".json" || err != nil || !parent.IsDir() || parent.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("use a new capture JSON file in a private directory")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot create a new private capture file")
	}
	return file, nil
}

type holdoutReviewCoverage struct {
	Captured                    int  `json:"captured_documents"`
	Reviewed                    int  `json:"reviewed_documents"`
	Scored                      int  `json:"scored_documents"`
	Partial                     bool `json:"partial"`
	UsageMissingDocuments       int  `json:"gemini_usage_missing_documents,omitempty"`
	RunUsageCoversEntireCapture bool `json:"legacy_run_usage_covers_entire_capture"`
}

func (capture holdoutCapture) score(reviewed evaluationManifest, allowPartial bool) (holdoutResult, error) {
	result := capture.Result
	result.Metrics.Shops = nil
	result.Metrics.GeminiUsage = nil
	result.Metrics.VerifiedReadyDrafts = 0
	if capture.Version != holdoutCaptureVersion || result.Model == "" || len(reviewed.Shops) == 0 {
		return holdoutResult{}, fmt.Errorf("capture and reviewed manifest use different scopes or formats")
	}
	switch result.Basis {
	case holdoutBasis, invoiceDedupHoldoutBasis, legacyHoldoutBasis:
	default:
		return holdoutResult{}, fmt.Errorf("capture and reviewed manifest use different scopes or formats")
	}
	type capturedDocument struct {
		cutoff  string
		hashes  []string
		outcome booking.HoldoutObservation
	}
	originals := make(map[[2]string]capturedDocument)
	index := 0
	for _, shop := range capture.Scope.Shops {
		for _, doc := range shop.Documents {
			key := [2]string{shop.ID, doc.GroupID}
			if _, exists := originals[key]; exists || index >= len(capture.Outcomes) {
				return holdoutResult{}, fmt.Errorf("capture has a duplicate document or a missing result")
			}
			outcome := capture.Outcomes[index]
			if outcome.ShopID != shop.ID || outcome.GroupID != doc.GroupID {
				return holdoutResult{}, fmt.Errorf("capture scope and document results disagree")
			}
			originals[key] = capturedDocument{shop.Cutoff, doc.FileSHA256, outcome}
			index++
		}
	}
	if index != len(capture.Outcomes) {
		return holdoutResult{}, fmt.Errorf("capture contains additional document results")
	}
	coverage := holdoutReviewCoverage{Captured: len(originals), RunUsageCoversEntireCapture: true}
	for n, shop := range reviewed.Shops {
		for d, doc := range shop.Documents {
			key := [2]string{shop.ID, doc.GroupID}
			original, found := originals[key]
			if !found || shop.Cutoff != original.cutoff || !slices.EqualFunc(doc.FileSHA256, original.hashes, strings.EqualFold) {
				return holdoutResult{}, fmt.Errorf("shop %d document %d differs from the capture scope", n+1, d+1)
			}
			if result.Metrics.Score(original.outcome, doc.Label) != nil {
				return holdoutResult{}, fmt.Errorf("shop %d document %d has invalid captured results or review labels", n+1, d+1)
			}
			delete(originals, key)
			coverage.Reviewed++
			if original.outcome.PageCount > 0 {
				coverage.Scored++
				if original.outcome.GeminiUsage == nil {
					coverage.UsageMissingDocuments++
				}
			}
		}
	}
	coverage.Partial = len(originals) > 0
	if coverage.Reviewed == 0 || (coverage.Partial && !allowPartial) {
		return holdoutResult{}, fmt.Errorf("replay requires a complete review or -holdout-partial-review with reviewed documents")
	}
	result.Coverage = &coverage
	return result, nil
}

func replayHoldout(reviewedPath, capturePath string, allowPartial bool, rates *holdoutGeminiRates) error {
	reviewed, err := openEvaluationScope(reviewedPath, true)
	if err != nil {
		return err
	}
	input, err := os.Open(capturePath)
	if err != nil {
		return fmt.Errorf("capture unavailable")
	}
	defer input.Close()
	var capture holdoutCapture
	const maxCaptureBytes = 64 << 20
	limited := &io.LimitedReader{R: input, N: maxCaptureBytes + 1}
	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&capture) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || limited.N == 0 {
		return fmt.Errorf("invalid capture JSON")
	}
	result, err := capture.score(reviewed, allowPartial)
	if err != nil {
		return err
	}
	if rates != nil {
		cost := result.estimateGeminiCost(*rates)
		result.GeminiCostEstimate = &cost
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
