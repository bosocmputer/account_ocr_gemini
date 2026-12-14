package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/booking"
	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

type evaluationDocument struct {
	GroupID    string               `json:"group_id"`
	FileSHA256 []string             `json:"file_sha256"`
	Label      booking.HoldoutLabel `json:"label"`
}

type evaluationShop struct {
	ID        string               `json:"shop_id"`
	Cutoff    string               `json:"cutoff"`
	Documents []evaluationDocument `json:"documents"`
}

type evaluationManifest struct {
	Shops []evaluationShop `json:"shops"`
}

const maxEvaluationManifestBytes = 4 << 20

func readEvaluationManifest(input io.Reader) (evaluationManifest, error) {
	return readEvaluationScope(input, true)
}

func readEvaluationScope(input io.Reader, reviewed bool) (evaluationManifest, error) {
	var manifest evaluationManifest
	limited := &io.LimitedReader{R: input, N: maxEvaluationManifestBytes + 1}
	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&manifest) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || limited.N == 0 || len(manifest.Shops) == 0 {
		return manifest, fmt.Errorf("invalid evaluation manifest")
	}
	shops := make(map[string]bool)
	for shopIndex, shop := range manifest.Shops {
		_, dateErr := time.Parse(time.DateOnly, shop.Cutoff)
		if shop.ID == "" || shops[shop.ID] || len(shop.Documents) == 0 || dateErr != nil {
			return manifest, fmt.Errorf("invalid scope for shop %d", shopIndex+1)
		}
		shops[shop.ID] = true
		seen := make(map[string]bool)
		for n := range shop.Documents {
			doc := &shop.Documents[n]
			if doc.GroupID == "" || seen[doc.GroupID] || len(doc.FileSHA256) == 0 {
				return manifest, fmt.Errorf("shop %d document %d requires a unique group and original file hashes", shopIndex+1, n+1)
			}
			if reviewed {
				hasOCRLabel := slices.ContainsFunc(doc.Label.Pages, func(page map[string]booking.Observed) bool { return len(page) > 0 })
				if !hasOCRLabel || doc.Label.State == "" {
					return manifest, fmt.Errorf("shop %d document %d requires reviewed OCR labels and an expected draft state", shopIndex+1, n+1)
				}
			} else {
				doc.Label = booking.HoldoutLabel{}
			}
			seen[doc.GroupID] = true
			for _, hash := range doc.FileSHA256 {
				if b, err := hex.DecodeString(hash); err != nil || len(b) != sha256.Size {
					return manifest, fmt.Errorf("shop %d document %d has an invalid file hash", shopIndex+1, n+1)
				}
			}
		}
	}
	return manifest, nil
}

func openEvaluationScope(path string, reviewed bool) (evaluationManifest, error) {
	if filepath.Ext(path) != ".json" {
		return evaluationManifest{}, fmt.Errorf("use a JSON evaluation manifest")
	}
	input, err := os.Open(path)
	if err != nil {
		return evaluationManifest{}, fmt.Errorf("evaluation manifest unavailable")
	}
	defer input.Close()
	return readEvaluationScope(input, reviewed)
}

const (
	legacyHoldoutBasis       = "frozen_journal_history_current_chart_no_custom_rules"
	invoiceDedupHoldoutBasis = "frozen_journal_history_invoice_dedup_current_chart_no_custom_rules"
	holdoutBasis             = "frozen_journal_history_invoice_dedup_current_chart_no_custom_rules_canonical_voucher_roles"
)

type holdoutResult struct {
	Model              string                 `json:"model"`
	Basis              string                 `json:"basis"`
	PageCap            int                    `json:"page_cap"`
	DraftCap           int                    `json:"fallback_cap"`
	Metrics            booking.HoldoutReport  `json:"metrics"`
	Coverage           *holdoutReviewCoverage `json:"review_coverage,omitempty"`
	GeminiCostEstimate *holdoutGeminiCost     `json:"gemini_cost_estimate,omitempty"`
}

