package booking

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	DraftReady       = "ready_for_review"
	DraftInformation = "needs_information"
	DraftManual      = "manual_review"
	DraftGrouping    = "needs_grouping"
	TaxNotApplicable = "not_applicable"
	DraftAI          = "ai_fallback"
	draftSchema      = "1"
)

var ErrMoreDrafts = errors.New("booking has more grouped drafts to generate")

type TaxReview struct {
	State             string   `bson:"state" json:"state"`
	AmountObservation string   `bson:"amount_observation,omitempty" json:"amount_observation,omitempty"`
	AmountSatang      *int64   `bson:"amount_satang,omitempty" json:"amount_satang,omitempty"`
	BaseSatang        *int64   `bson:"base_satang,omitempty" json:"base_satang,omitempty"`
	ExemptSatang      *int64   `bson:"exempt_satang,omitempty" json:"exempt_satang,omitempty"`
	MultipleRates     bool     `bson:"multiple_rates,omitempty" json:"multiple_rates,omitempty"`
	Rate              *float64 `bson:"rate,omitempty" json:"rate,omitempty"`
	Note              string   `bson:"note,omitempty" json:"note,omitempty"`
}

type SettlementReview struct {
	NetPayable      *int64 `bson:"net_payable_satang,omitempty" json:"net_payable_satang,omitempty"`
	Retention       *int64 `bson:"retention_satang,omitempty" json:"retention_satang,omitempty"`
	GrossCalculated bool   `bson:"gross_calculated,omitempty" json:"gross_calculated,omitempty"`
}

type DocumentDateConfirmation struct {
	Date  string `bson:"date" json:"date"`
	Actor string `bson:"actor" json:"actor"`
}

type Draft struct {
	ID               string                    `bson:"_id" json:"draft_id"`
	Source           Source                    `bson:",inline" json:"source"`
	EvidenceID       string                    `bson:"evidence_id" json:"evidence_id"`
	DocumentID       string                    `bson:"document_id,omitempty" json:"document_id,omitempty"`
	Version          int64                     `bson:"version" json:"version"`
	PreviousID       string                    `bson:"previous_draft_id,omitempty" json:"-"`
	State            string                    `bson:"state" json:"state"`
	Reason           string                    `bson:"reason,omitempty" json:"reason,omitempty"`
	Number           string                    `bson:"document_number,omitempty" json:"document_number,omitempty"`
	DocumentDate     string                    `bson:"document_date,omitempty" json:"document_date,omitempty"`
	PrintedDate      string                    `bson:"printed_date,omitempty" json:"printed_date,omitempty"`
	SourceReview     *SourceReview             `bson:"source_review,omitempty" json:"source_review,omitempty"`
	DateConfirmation *DocumentDateConfirmation `bson:"date_confirmation,omitempty" json:"date_confirmation,omitempty"`
	DocumentType     string                    `bson:"document_type,omitempty" json:"document_type,omitempty"`
	CounterpartyName string                    `bson:"counterparty_name,omitempty" json:"counterparty_name,omitempty"`
	CounterpartyTax  string                    `bson:"counterparty_tax_id,omitempty" json:"counterparty_tax_id,omitempty"`
	Currency         string                    `bson:"currency,omitempty" json:"currency,omitempty"`
	TotalSatang      int64                     `bson:"total_satang,omitempty" json:"total_satang,omitempty"`
	Settlement       *SettlementReview         `bson:"settlement,omitempty" json:"settlement,omitempty"`
	Advice           shopbrain.BookingAdvice   `bson:"advice" json:"advice"`
	VAT              TaxReview                 `bson:"vat_review" json:"vat_review"`
	WHT              TaxReview                 `bson:"withholding_review" json:"withholding_review"`
	Adjustment       *AdjustmentEvidence       `bson:"adjustment,omitempty" json:"-"`
	Payment          *PaymentEvidence          `bson:"payment_evidence,omitempty" json:"-"`
	Review           *DraftReview              `bson:"-" json:"review,omitempty"`
	Save             *SaveAttempt              `bson:"-" json:"save,omitempty"`
	CanRecalculate   bool                      `bson:"-" json:"can_recalculate"`
	RelatedDocument  *RelatedDocument          `bson:"-" json:"related_document,omitempty"`
}

