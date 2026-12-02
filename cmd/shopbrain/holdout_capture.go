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

func (capture holdoutCapture) score(reviewed evaluationManifest) (holdoutResult, error) {
	result := capture.Result
	result.Metrics.Shops = nil
	result.Metrics.GeminiUsage = nil
	result.Metrics.VerifiedReadyDrafts = 0
	if capture.Version != holdoutCaptureVersion || (result.Basis != holdoutBasis && result.Basis != legacyHoldoutBasis) || result.Model == "" ||
		len(reviewed.Shops) == 0 || len(capture.Scope.Shops) != len(reviewed.Shops) {
		return holdoutResult{}, fmt.Errorf("capture and reviewed manifest use different scopes or formats")
	}
	index := 0
	for n, shop := range reviewed.Shops {
		frozen := capture.Scope.Shops[n]
		if shop.ID != frozen.ID || shop.Cutoff != frozen.Cutoff || len(shop.Documents) != len(frozen.Documents) {
			return holdoutResult{}, fmt.Errorf("shop %d differs from the capture scope", n+1)
		}
		for d, doc := range shop.Documents {
			original := frozen.Documents[d]
			if doc.GroupID != original.GroupID || !slices.EqualFunc(doc.FileSHA256, original.FileSHA256, strings.EqualFold) || index >= len(capture.Outcomes) {
				return holdoutResult{}, fmt.Errorf("shop %d document %d differs from the capture scope", n+1, d+1)
			}
			outcome := capture.Outcomes[index]
			if shop.ID != outcome.ShopID || doc.GroupID != outcome.GroupID || result.Metrics.Score(outcome, doc.Label) != nil {
				return holdoutResult{}, fmt.Errorf("shop %d document %d has invalid captured results or review labels", n+1, d+1)
			}
			index++
		}
	}
	if index != len(capture.Outcomes) {
		return holdoutResult{}, fmt.Errorf("capture contains additional document results")
	}
	return result, nil
}

func replayHoldout(reviewedPath, capturePath string) error {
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
	result, err := capture.score(reviewed)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
