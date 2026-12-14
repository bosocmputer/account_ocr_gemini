package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/configs"
	"github.com/bosocmputer/account_ocr_gemini/internal/booking"
	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/bosocmputer/account_ocr_gemini/internal/storage"
)

type holdoutPreparation struct {
	Shop            int            `json:"shop_number"`
	Candidates      int            `json:"candidate_groups"`
	Resolved        int            `json:"scoped_groups"`
	Checked         int            `json:"download_checks"`
	Selected        int            `json:"documents_for_review"`
	Pages           int            `json:"pages_for_review"`
	AdjustmentHints map[string]int `json:"adjustment_metadata_matches"`
	Adjustments     map[string]int `json:"eligible_adjustment_groups"`
	Coverage        map[string]int `json:"candidate_categories"`
	Skipped         map[string]int `json:"skipped_download_checks"`
}

type candidateForReview struct {
	journal shopbrain.Journal
	tags    []string
}

type privateSourceFile struct {
	info booking.HoldoutFileInfo
	data []byte
}

func holdoutCatalog() (*booking.Catalog, error) {
	host := strings.TrimSpace(os.Getenv("BOOKING_BLOB_HOST"))
	if host == "" {
		return nil, fmt.Errorf("set the canonical BOOKING_BLOB_HOST for holdout originals")
	}
	collection := configs.DOCUMENT_IMAGE_GROUP_COLLECTION
	if collection == "" {
		collection = "documentImageGroups"
	}
	return booking.NewCatalog(storage.GetMongoDB().Collection(collection), host), nil
}

func parseHoldoutGroups(value string) (map[string]struct{}, error) {
	groups := make(map[string]struct{})
	for _, raw := range strings.Split(value, ",") {
		id := strings.TrimSpace(raw)
		_, duplicate := groups[id]
		if duplicate || len(strings.Fields(id)) != 1 {
			return nil, errors.New("expected distinct, non-empty group IDs without spaces")
		}
		groups[id] = struct{}{}
	}
	return groups, nil
}

func holdoutReviewDocuments(journals []shopbrain.Journal, allowed map[string]struct{}) []shopbrain.Journal {
	if allowed == nil {
		return journals
	}
	selected := make([]shopbrain.Journal, 0, len(allowed))
	for _, journal := range journals {
		if _, ok := allowed[journal.DocumentRef]; ok {
			selected = append(selected, journal)
		}
	}
	return selected
}