type DraftService struct {
	Store                *Store
	Advise               func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error)
	CheckLedger          func(shopID string)
	LoadAccounts         func(context.Context, string) ([]shopbrain.Account, error)
	LoadSelectedAccounts func(context.Context, string, []string) ([]shopbrain.Account, error)
	Fallback             func(context.Context, shopbrain.BookingBill, shopbrain.BookingAdvice) ([]shopbrain.BookingLine, error)
	RefreshEvidence      func(context.Context, Source) (string, error)
}

func (s *Store) draftsCollection() *mongo.Collection {
	return s.jobs.Database().Collection("booking_drafts")
}

func (s *Store) GetDraft(ctx context.Context, shopID, id string) (Draft, error) {
	var draft Draft
	err := s.draftsCollection().FindOne(ctx, bson.M{"_id": id, "shopid": shopID}).Decode(&draft)
	return draft, mapNotFound(err)
}

func (s *Store) existingDrafts(ctx context.Context, shopID string, documents []GroupDocument) (map[string]bool, error) {
	ids := make([]string, len(documents))
	for i, document := range documents {
		ids[i] = document.DraftID
	}
	cursor, err := s.draftsCollection().Find(ctx, bson.M{"shopid": shopID, "_id": bson.M{"$in": ids}}, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return nil, err
	}
	var results []struct {
		ID string `bson:"_id"`
	}
	if err := cursor.All(ctx, &results); err != nil {
		return nil, err
	}
	existing := make(map[string]bool, len(results))
	for _, result := range results {
		existing[result.ID] = true
	}
	return existing, nil
}

func (s DraftService) Draft(ctx context.Context, job Job) (string, error) {
	evidence, err := s.Store.GetEvidence(ctx, job.Source.ShopID, job.EvidenceID)
	if errors.Is(err, ErrNotFound) || (err == nil && evidence.Source != job.Source) {
		return "", &ProcessingError{Code: "draft_evidence_missing"}
	}
	if err != nil {
		return "", &ProcessingError{Code: "draft_store_unavailable", Retryable: true}
	}
	if job.Recalculation != nil {
		return s.recalculate(ctx, job, evidence)
	}
	if job.Grouping != nil {
		return s.draftGrouped(ctx, evidence, job.Grouping.Documents)
	}
	source := evidence.Source
	id := evidenceKey(source.ShopID, source.GroupID, source.Version, evidence.ID, draftSchema)
	documentID := evidenceKey(source.ShopID, source.GroupID, source.Version, "document", "1")
	if _, err := s.Store.GetDraft(ctx, source.ShopID, id); err == nil {
		return id, nil
	} else if !errors.Is(err, ErrNotFound) {
		return "", &ProcessingError{Code: "draft_store_unavailable", Retryable: true}
	}
	return id, s.persistDraft(ctx, evidence, id, documentID, false, job.SourceReview)
}

func (s DraftService) draftGrouped(ctx context.Context, evidence Evidence, documents []GroupDocument) (string, error) {
	if len(documents) == 0 {
		return "", &ProcessingError{Code: "grouping_invalid"}
	}
	existing, err := s.Store.existingDrafts(ctx, evidence.Source.ShopID, documents)
	if err != nil {
		return "", &ProcessingError{Code: "draft_store_unavailable", Retryable: true}
	}
	written := false
	for _, document := range documents {
		if existing[document.DraftID] {
			continue
		}
		if written {
			return "", ErrMoreDrafts
		}
		subset, err := documentEvidence(evidence, document.Pages)
		if err != nil {
			return "", err
		}
		if err := s.persistDraft(ctx, subset, document.DraftID, document.ID, true, nil); err != nil {
			return "", err
		}
		written = true
	}
	return documents[0].DraftID, nil
}

