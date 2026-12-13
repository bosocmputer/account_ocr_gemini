package booking

import (
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

type HoldoutCase struct {
	ShopID, GroupID string
	Files           [][]byte
	LoadFiles       func(context.Context) ([][]byte, error)
	Label           HoldoutLabel
}

// HoldoutLabel contains independently reviewed facts. Empty fields are omitted
// from the denominator. An explicit amount of zero still counts as a label.
type HoldoutLabel struct {
	Pages              []map[string]Observed   `json:"pages,omitempty"`
	Lines              []shopbrain.BookingLine `json:"lines,omitempty"`
	VAT                *HoldoutTaxLabel        `json:"vat,omitempty"`
	WHT                *HoldoutTaxLabel        `json:"withholding,omitempty"`
	State              string                  `json:"state,omitempty"`
	ReviewMilliseconds *int64                  `json:"review_milliseconds,omitempty"`
}

type HoldoutTaxLabel struct {
	Base   *int64 `json:"base_satang,omitempty"`
	Amount *int64 `json:"amount_satang"`
}

type HoldoutScore struct {
	Matches int `json:"matches"`
	Labels  int `json:"labels"`
}

func (s *HoldoutScore) add(match bool) {
	s.Labels++
	if match {
		s.Matches++
	}
}

type HoldoutReviewTimes struct {
	Count             int   `json:"count"`
	TotalMilliseconds int64 `json:"total_milliseconds"`
}

// Calls counts dispatched GenerateContent calls, including responses that omit
// usage. Token totals describe only the calls with provider-reported metadata.
type HoldoutGeminiOperation struct {
	Calls             int   `json:"calls"`
	CallsWithUsage    int   `json:"calls_with_usage"`
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
}

func (t *HoldoutGeminiOperation) add(call HoldoutGeminiOperation) {
	t.Calls += call.Calls
	t.CallsWithUsage += call.CallsWithUsage
	t.InputTokens += call.InputTokens
	t.CachedInputTokens += call.CachedInputTokens
	t.OutputTokens += call.OutputTokens
	t.TotalTokens += call.TotalTokens
}

type HoldoutGeminiUsage struct {
	OCR      HoldoutGeminiOperation `json:"ocr"`
	Proposal HoldoutGeminiOperation `json:"proposal"`
}

func (t *HoldoutGeminiUsage) add(usage *HoldoutGeminiUsage) *HoldoutGeminiUsage {
	if usage == nil {
		return t
	}
	if t == nil {
		t = &HoldoutGeminiUsage{}
	}
	t.OCR.add(usage.OCR)
	t.Proposal.add(usage.Proposal)
	return t
}

type HoldoutShopReport struct {
	Cases               int                     `json:"cases"`
	OCR                 map[string]HoldoutScore `json:"ocr_by_field"`
	Accounts            HoldoutScore            `json:"account_and_side"`
	LineAmounts         HoldoutScore            `json:"line_amounts"`
	VAT                 HoldoutScore            `json:"vat"`
	WHT                 HoldoutScore            `json:"withholding"`
	Expected            HoldoutScore            `json:"expected_draft_state"`
	States              map[string]int          `json:"draft_states"`
	Sources             map[string]int          `json:"advice_sources"`
	Failures            map[string]int          `json:"failures"`
	ReviewTimes         HoldoutReviewTimes      `json:"review_times"`
	VerifiedReadyDrafts int                     `json:"verified_ready_drafts"`
	GeminiUsage         *HoldoutGeminiUsage     `json:"gemini_usage,omitempty"`
}

type HoldoutReport struct {
	Shops               map[string]*HoldoutShopReport `json:"shops"`
	OCRRequests         int                           `json:"ocr_requests"`
	OCRInputTokens      int64                         `json:"ocr_input_tokens"`
	OCROutputTokens     int64                         `json:"ocr_output_tokens"`
	OCRTotalTokens      int64                         `json:"ocr_total_tokens"`
	ProposalRequests    int                           `json:"proposal_requests"`
	VerifiedReadyDrafts int                           `json:"verified_ready_drafts"`
	GeminiUsage         *HoldoutGeminiUsage           `json:"gemini_usage,omitempty"`
}

type HoldoutLimits struct {
	Pages, Proposals int
}

type HoldoutFileInfo struct {
	Digest string
	Type   string
	Pages  int
}

// InspectHoldoutFile identifies the exact bytes and page count before review.
func InspectHoldoutFile(ctx context.Context, data []byte) (HoldoutFileInfo, error) {
	media, err := supportedMedia(data)
	if err != nil {
		return HoldoutFileInfo{}, err
	}
	pages, err := openMediaPages(ctx, media)
	if err != nil {
		return HoldoutFileInfo{}, err
	}
	defer pages.close()
	return HoldoutFileInfo{Digest: fileDigest(data), Type: media.Type, Pages: pages.count}, nil
}

type HoldoutEvaluator struct {
	Extract func(context.Context, Media) (ExtractedPage, error)
	Drafts  DraftService
	Observe func(HoldoutObservation)
}

// HoldoutObservation contains the generated facts needed to score a single
// case later. It omits original files, storage links and draft references.
type HoldoutObservation struct {
	ShopID      string                  `json:"shop_id"`
	GroupID     string                  `json:"group_id"`
	PageCount   int                     `json:"page_count"`
	Pages       []map[string]Observed   `json:"pages,omitempty"`
	State       string                  `json:"state,omitempty"`
	Source      string                  `json:"advice_source,omitempty"`
	Lines       []shopbrain.BookingLine `json:"lines,omitempty"`
	VAT         TaxReview               `json:"vat"`
	WHT         TaxReview               `json:"withholding"`
	Failure     string                  `json:"failure,omitempty"`
	GeminiUsage *HoldoutGeminiUsage     `json:"gemini_usage,omitempty"`
}

var errHoldoutProposalLimit = errors.New("holdout proposal budget exhausted")

// Run uses the production media parser and draft decision without a workflow
// store. Only inputs from Extract enter the draft; labels are used for scoring.
func (e HoldoutEvaluator) Run(ctx context.Context, cases []HoldoutCase, limits HoldoutLimits) (HoldoutReport, error) {
	report := HoldoutReport{Shops: map[string]*HoldoutShopReport{}}
	if e.Extract == nil || e.Drafts.Advise == nil || limits.Pages <= 0 || limits.Proposals < 0 {
		return report, ErrInput
	}
	fallback := e.Drafts.Fallback
	if fallback != nil {
		e.Drafts.Fallback = func(ctx context.Context, bill shopbrain.BookingBill, advice shopbrain.BookingAdvice) ([]shopbrain.BookingLine, error) {
			if report.ProposalRequests >= limits.Proposals {
				return nil, errHoldoutProposalLimit
			}
			report.ProposalRequests++
			return fallback(ctx, bill, advice)
		}
	}
	usedFiles := make(map[string]map[string]bool)
	usedGroups := make(map[[2]string]bool)
	for _, item := range cases {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		group := [2]string{item.ShopID, item.GroupID}
		outcome := HoldoutObservation{ShopID: item.ShopID, GroupID: item.GroupID}
		if usedGroups[group] {
			outcome.Failure = "duplicate_source"
		} else {
			usedGroups[group] = true
			if usedFiles[item.ShopID] == nil {
				usedFiles[item.ShopID] = make(map[string]bool)
			}
			outcome.Failure = e.evaluate(ctx, item, &report, &outcome, usedFiles[item.ShopID], limits.Pages-report.OCRRequests)
		}
		if err := report.Score(outcome, item.Label); err != nil {
			return report, err
		}
		if e.Observe != nil {
			e.Observe(outcome)
		}
	}
	return report, ctx.Err()
}

func (e HoldoutEvaluator) evaluate(ctx context.Context, item HoldoutCase, report *HoldoutReport, outcome *HoldoutObservation, usedFiles map[string]bool, remaining int) string {
	if item.ShopID == "" || item.GroupID == "" || (len(item.Files) == 0 && item.LoadFiles == nil) {
		return "invalid_case"
	}
	if remaining == 0 {
		return "page_budget"
	}
	if item.LoadFiles != nil {
		files, err := item.LoadFiles(ctx)
		if err != nil || len(files) == 0 {
			return "source_unavailable"
		}
		item.Files = files
	}
	if len(item.Files) > remaining {
		return "page_budget"
	}
	files := make([]mediaPages, 0, len(item.Files))
	defer func() {
		for _, file := range files {
			file.close()
		}
	}()
	digests := make(map[string]bool, len(item.Files))
	count := 0
	for _, data := range item.Files {
		media, err := supportedMedia(data)
		if err != nil {
			return "media_failed"
		}
		key := fileDigest(media.Data)
		if usedFiles[key] || digests[key] {
			return "duplicate_source"
		}
		digests[key] = true
		file, err := openMediaPages(ctx, media)
		if err != nil {
			return "media_failed"
		}
		files = append(files, file)
		if file.count > remaining-count {
			return "page_budget"
		}
		count += file.count
	}
	if !validHoldoutLabel(item.Label, count) {
		return "review_labels"
	}
	outcome.PageCount = count
	maps.Copy(usedFiles, digests)
	usage := &HoldoutGeminiUsage{}
	ctx = context.WithValue(ctx, geminiUsageObserverKey{}, usage.record)
	pages := make([]ExtractedPage, 0, count)
	draft := Draft{Source: Source{ShopID: item.ShopID, GroupID: item.GroupID}}
	defer func() {
		outcome.State, outcome.Source = draft.State, draft.Advice.Source
		outcome.Lines = draft.Advice.Lines
		outcome.VAT, outcome.WHT = draft.VAT, draft.WHT
		if usage.OCR.Calls > 0 || usage.Proposal.Calls > 0 {
			outcome.GeminiUsage = usage
		}
	}()
	for _, file := range files {
		for n := 1; n <= file.count; n++ {
			input, err := file.read(ctx, n)
			if err != nil {
				return "media_failed"
			}
			report.OCRRequests++
			read, err := e.Extract(ctx, input)
			if err != nil || !read.valid() {
				return "ocr_failed"
			}
			report.OCRInputTokens += int64(read.InputTokens)
			report.OCROutputTokens += int64(read.OutputTokens)
			report.OCRTotalTokens += int64(read.TotalTokens)
			pages = append(pages, read)
			outcome.Pages = append(outcome.Pages, read.Fields)
		}
	}
	bill, facts, err := readBillFromEvidencePages(item.GroupID, evidenceSchemaVersion, len(pages), func(index int) (ExtractedPage, error) {
		return pages[index], nil
	})
	if err != nil {
		return "aggregation_failed"
	}
	if err := e.Drafts.draftFromBill(ctx, &draft, bill, facts); err != nil {
		if errors.Is(err, errHoldoutProposalLimit) {
			return "proposal_budget"
		}
		return "draft_failed"
	}
	return ""
}

// Score uses the same denominators for fresh and previously captured results.
// Failures after source preflight still count against the reviewed labels.
func (r *HoldoutReport) Score(outcome HoldoutObservation, label HoldoutLabel) error {
	if outcome.PageCount < len(outcome.Pages) || (outcome.Failure == "" && (outcome.PageCount == 0 || outcome.PageCount != len(outcome.Pages))) ||
		(outcome.PageCount > 0 && !validHoldoutLabel(label, outcome.PageCount)) {
		return ErrInput
	}
	if r.Shops == nil {
		r.Shops = make(map[string]*HoldoutShopReport)
	}
	shop := r.Shops[outcome.ShopID]
	if shop == nil {
		shop = &HoldoutShopReport{OCR: map[string]HoldoutScore{}, States: map[string]int{}, Sources: map[string]int{}, Failures: map[string]int{}}
		r.Shops[outcome.ShopID] = shop
	}
	shop.Cases++
	shop.GeminiUsage = shop.GeminiUsage.add(outcome.GeminiUsage)
	r.GeminiUsage = r.GeminiUsage.add(outcome.GeminiUsage)
	if outcome.Failure != "" {
		shop.Failures[outcome.Failure]++
	}
	if outcome.PageCount > 0 {
		matchedOCR := shop.scoreOCR(label.Pages, outcome.Pages)
		matchedBooking := shop.scoreDraft(label, outcome)
		if matchedOCR && matchedBooking && holdoutCoversBookingOCR(label.Pages) {
			shop.VerifiedReadyDrafts++
			r.VerifiedReadyDrafts++
		}
	}
	return nil
}

func holdoutCoversBookingOCR(pages []map[string]Observed) bool {
	for _, field := range []string{"document_type", "document_date", "total", "document_number", "seller_tax_id", "buyer_tax_id"} {
		found, absent := false, len(pages) > 0
		for _, page := range pages {
			fact := page[field]
			found = found || fact.State == ObservationFound
			absent = absent && fact.State == ObservationMissing
		}
		// Identifiers can be absent on legitimate receipts. Confirm absence
		// across the document instead of inferring it from an unchecked page.
		mayBeAbsent := field == "document_number" || field == "seller_tax_id" || field == "buyer_tax_id"
		if !found && !(mayBeAbsent && absent) {
			return false
		}
	}
	return true
}

func validHoldoutLabel(label HoldoutLabel, pageCount int) bool {
	if len(label.Pages) > 0 && len(label.Pages) != pageCount {
		return false
	}
	switch label.State {
	case "", DraftReady, DraftInformation, DraftManual, DraftGrouping:
	default:
		return false
	}
	if (label.VAT != nil && label.VAT.Amount == nil) || (label.WHT != nil && label.WHT.Amount == nil) {
		return false
	}
	for _, fields := range label.Pages {
		for name, fact := range fields {
			if !validEvidenceField(name, fact) {
				return false
			}
		}
	}
	_, linesOK := holdoutLineTotals(label.Lines)
	return linesOK && (label.ReviewMilliseconds == nil || *label.ReviewMilliseconds >= 0)
}

func (s *HoldoutShopReport) scoreOCR(labels, pages []map[string]Observed) bool {
	var checked HoldoutScore
	for n, fields := range labels {
		for name, want := range fields {
			var got Observed
			if n < len(pages) {
				got = pages[n][name]
			}
			score := s.OCR[name]
			matched := holdoutOCRMatch(name, want, got)
			checked.add(matched)
			score.add(matched)
			s.OCR[name] = score
		}
	}
	return checked.Labels > 0 && checked.Matches == checked.Labels
}

func holdoutOCRMatch(name string, want, got Observed) bool {
	if got.State != want.State {
		return false
	}
	if want.State != ObservationFound {
		return true
	}
	switch name {
	case "document_date":
		return billDate(want.Text) != "" && billDate(want.Text) == billDate(got.Text)
	case "subtotal", "vat", "withholding", "withholding_base", "total", "original_taxable_base", "corrected_taxable_base", "adjustment_base", "adjustment_vat", "adjustment_total", "paid_amount",
		"vat_taxable_base", "vat_exempt_base", "net_payable", "retention":
		a, aOK := parseObservedAmount(name, want.Text)
		b, bOK := parseObservedAmount(name, got.Text)
		return aOK && bOK && a == b
	case "seller_tax_id", "buyer_tax_id":
		return samePrintedTaxID(want.Text, got.Text)
	case "document_number", "original_invoice_number", "payment_reference", "payment_invoice_number":
		return documentNumberKey(want.Text) == documentNumberKey(got.Text)
	default:
		return strings.Join(strings.Fields(want.Text), " ") == strings.Join(strings.Fields(got.Text), " ")
	}
}

func (s *HoldoutShopReport) scoreDraft(label HoldoutLabel, draft HoldoutObservation) bool {
	if draft.State != "" {
		s.States[draft.State]++
	}
	if draft.Source != "" {
		s.Sources[draft.Source]++
	}
	var matchedLines, matchedVAT, matchedWHT bool
	if len(label.Lines) > 0 {
		want, _ := holdoutLineTotals(label.Lines)
		got, valid := holdoutLineTotals(draft.Lines)
		accounts := valid && len(want) == len(got)
		for key := range want {
			if _, ok := got[key]; !ok {
				accounts = false
			}
		}
		s.Accounts.add(accounts)
		matchedLines = valid && maps.Equal(want, got)
		s.LineAmounts.add(matchedLines)
	}
	if label.VAT != nil {
		matchedVAT = holdoutTaxMatch(*label.VAT, draft.VAT)
		s.VAT.add(matchedVAT)
	}
	if label.WHT != nil {
		matchedWHT = holdoutTaxMatch(*label.WHT, draft.WHT)
		s.WHT.add(matchedWHT)
	}
	if label.State != "" {
		s.Expected.add(label.State == draft.State)
	}
	if label.ReviewMilliseconds != nil && draft.State != "" {
		s.ReviewTimes.Count++
		s.ReviewTimes.TotalMilliseconds += *label.ReviewMilliseconds
	}
	return draft.Failure == "" && draft.State == DraftReady && label.State == DraftReady && matchedLines && holdoutBalanced(draft.Lines) &&
		matchedVAT && completeHoldoutTax(label.VAT) && matchedWHT && completeHoldoutTax(label.WHT)
}

// A captured draft and a reviewer can agree on an incomplete journal.
// Keep per-field matches, but require the same balance checks as live drafts.
func holdoutBalanced(lines []shopbrain.BookingLine) bool {
	var debit int64
	for _, line := range lines {
		if line.Side == "D" {
			if line.AmountSatang <= 0 || line.AmountSatang > maxExactSatang-debit {
				return false
			}
			debit += line.AmountSatang
		}
	}
	return balancedLines(lines, debit)
}

func completeHoldoutTax(label *HoldoutTaxLabel) bool {
	return label != nil && label.Amount != nil && (*label.Amount == 0 || (*label.Amount > 0 && label.Base != nil && *label.Base > 0))
}

func holdoutLineTotals(lines []shopbrain.BookingLine) (map[[2]string]int64, bool) {
	totals := make(map[[2]string]int64, len(lines))
	for _, line := range lines {
		key := [2]string{line.Code, line.Side}
		if line.Code == "" || (line.Side != "D" && line.Side != "C") || line.AmountSatang <= 0 || line.AmountSatang > maxExactSatang-totals[key] {
			return nil, false
		}
		totals[key] += line.AmountSatang
	}
	return totals, true
}

func holdoutTaxMatch(label HoldoutTaxLabel, tax TaxReview) bool {
	return (tax.State == DraftReady || (tax.State == TaxNotApplicable && *label.Amount == 0)) &&
		tax.AmountSatang != nil && *tax.AmountSatang == *label.Amount &&
		(label.Base == nil || (tax.BaseSatang != nil && *tax.BaseSatang == *label.Base))
}