func prepareBookingHoldout(out string, ids []string, cutoff time.Time, pages, perShop, checks int, kind string, allowedGroups map[string]struct{}) error {
	catalog, err := holdoutCatalog()
	if err != nil {
		return err
	}
	if err := os.Mkdir(out, 0700); err != nil {
		return fmt.Errorf("choose an unused path for the private review bundle")
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(out)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	var draft evaluationManifest
	var reports []holdoutPreparation
	fetcher := booking.NewBlobFetcher(catalog)
	known := make(map[string]bool)
	for index, shopID := range ids {
		shopID = strings.TrimSpace(shopID)
		if shopID == "" || known[shopID] {
			return fmt.Errorf("shop %d: expected a unique shop ID", index+1)
		}
		known[shopID] = true
		// Keep a share of the initial budget available for each later shop.
		remainingShops := len(ids) - index
		allocation := pages / remainingShops
		if pages%remainingShops != 0 {
			allocation++
		}
		shop, report, err := prepareReviewShop(ctx, out, catalog, fetcher, shopID, cutoff, index+1, allocation, perShop, checks, kind, allowedGroups)
		if err != nil {
			return err
		}
		pages -= report.Pages
		reports = append(reports, report)
		if len(shop.Documents) > 0 {
			draft.Shops = append(draft.Shops, shop)
		}
	}
	if len(draft.Shops) > 0 {
		if err := privateJSON(filepath.Join(out, "review-manifest.json"), draft); err != nil {
			return fmt.Errorf("could not write private review manifest")
		}
	}
	if err := json.NewEncoder(os.Stdout).Encode(struct {
		Cutoff time.Time            `json:"cutoff"`
		Shops  []holdoutPreparation `json:"shops"`
	}{cutoff, reports}); err != nil {
		return fmt.Errorf("could not report holdout preparation")
	}
	if len(draft.Shops) == 0 {
		return fmt.Errorf("no original groups were available within the requested scope")
	}
	complete = true
	return nil
}

func prepareReviewShop(ctx context.Context, out string, catalog *booking.Catalog, fetcher *booking.BlobFetcher, shopID string, cutoff time.Time, order, limit, perShop, checks int, kind string, allowedGroups map[string]struct{}) (evaluationShop, holdoutPreparation, error) {
	sample := evaluationShop{ID: shopID, Cutoff: cutoff.Format(time.DateOnly)}
	report := holdoutPreparation{Shop: order, AdjustmentHints: map[string]int{}, Adjustments: map[string]int{}, Coverage: map[string]int{}, Skipped: map[string]int{}}
	journals, groups, decodeErrors, err := shopbrain.LoadHoldoutJournals(ctx, shopID)
	if err != nil || decodeErrors != 0 {
		return sample, report, fmt.Errorf("shop %d: could not read complete journal and document metadata", order)
	}
	selection := shopbrain.SelectBookingHoldout(journals, groups, cutoff)
	documents := holdoutReviewDocuments(selection.Documents, allowedGroups)
	report.Candidates = len(documents)
	master, masterErrors, err := shopbrain.LoadMaster(ctx, shopID)
	if err != nil || masterErrors != 0 {
		return sample, report, fmt.Errorf("shop %d: could not read document formats", order)
	}
	formats := adjustmentHoldoutFormats(master.Templates)
	adjustments := make(map[string]string)
	ids := make([]string, 0, len(documents))
	for _, journal := range documents {
		metadata := []string{journal.AccountDescription}
		for _, ref := range groups[journal.DocumentRef].ImageReferences {
			metadata = append(metadata, ref.Name)
		}
		adjustment := adjustmentHoldoutKind(formats[journal.DocFormat], metadata...)
		if adjustment != "" {
			adjustments[journal.DocumentRef] = adjustment
			report.AdjustmentHints[adjustment]++
		}
		if kind != "" && adjustment == "" {
			continue
		}
		ids = append(ids, journal.DocumentRef)
	}
	resolved, err := catalog.Resolve(ctx, shopID, ids)
	if err != nil {
		return sample, report, fmt.Errorf("shop %d: source catalog unavailable", order)
	}
	report.Resolved = len(resolved)
	candidates := make([]candidateForReview, 0, len(resolved))
	for _, journal := range documents {
		if _, ok := resolved[journal.DocumentRef]; !ok {
			continue
		}
		adjustment := adjustments[journal.DocumentRef]
		if adjustment != "" {
			report.Adjustments[adjustment]++
		}
		if kind != "" && kind != adjustment {
			continue
		}
		traits := shopbrain.HoldoutTraits(journal, groups[journal.DocumentRef])
		tags := []string{traits.Direction, traits.FileType}
		if traits.HasVAT {
			tags = append(tags, "posted_vat")
		} else {
			tags = append(tags, "no_posted_vat")
		}
		if traits.HasWHT {
			tags = append(tags, "posted_withholding")
		}
		if adjustment != "" {
			tags = append(tags, "adjustment_format", adjustment)
		}
		candidates = append(candidates, candidateForReview{journal, tags})
	}
	used := make(map[string]bool)
	for len(candidates) > 0 && report.Checked < checks && report.Selected < perShop && report.Pages < limit {
		if err := ctx.Err(); err != nil {
			return sample, report, err
		}
		next := nextHoldoutCandidate(candidates, report.Coverage)
		candidate := candidates[next]
		candidates = append(candidates[:next], candidates[next+1:]...)
		report.Checked++
		source := resolved[candidate.journal.DocumentRef]
		files, count, skip := readHoldoutOriginals(ctx, catalog, fetcher, source, limit-report.Pages, used)
		if skip != "" {
			report.Skipped[skip]++
			continue
		}
		dir := filepath.Join(out, fmt.Sprintf("shop-%02d-doc-%02d", order, report.Selected+1))
		doc, err := writeReviewDocument(dir, candidate, files, count)
		if err != nil {
			return sample, report, fmt.Errorf("shop %d: could not write private reviewed source", order)
		}
		for _, file := range files {
			used[file.info.Digest] = true
		}
		sample.Documents = append(sample.Documents, doc)
		report.Selected++
		report.Pages += count
		for _, tag := range candidate.tags {
			report.Coverage[tag]++
		}
	}
	return sample, report, nil
}

const (
	holdoutCreditNote = "credit_note"
	holdoutDebitNote  = "debit_note"
)

func adjustmentHoldoutFormats(templates []shopbrain.Template) map[string]string {
	formats := make(map[string]string)
	for _, template := range templates {
		if template.DocCode == "" {
			continue
		}
		kind := adjustmentHoldoutKind("", template.Description)
		if previous, found := formats[template.DocCode]; found && previous != kind {
			kind = ""
		}
		formats[template.DocCode] = kind
	}
	return formats
}

var adjustmentNameSeparators = strings.NewReplacer("_", " ", "-", " ")

// Metadata only picks documents for review. It never establishes a label.
func adjustmentHoldoutKind(format string, metadata ...string) string {
	label := strings.ToLower(strings.Join(strings.Fields(adjustmentNameSeparators.Replace(strings.Join(metadata, " / "))), " "))
	credit := format == holdoutCreditNote || strings.Contains(label, "ใบลดหนี้") || strings.Contains(label, "credit note")
	debit := format == holdoutDebitNote || strings.Contains(label, "ใบเพิ่มหนี้") || strings.Contains(label, "debit note")
	switch {
	case credit && !debit:
		return holdoutCreditNote
	case debit && !credit:
		return holdoutDebitNote
	default:
		return ""
	}
}

func nextHoldoutCandidate(candidates []candidateForReview, covered map[string]int) int {
	priorities := map[string]int{holdoutCreditNote: 5, holdoutDebitNote: 5, "posted_withholding": 4, "pdf": 4, "mixed": 3, "sale": 2, "purchase": 2, "image": 2, "posted_vat": 1, "no_posted_vat": 1}
	best, bestScore := 0, -1
	for i, candidate := range candidates {
		score := 0
		for _, tag := range candidate.tags {
			if covered[tag] == 0 {
				score += priorities[tag]
			}
		}
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	return best
}

func readHoldoutOriginals(ctx context.Context, catalog *booking.Catalog, fetcher *booking.BlobFetcher, source booking.Source, remaining int, used map[string]bool) ([]privateSourceFile, int, string) {
	manifest, err := catalog.Get(ctx, source)
	if err != nil {
		return nil, 0, "source_changed"
	}
	if len(manifest.Pages) > remaining {
		return nil, 0, "page_budget"
	}
	count := 0
	seen := make(map[string]bool)
	files := make([]privateSourceFile, 0, len(manifest.Pages))
	for _, file := range manifest.Pages {
		media, err := fetcher.Fetch(ctx, source.ShopID, file)
		if err != nil {
			var failure *booking.ProcessingError
			if errors.As(err, &failure) {
				return nil, 0, failure.Code
			}
			return nil, 0, "source_download_failed"
		}
		info, err := booking.InspectHoldoutFile(ctx, media.Data)
		if err != nil {
			var failure *booking.ProcessingError
			if errors.As(err, &failure) {
				return nil, 0, failure.Code
			}
			return nil, 0, "source_unreadable"
		}
		if info.Pages > remaining-count {
			return nil, 0, "page_budget"
		}
		if used[info.Digest] || seen[info.Digest] {
			return nil, 0, "duplicate_file"
		}
		seen[info.Digest] = true
		count += info.Pages
		files = append(files, privateSourceFile{info, media.Data})
	}
	return files, count, ""
}

func writeReviewDocument(dir string, candidate candidateForReview, files []privateSourceFile, pages int) (evaluationDocument, error) {
	doc := evaluationDocument{GroupID: candidate.journal.DocumentRef, Label: booking.HoldoutLabel{Pages: make([]map[string]booking.Observed, pages)}}
	for i := range doc.Label.Pages {
		doc.Label.Pages[i] = map[string]booking.Observed{}
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return doc, err
	}
	extensions := map[string]string{"application/pdf": "pdf", "image/jpeg": "jpg", "image/png": "png", "image/webp": "webp"}
	for index, file := range files {
		filename := fmt.Sprintf("original-%02d.%s", index+1, extensions[file.info.Type])
		if err := os.WriteFile(filepath.Join(dir, filename), file.data, 0600); err != nil {
			return doc, err
		}
		doc.FileSHA256 = append(doc.FileSHA256, file.info.Digest)
	}
	return doc, writePostedReference(dir, candidate)
}

func writePostedReference(dir string, candidate candidateForReview) error {
	type line struct {
		Code   string  `json:"account_code"`
		Debit  float64 `json:"debit"`
		Credit float64 `json:"credit"`
	}
	type tax struct {
		Base   float64 `json:"base"`
		Amount float64 `json:"amount"`
		Rate   float64 `json:"rate"`
	}
	ref := struct {
		GroupID string   `json:"group_id"`
		DocNo   string   `json:"journal_number"`
		Tags    []string `json:"source_tags"`
		Lines   []line   `json:"posted_lines_baht"`
		VAT     []tax    `json:"posted_vat_baht"`
		WHT     []tax    `json:"posted_withholding_baht"`
	}{GroupID: candidate.journal.DocumentRef, DocNo: candidate.journal.DocNo, Tags: candidate.tags}
	for _, entry := range candidate.journal.Details {
		ref.Lines = append(ref.Lines, line{entry.AccountCode, entry.Debit, entry.Credit})
	}
	for _, taxRow := range candidate.journal.Vats {
		ref.VAT = append(ref.VAT, tax{taxRow.VatBase, taxRow.VatAmount, taxRow.VatRate})
	}
	for _, withholding := range candidate.journal.Taxes {
		if len(withholding.Details) == 0 {
			ref.WHT = append(ref.WHT, tax{Amount: withholding.TaxAmount})
		}
		for _, item := range withholding.Details {
			ref.WHT = append(ref.WHT, tax{item.TaxBase, item.TaxAmount, item.TaxRate})
		}
	}
	return privateJSON(filepath.Join(dir, "posted-reference.json"), ref)
}

func privateJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}