func (s DraftService) persistDraft(ctx context.Context, evidence Evidence, id, documentID string, grouped bool, review *SourceReview) error {
	draft := Draft{ID: id, Source: evidence.Source, EvidenceID: evidence.ID, Version: 1, SourceReview: review}
	return s.computeDraft(ctx, evidence, draft, documentID, grouped)
}

func documentEvidence(evidence Evidence, ordinals []int) (Evidence, error) {
	subset := evidence
	subset.Pages = make([]PageRef, 0, len(ordinals))
	for _, ordinal := range ordinals {
		if ordinal < 1 || ordinal > len(evidence.Pages) {
			return Evidence{}, &ProcessingError{Code: "grouping_invalid"}
		}
		subset.Pages = append(subset.Pages, evidence.Pages[ordinal-1])
	}
	return subset, nil
}

func (s DraftService) computeDraft(ctx context.Context, evidence Evidence, draft Draft, documentID string, grouped bool) error {
	bill, facts, err := s.Store.readBill(ctx, evidence)
	if err != nil {
		return &ProcessingError{Code: "draft_store_unavailable", Retryable: true}
	}
	if grouped || !facts.mixed {
		draft.DocumentID = documentID
	}
	if err := s.draftFromBill(ctx, &draft, bill, facts); err != nil {
		return err
	}
	if err := insertMissing(ctx, s.Store.draftsCollection(), draft.ID, draft); err != nil {
		return &ProcessingError{Code: "draft_store_unavailable", Retryable: true}
	}
	return nil
}

func (s DraftService) draftFromBill(ctx context.Context, draft *Draft, bill shopbrain.BookingBill, facts billRead) error {
	if facts.mixed {
		draft.SourceReview = nil
		return s.decide(ctx, draft, bill, facts)
	}
	if draft.SourceReview != nil {
		draft.SourceReview.Facts.apply(&bill, &facts)
	}
	related := relatedAction(bill.DocumentType)
	if draft.DateConfirmation != nil {
		bill.Date = draft.DateConfirmation.Date
	}
	draft.DocumentDate, draft.PrintedDate = bill.Date, facts.printedDate
	if facts.netPayable != nil || facts.retention != nil {
		draft.Settlement = &SettlementReview{NetPayable: facts.netPayable, Retention: facts.retention, GrossCalculated: facts.voucherGrossCalculated}
		if related == "" && !facts.mixed && !facts.unreadable && !facts.amountConflict && !facts.vatUnclear && !facts.withholdingUnclear {
			if gross := facts.reconciledGross(bill); gross > 0 {
				bill.TotalSatang, draft.Settlement.GrossCalculated = gross, true
			}
		}
	}
	draft.Number, draft.DocumentType, draft.Currency, draft.TotalSatang = bill.Number, bill.DocumentType, bill.Currency, bill.TotalSatang
	vatBase := facts.vatBase
	if vatBase == nil && observedSatang(facts.vatExempt) == 0 {
		vatBase = bill.SubtotalSatang
	}
	draft.VAT = taxReview(bill.VATSatang, vatBase, facts.vatUnclear)
	draft.VAT.ExemptSatang = facts.vatExempt
	draft.WHT = taxReview(bill.WHTSatang, facts.whtBase, facts.withholdingUnclear)
	draft.WHT.MultipleRates = facts.whtMultiple
	if facts.whtMultiple {
		draft.WHT.State = DraftInformation
	}
	if isAdjustmentAction(related) {
		draft.Adjustment = &facts.adjustment
	}
	if related == reviewPaymentEvidence {
		draft.Payment = &facts.payment
	}
	return s.decide(ctx, draft, bill, facts)
}