func runBookingEvaluation(path, capturePath string, pageLimit, proposalLimit int) error {
	manifest, err := openEvaluationScope(path, capturePath == "")
	if err != nil {
		return err
	}
	host, model := os.Getenv("BOOKING_BLOB_HOST"), os.Getenv("OCR_MODEL_NAME")
	key := os.Getenv("HOLDOUT_GEMINI_API_KEY")
	if host == "" || model == "" || key == "" {
		return fmt.Errorf("set BOOKING_BLOB_HOST, OCR_MODEL_NAME and HOLDOUT_GEMINI_API_KEY explicitly for this evaluation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	catalog, err := holdoutCatalog()
	if err != nil {
		return err
	}
	fetcher := booking.NewBlobFetcher(catalog)
	brains, cases := make(map[string]*shopbrain.Brain), []booking.HoldoutCase{}
	bangkok := time.FixedZone("ICT", 7*60*60)
	for shopIndex, shop := range manifest.Shops {
		cutoff, _ := time.ParseInLocation(time.DateOnly, shop.Cutoff, bangkok)
		master, masterErrors, err := shopbrain.LoadMaster(ctx, shop.ID)
		if err != nil || masterErrors != 0 || master.Shop.ShopID != shop.ID {
			return fmt.Errorf("shop %d: master data unavailable or incomplete", shopIndex+1)
		}
		journals, groups, journalErrors, err := shopbrain.LoadHoldoutJournals(ctx, shop.ID)
		if err != nil || journalErrors != 0 {
			return fmt.Errorf("shop %d: journal snapshot unavailable or incomplete", shopIndex+1)
		}
		selection := shopbrain.SelectBookingHoldout(journals, groups, cutoff)
		eligible := make(map[string]bool, len(selection.Documents))
		for _, entry := range selection.Documents {
			eligible[entry.DocumentRef] = true
		}
		brains[shop.ID] = shopbrain.Build(master, selection.History, groups, 0, shopbrain.DefaultOptions(cutoff))
		for n, doc := range shop.Documents {
			if !eligible[doc.GroupID] || len(doc.FileSHA256) > pageLimit {
				return fmt.Errorf("shop %d document %d is ineligible or exceeds the page limit", shopIndex+1, n+1)
			}
			cases = append(cases, booking.HoldoutCase{
				ShopID: shop.ID, GroupID: doc.GroupID, Label: doc.Label,
				LoadFiles: loadReviewedFiles(catalog, fetcher, shop.ID, doc),
			})
		}
	}
	var captureFile *os.File
	captureSaved := false
	if capturePath != "" {
		captureFile, err = openNewHoldoutCapture(capturePath)
		if err != nil {
			return err
		}
		defer func() {
			captureFile.Close()
			if !captureSaved {
				os.Remove(capturePath)
			}
		}()
	}
	gemini, err := booking.NewGeminiOCR(ctx, key, model)
	if err != nil {
		return fmt.Errorf("evaluation Gemini client unavailable")
	}
	defer gemini.Close()
	evaluator := booking.HoldoutEvaluator{
		Extract: gemini.Extract,
		Drafts: booking.DraftService{
			Fallback: gemini.ProposeBooking,
			LoadSelectedAccounts: func(_ context.Context, shopID string, _ []string) ([]shopbrain.Account, error) {
				return brains[shopID].Master.Accounts, nil
			},
			Advise: func(_ context.Context, shopID string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
				return brains[shopID].AdviseBooking(bill, nil), nil
			},
		},
	}
	capture := holdoutCapture{Version: holdoutCaptureVersion, Scope: manifest}
	if captureFile != nil {
		evaluator.Observe = func(outcome booking.HoldoutObservation) { capture.Outcomes = append(capture.Outcomes, outcome) }
	}
	report, err := evaluator.Run(ctx, cases, booking.HoldoutLimits{Pages: pageLimit, Proposals: proposalLimit})
	result := holdoutResult{Model: model, Basis: holdoutBasis, PageCap: pageLimit, DraftCap: proposalLimit, Metrics: report}
	if err == nil && captureFile != nil {
		capture.Result = result
		capture.Result.Metrics.Shops = nil
		if json.NewEncoder(captureFile).Encode(capture) != nil || captureFile.Sync() != nil {
			return fmt.Errorf("writing private evaluation capture failed")
		}
		captureSaved = true
	}
	if writeErr := json.NewEncoder(os.Stdout).Encode(result); writeErr != nil {
		return fmt.Errorf("writing evaluation metrics failed")
	}
	return err
}

func loadReviewedFiles(catalog *booking.Catalog, fetcher *booking.BlobFetcher, shopID string, doc evaluationDocument) func(context.Context) ([][]byte, error) {
	return func(ctx context.Context) ([][]byte, error) {
		sources, err := catalog.Resolve(ctx, shopID, []string{doc.GroupID})
		source, found := sources[doc.GroupID]
		if err != nil || !found {
			return nil, booking.ErrSourceChanged
		}
		manifest, err := catalog.Get(ctx, source)
		if err != nil || len(manifest.Pages) != len(doc.FileSHA256) {
			return nil, booking.ErrSourceChanged
		}
		files := make([][]byte, 0, len(manifest.Pages))
		for n, file := range manifest.Pages {
			media, err := fetcher.Fetch(ctx, shopID, file)
			if err != nil {
				return nil, err
			}
			digest := sha256.Sum256(media.Data)
			if !strings.EqualFold(hex.EncodeToString(digest[:]), doc.FileSHA256[n]) {
				return nil, booking.ErrSourceChanged
			}
			files = append(files, media.Data)
		}
		return files, nil
	}
}