// advise asks for a booking and resolves taxes that are printed on the bill but
// do not necessarily belong in the journal.
func (s DraftService) advise(ctx context.Context, draft *Draft, bill shopbrain.BookingBill, facts billRead) (shopbrain.BookingAdvice, shopbrain.BookingBill, error) {
	advice, err := s.Advise(ctx, draft.Source.ShopID, bill)
	if err != nil {
		return advice, bill, &ProcessingError{Code: "shop_knowledge_unavailable", Retryable: true}
	}
	var none int64
	again := false
	if advice.Direction == "purchase" && observedSatang(bill.VATSatang) > 0 && shopbrain.AbbreviatedTaxInvoice(bill.DocumentType) {
		// An abbreviated tax invoice does not carry deductible input VAT.
		draft.VAT.Note, again = taxNoteAbbreviatedInvoice, true
		bill.VATSatang, bill.SubtotalSatang = &none, nil
	}
	if observedSatang(bill.WHTSatang) > 0 && advice.WHT == nil && !facts.withholdingDeducted(bill) {
		draft.WHT.Note, again = taxNoteConfirmDeduction, true
		bill.WHTSatang = &none
	}
	if again {
		if advice, err = s.Advise(ctx, draft.Source.ShopID, bill); err != nil {
			return advice, bill, &ProcessingError{Code: "shop_knowledge_unavailable", Retryable: true}
		}
	}
	return advice, bill, nil
}

// identify keeps the document's party and direction when its amounts still
// need a person, so the form does not start empty. Unsettled amounts are held
// back so nothing can be priced from them.
func (s DraftService) identify(ctx context.Context, draft *Draft, bill shopbrain.BookingBill, facts billRead) error {
	if s.Advise == nil {
		return nil
	}
	bill.TotalSatang, bill.SubtotalSatang, bill.VATSatang, bill.WHTSatang = 0, nil, nil, nil
	advice, err := s.Advise(ctx, draft.Source.ShopID, bill)
	if err != nil {
		return &ProcessingError{Code: "shop_knowledge_unavailable", Retryable: true}
	}
	draft.Advice.Direction, draft.Advice.Date = advice.Direction, advice.Date
	draft.Advice.PartyCode, draft.Advice.DocFormat = advice.PartyCode, advice.DocFormat
	draft.nameCounterparty(bill, facts)
	return nil
}

func (draft *Draft) nameCounterparty(bill shopbrain.BookingBill, facts billRead) {
	switch draft.Advice.Direction {
	case "purchase":
		draft.CounterpartyTax = checkedTaxID(bill.SellerTaxID)
	case "sale":
		draft.CounterpartyTax = checkedTaxID(bill.BuyerTaxID)
	}
	switch {
	case draft.Advice.Direction == "purchase" && !facts.sellerNameConflict:
		draft.CounterpartyName = bill.SellerName
	case draft.Advice.Direction == "sale" && !facts.buyerNameConflict:
		draft.CounterpartyName = bill.BuyerName
	}
}

func (s DraftService) decide(ctx context.Context, draft *Draft, bill shopbrain.BookingBill, facts billRead) error {
	switch {
	case facts.mixed:
		draft.State, draft.Reason = DraftGrouping, "multiple_document_headers"
		draft.Advice.Question = "กรุณาแยกหรือยืนยันกลุ่มหน้าของแต่ละใบก่อนสร้างร่าง"
		return nil
	case facts.unreadable:
		draft.State, draft.Reason = DraftManual, "unreadable_source"
		if facts.pdfPasswordRequired {
			draft.Reason = pdfPasswordRequired
			draft.Advice.Question = "เปิดไฟล์ PDF ไม่ได้เพราะต้องใช้รหัสผ่าน กรุณาอัปโหลดสำเนาที่เปิดได้โดยไม่ต้องใช้รหัสผ่าน หรือกรอกบัญชีด้วยตนเอง"
		}
		return nil
	case facts.amountConflict:
		draft.State, draft.Reason = DraftInformation, "conflicting_amounts"
		draft.Advice.Question = "พบยอดเงินต่างกันในเอกสารชุดนี้ กรุณายืนยันยอดสำหรับบันทึก"
		return s.identify(ctx, draft, bill, facts)
	case relatedAction(bill.DocumentType) != "":
		draft.State, draft.Reason = DraftInformation, originalJournalRequired
		draft.Advice.Question = "กรุณาเลือกรายการบัญชีเดิมที่เอกสารนี้อ้างถึง"
		return nil
	case !localBillCurrency(bill.Currency):
		draft.State, draft.Reason = DraftInformation, "currency_conversion_required"
		draft.Advice.Question = "กรุณาตรวจสกุลเงินและยอดในสกุลบัญชีก่อนสร้างร่าง"
		return nil
	case bill.TotalSatang <= 0:
		draft.State, draft.Reason = DraftInformation, "missing_or_nonpositive_total"
		draft.Advice.Question = "กรุณาตรวจยอดและชนิดรายการก่อนเลือกบัญชี"
		return s.identify(ctx, draft, bill, facts)
	case !consistentBillTotal(bill):
		draft.State, draft.Reason = DraftInformation, "observed_total_needs_review"
		draft.Advice.Question = "ยอดก่อนภาษีกับ VAT ไม่ตรงยอดรวม กรุณาตรวจยอดก่อนหัก ณ ที่จ่าย"
		return s.identify(ctx, draft, bill, facts)
	// Paid in full with withholding printed as a reminder is also consistent.
	case !facts.settlementFits(bill.TotalSatang, bill.WHTSatang) && !facts.settlementFits(bill.TotalSatang, nil):
		draft.State, draft.Reason = DraftInformation, "observed_settlement_needs_review"
		draft.Advice.Question = "ยอดก่อนหักกับยอดสุทธิและยอดหักไม่สอดคล้องกัน กรุณาเทียบต้นฉบับก่อนลงบัญชี"
		return s.identify(ctx, draft, bill, facts)
	case observedSatang(facts.retention) > 0:
		draft.State, draft.Reason = DraftInformation, "retention_requires_review"
		draft.Advice.Question = "พบเงินประกันผลงาน กรุณายืนยันบัญชีเงินประกันและยอดสุทธิก่อนลงบัญชี"
		return s.identify(ctx, draft, bill, facts)
	case facts.printedDate != "" && bill.Date == "":
		draft.State, draft.Reason = DraftInformation, "document_date_needs_confirmation"
		draft.Advice.Question = "กรุณายืนยันวันที่บนต้นฉบับก่อนใช้กฎตามวันที่มีผล"
		return nil
	}
	advice, bill, err := s.advise(ctx, draft, bill, facts)
	if err != nil {
		return err
	}
	if advice.Source == shopbrain.BookingNoHistory && s.LoadAccounts != nil {
		accounts, err := s.LoadAccounts(ctx, draft.Source.ShopID)
		if err != nil {
			return &ProcessingError{Code: "posting_chart_unavailable", Retryable: true}
		}
		advice.Candidates = shopbrain.BookingChartCandidates(accounts, bill, advice.Direction)
	}
	if advice.Source == shopbrain.BookingNoHistory && len(advice.Candidates) >= 2 && s.Fallback != nil {
		lines, err := s.Fallback(ctx, bill, advice)
		if err != nil {
			return err
		}
		applyFallback(&advice, lines, bill)
	}
	var invalidAccounts []string
	if s.LoadSelectedAccounts != nil && len(advice.Lines) > 0 && (advice.Source == shopbrain.BookingRule || advice.Source == shopbrain.BookingHistory) {
		invalidAccounts, err = s.checkAdvisedPostingAccounts(ctx, draft.Source.ShopID, advice.Lines)
		if err != nil {
			return &ProcessingError{Code: "posting_chart_unavailable", Retryable: true}
		}
	}
	draft.Advice = advice
	draft.nameCounterparty(bill, facts)
	switch {
	case advice.Source == shopbrain.BookingMissing || advice.Source == shopbrain.BookingConflict:
		draft.State, draft.Reason = DraftInformation, advice.Source
	case advice.Source == shopbrain.BookingNoHistory && len(advice.Candidates) < 2:
		draft.State, draft.Reason = DraftInformation, "posting_accounts_missing"
		draft.Advice.Question = "ผังบัญชียังมีบัญชีที่ลงรายการได้ไม่พอ กรุณาตรวจผังบัญชีของกิจการหรือบันทึกรายการด้วยตนเอง"
	case advice.Source == shopbrain.BookingNoHistory:
		draft.State, draft.Reason = DraftManual, "no_valid_proposal"
		draft.Advice.Question = "กรุณาเลือกบัญชีเดบิตและเครดิตสำหรับบิลนี้จากผังบัญชีของกิจการ"
	case len(invalidAccounts) > 0:
		draft.State, draft.Reason = DraftInformation, "posting_account_needs_review"
		draft.Advice.Question = "บัญชี " + strings.Join(invalidAccounts, ", ") + " ใช้ลงรายการไม่ได้ กรุณาตรวจผังบัญชีหรือแก้ร่างก่อนบันทึก"
	case !balancedLines(advice.Lines, bill.TotalSatang):
		draft.State, draft.Reason = DraftInformation, "journal_amounts_need_review"
	default:
		draft.State = DraftReady
	}
	var vatHistory, whtHistory float64
	if advice.VAT != nil {
		vatHistory = advice.VAT.VatRate
	}
	if advice.WHT != nil {
		whtHistory = advice.WHT.TaxRate
	}
	vatRate, whtRate := facts.vatRate.rate(vatHistory), facts.whtRate.rate(whtHistory)
	exempt := observedSatang(draft.VAT.ExemptSatang)
	if draft.VAT.Note == taxNoteAbbreviatedInvoice {
		draft.VAT.State = TaxNotApplicable
	} else if exempt >= 0 && taxMatches(draft.VAT, vatRate) &&
		*draft.VAT.BaseSatang+*draft.VAT.AmountSatang+exempt == bill.TotalSatang {
		draft.VAT.State, draft.VAT.Rate = DraftReady, &vatRate
		if facts.vatRateCalculated {
			draft.VAT.Note = taxNoteRateCalculated
		}
	} else if draft.VAT.State == TaxNotApplicable && (vatHistory > 0 || vatRate > 0 || facts.vatRate.unclear) {
		draft.VAT.State = DraftInformation
	}
	if draft.WHT.Note == taxNoteConfirmDeduction {
		draft.WHT.State = DraftInformation
	} else if !draft.WHT.MultipleRates && taxMatches(draft.WHT, whtRate) {
		draft.WHT.State, draft.WHT.Rate = DraftReady, &whtRate
	} else if draft.WHT.State == TaxNotApplicable && (whtHistory > 0 || whtRate > 0 || facts.whtRate.unclear) {
		draft.WHT.State = DraftInformation
	}
	return nil
}

func (s DraftService) checkAdvisedPostingAccounts(ctx context.Context, shopID string, lines []shopbrain.BookingLine) ([]string, error) {
	codes := make([]string, 0, len(lines))
	for _, line := range lines {
		codes = append(codes, line.Code)
	}
	chart, err := s.LoadSelectedAccounts(ctx, shopID, codes)
	if err != nil {
		return nil, err
	}
	posting := postingAccountNames(chart)
	var invalid []string
	for i := range lines {
		if name := posting[lines[i].Code]; name != "" {
			lines[i].Name = name
			continue
		}
		lines[i].Unpostable = true
		if !slices.Contains(invalid, lines[i].Code) {
			invalid = append(invalid, lines[i].Code)
		}
	}
	return invalid, nil
}

func localBillCurrency(currency string) bool {
	switch strings.ToLower(strings.TrimSpace(currency)) {
	case "", "thb", "฿", "บาท", "บาทไทย", "thai baht":
		return true
	default:
		return false
	}
}

func consistentBillTotal(bill shopbrain.BookingBill) bool {
	if bill.VATSatang == nil || bill.SubtotalSatang == nil {
		return true
	}
	diff := *bill.VATSatang + *bill.SubtotalSatang - bill.TotalSatang
	return *bill.VATSatang >= 0 && *bill.SubtotalSatang >= 0 && diff >= -1 && diff <= 1
}

func (r billRead) reconciledGross(bill shopbrain.BookingBill) int64 {
	if r.totalReported || bill.TotalSatang != 0 || r.netPayable == nil || bill.SubtotalSatang == nil || bill.VATSatang == nil ||
		*bill.SubtotalSatang <= 0 || *bill.VATSatang < 0 {
		return 0
	}
	gross := *bill.SubtotalSatang + *bill.VATSatang
	if !r.settlementFits(gross, bill.WHTSatang) {
		return 0
	}
	return gross
}

func (r billRead) settlementFits(gross int64, withholding *int64) bool {
	deductions := observedSatang(withholding) + observedSatang(r.retention)
	if deductions < 0 || deductions > gross {
		return false
	}
	if r.netPayable == nil {
		return true
	}
	difference := gross - deductions - *r.netPayable
	return *r.netPayable >= 0 && difference >= -1 && difference <= 1
}

func observedSatang(amount *int64) int64 {
	if amount == nil {
		return 0
	}
	return *amount
}

func taxReview(amount, base *int64, unclear bool) TaxReview {
	review := TaxReview{State: DraftInformation, AmountObservation: ObservationMissing, AmountSatang: amount, BaseSatang: base}
	if unclear {
		review.AmountObservation = ObservationUnclear
	} else if amount != nil {
		review.AmountObservation = ObservationFound
		if *amount == 0 {
			review.State = TaxNotApplicable
		}
	}
	return review
}

func taxMatches(tax TaxReview, rate float64) bool {
	if tax.AmountObservation == ObservationUnclear || !(rate > 0 && rate <= 100) || tax.BaseSatang == nil || tax.AmountSatang == nil ||
		*tax.AmountSatang <= 0 || *tax.BaseSatang <= 0 {
		return false
	}
	expected := int64(math.Round(float64(*tax.BaseSatang) * rate / 100))
	diff := *tax.AmountSatang - expected
	return diff >= -1 && diff <= 1
}

func applyFallback(advice *shopbrain.BookingAdvice, lines []shopbrain.BookingLine, bill shopbrain.BookingBill) bool {
	if !balancedLines(lines, bill.TotalSatang) {
		return false
	}
	chart := make(map[string]shopbrain.CodeName, len(advice.Candidates))
	for _, account := range advice.Candidates {
		chart[account.Code] = account
	}
	var proposedVAT, voucherWithholding int64
	requiredVoucherWithholding := int64(0)
	if isPaymentVoucher(bill.DocumentType) && advice.Direction == "purchase" {
		requiredVoucherWithholding = observedSatang(bill.WHTSatang)
	}
	needsPurchaseDebit := advice.Direction == "purchase" && strings.TrimSpace(bill.Description) != ""
	paidCash := advice.Direction == "purchase" && explicitCashSettlement(bill)
	purchaseDebitFound := false
	differentAccount := false
	for i := range lines {
		account, ok := chart[lines[i].Code]
		if !ok {
			return false
		}
		lines[i].Name = account.Name
		differentAccount = differentAccount || lines[i].Code != lines[0].Code
		compactName := strings.ReplaceAll(account.Name, " ", "")
		if requiredVoucherWithholding > 0 && lines[i].Side == "C" && account.Category == 2 && strings.Contains(compactName, "หักณที่จ่าย") {
			voucherWithholding += lines[i].AmountSatang
		}
		if paidCash && lines[i].Side == "C" && strings.Contains(compactName, "เจ้าหนี้") && !strings.Contains(compactName, "ภาษี") {
			return false
		}
		if needsPurchaseDebit && lines[i].Side == "D" {
			if strings.Contains(compactName, "ภาษีอากร") && !hasDirectTaxExpense(bill.Description) {
				return false
			}
			purchaseDebitFound = purchaseDebitFound || itemPurchaseAccount(account, compactName)
		}
		if (strings.Contains(compactName, "ภาษีซื้อ") || strings.Contains(compactName, "ภาษีขาย")) &&
			!strings.Contains(compactName, "ต้องห้าม") && !strings.Contains(compactName, "ขอคืนไม่ได้") {
			if lines[i].AmountSatang > observedSatang(bill.VATSatang)-proposedVAT {
				return false
			}
			proposedVAT += lines[i].AmountSatang
		}
	}
	if !differentAccount || needsPurchaseDebit && !purchaseDebitFound || proposedVAT != 0 && proposedVAT != observedSatang(bill.VATSatang) ||
		voucherWithholding != requiredVoucherWithholding {
		return false
	}
	advice.Source, advice.Lines = DraftAI, lines
	advice.Warnings = append(advice.Warnings, "ข้อเสนอจาก AI · ยังไม่มีรายการอ้างอิงของกิจการ")
	return true
}

func explicitCashSettlement(bill shopbrain.BookingBill) bool {
	payment := strings.Join(strings.Fields(strings.ToLower(bill.Payment)), "")
	for _, extra := range []string{"ยังไม่", "ค้างชำระ", "ค้างจ่าย", "บางส่วน", "มัดจำ", "โอน", "บัตร", "เช็ค", "เช็ก", "unpaid", "notpaid", "notyetpaid", "paidinpart", "partially", "deposit", "transfer", "card", "cheque"} {
		if strings.Contains(payment, extra) {
			return false
		}
	}
	for _, paid := range []string{"ชำระเงินสดแล้ว", "ชำระด้วยเงินสดแล้ว", "จ่ายเงินสดแล้ว", "รับเงินสดแล้ว", "paidincash", "cashreceived"} {
		if strings.Contains(payment, paid) {
			return true
		}
	}
	return strings.Contains(bill.DocumentType, "ใบเสร็จ") && strings.Contains(payment, "รับชำระเงินสด")
}

// VAT or withholding mentioned on an ordinary purchase is not itself a tax expense.
func hasDirectTaxExpense(description string) bool {
	compact := strings.Join(strings.Fields(description), "")
	for _, term := range []string{"ค่าอากร", "อากรแสตมป์", "อากรขาเข้า", "อากรขาออก", "ค่าภาษีอากร", "ชำระภาษีที่ดิน", "ชำระภาษีป้าย", "ค่าภาษีรถ", "ภาษีสรรพสามิต"} {
		if strings.Contains(compact, term) {
			return true
		}
	}
	return false
}

func itemPurchaseAccount(account shopbrain.CodeName, name string) bool {
	switch account.Category {
	case 0, 5: // Accept expenses and legacy chart rows with no category.
		return true
	case 1:
		for _, settlement := range []string{"เงินสด", "เงินฝาก", "ลูกหนี้", "ภาษีซื้อ", "ภาษีถูกหัก", "หักณที่จ่าย"} {
			if strings.Contains(name, settlement) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func balancedLines(lines []shopbrain.BookingLine, total int64) bool {
	if len(lines) < 2 || len(lines) > 40 || total <= 0 {
		return false
	}
	var debit, credit int64
	for _, l := range lines {
		if l.Code == "" || l.AmountSatang <= 0 || l.AmountSatang > total {
			return false
		}
		switch l.Side {
		case "D":
			if l.AmountSatang > total-debit {
				return false
			}
			debit += l.AmountSatang
		case "C":
			if l.AmountSatang > total-credit {
				return false
			}
			credit += l.AmountSatang
		default:
			return false
		}
	}
	return debit == total && credit == total
}
