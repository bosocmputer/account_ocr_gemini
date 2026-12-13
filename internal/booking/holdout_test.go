package booking

import (
	"context"
	"errors"
	"maps"
	"os/exec"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"go.mongodb.org/mongo-driver/bson"
)

func TestHoldoutSeparatesOCRAndAccountingAccuracyAndCapsPDFPages(t *testing.T) {
	for _, command := range []string{"pdfseparate", "pdfinfo"} {
		if _, err := exec.LookPath(command); err != nil {
			t.Skipf("%s not installed", command)
		}
	}
	expectedBase, expectedVAT, absentWHT, revisionTime := int64(100000), int64(7000), int64(0), int64(1200)
	label := HoldoutLabel{
		Pages: []map[string]Observed{{"document_date": {State: ObservationFound, Text: "2026-11-30"}, "total": {State: ObservationFound, Text: "1070.00"}},
			{"document_number": {State: ObservationFound, Text: "OTHER"}}},
		Lines: []shopbrain.BookingLine{{Code: "5100", Side: "D", AmountSatang: 106000}, {Code: "2100", Side: "C", AmountSatang: 106000}},
		VAT:   &HoldoutTaxLabel{Base: &expectedBase, Amount: &expectedVAT}, WHT: &HoldoutTaxLabel{Amount: &absentWHT},
		State: DraftReady, ReviewMilliseconds: &revisionTime,
	}
	calls := 0
	report, err := (HoldoutEvaluator{
		Extract: func(_ context.Context, page Media) (ExtractedPage, error) {
			calls++
			if page.Type != "application/pdf" {
				t.Fatal("OCR did not receive a split PDF page")
			}
			read := fixtureExtractedPage()
			read.TotalTokens = 155
			read.Fields["document_date"] = Observed{State: ObservationFound, Text: "๓๐/๑๑/๒๕๖๙"}
			read.Fields["total"] = Observed{State: ObservationFound, Text: "๑,๐๗๐.๐๐"}
			read.Fields["subtotal"] = Observed{State: ObservationFound, Text: "1000.00"}
			read.Fields["vat"] = Observed{State: ObservationFound, Text: "70.00"}
			read.Fields["withholding"] = Observed{State: ObservationFound, Text: "0"}
			return read, nil
		},
		Drafts: DraftService{Advise: func(_ context.Context, id string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			if id != "shop-a" || bill.TotalSatang != 107000 {
				t.Fatalf("draft input should use OCR, not reference labels: %s %+v", id, bill)
			}
			return shopbrain.BookingAdvice{Source: shopbrain.BookingHistory, VAT: &shopbrain.VatInfo{VatRate: 7},
				Lines: []shopbrain.BookingLine{{Code: "5100", Side: "D", AmountSatang: 107000}, {Code: "2100", Side: "C", AmountSatang: 107000}}}, nil
		}},
	}).Run(context.Background(), []HoldoutCase{
		{ShopID: "shop-a", GroupID: "group-a", Files: [][]byte{testPDF()}, Label: label},
		{ShopID: "shop-b", GroupID: "group-b", Files: [][]byte{{0xFF, 0xD8, 0xFF, 0xE0}}},
	}, HoldoutLimits{Pages: 2, Proposals: 0})
	if err != nil || calls != 2 || report.OCRRequests != 2 || report.OCRInputTokens != 202 ||
		report.OCRTotalTokens != 310 || report.ProposalRequests != 0 {
		t.Fatalf("unexpected provider usage: %+v, %v", report, err)
	}
	a := report.Shops["shop-a"]
	b := report.Shops["shop-b"]
	if a.OCR["total"] != (HoldoutScore{1, 1}) || a.OCR["document_date"] != (HoldoutScore{1, 1}) ||
		a.OCR["document_number"] != (HoldoutScore{0, 1}) || a.Accounts != (HoldoutScore{1, 1}) ||
		a.LineAmounts != (HoldoutScore{0, 1}) || a.VAT != (HoldoutScore{1, 1}) || a.WHT != (HoldoutScore{1, 1}) ||
		a.States[DraftReady] != 1 || a.ReviewTimes.Count != 1 || a.ReviewTimes.TotalMilliseconds != 1200 ||
		b.Failures["page_budget"] != 1 || b.Cases != 1 {
		t.Fatalf("unexpected metrics: %+v, %+v", a, b)
	}
}

func TestHoldoutCountsFailedOCRInLabeledDenominators(t *testing.T) {
	evaluator := HoldoutEvaluator{
		Extract: func(context.Context, Media) (ExtractedPage, error) {
			return ExtractedPage{}, errors.New("private original URL")
		},
		Drafts: DraftService{Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			t.Fatal("drafting must not run when OCR failed")
			return shopbrain.BookingAdvice{}, nil
		}},
	}
	report, err := evaluator.Run(context.Background(), []HoldoutCase{
		{ShopID: "shop", GroupID: "a", Files: [][]byte{{0xFF, 0xD8, 0xFF, 0x01}}, Label: HoldoutLabel{
			Pages: []map[string]Observed{{"total": {State: ObservationFound, Text: "10.00"}}}, State: DraftReady,
		}},
	}, HoldoutLimits{Pages: 1})
	if err != nil || report.OCRRequests != 1 || report.Shops["shop"].Failures["ocr_failed"] != 1 ||
		report.Shops["shop"].OCR["total"] != (HoldoutScore{0, 1}) || report.Shops["shop"].Expected != (HoldoutScore{0, 1}) {
		t.Fatalf("unsuccessful readings disappeared from the report: %+v, %v", report, err)
	}
}

func TestHoldoutCountsVerifiedReadyDraftsOnlyWithCompleteAccountingLabels(t *testing.T) {
	zero := int64(0)
	lines := []shopbrain.BookingLine{{Code: "100", Side: "D", AmountSatang: 1000}, {Code: "200", Side: "C", AmountSatang: 1000}}
	pages := []map[string]Observed{{
		"document_type":   {State: ObservationFound, Text: "ใบเสร็จรับเงิน"},
		"document_date":   {State: ObservationFound, Text: "2026-11-30"},
		"document_number": {State: ObservationFound, Text: "INV-1"},
		"total":           {State: ObservationFound, Text: "10.00"},
		"seller_tax_id":   {State: ObservationFound, Text: "0105500000011"},
		"buyer_tax_id":    {State: ObservationMissing},
	}}
	label := HoldoutLabel{State: DraftReady, Lines: lines, Pages: pages, VAT: &HoldoutTaxLabel{Amount: &zero}, WHT: &HoldoutTaxLabel{Amount: &zero}}
	noTax := TaxReview{State: TaxNotApplicable, AmountSatang: &zero}
	draft := HoldoutObservation{ShopID: "shop", PageCount: 1, Pages: pages, State: DraftReady, Lines: lines, VAT: noTax, WHT: noTax}
	t.Run("matching unbalanced lines cannot verify a draft", func(t *testing.T) {
		badLabel, badDraft := label, draft
		badLabel.Lines = append([]shopbrain.BookingLine(nil), lines...)
		badLabel.Lines[1].AmountSatang--
		badDraft.Lines = badLabel.Lines
		var result HoldoutReport
		if err := result.Score(badDraft, badLabel); err != nil {
			t.Fatal(err)
		}
		if result.VerifiedReadyDrafts != 0 || result.Shops["shop"].LineAmounts.Matches != 1 {
			t.Fatal("matching amounts alone should not verify an unbalanced draft")
		}
	})
	t.Run("positive VAT cannot be not applicable", func(t *testing.T) {
		amount, base := int64(70), int64(1000)
		badLabel, badDraft := label, draft
		badLabel.VAT = &HoldoutTaxLabel{Amount: &amount, Base: &base}
		badDraft.VAT = TaxReview{State: TaxNotApplicable, AmountSatang: &amount, BaseSatang: &base}
		var result HoldoutReport
		if err := result.Score(badDraft, badLabel); err != nil {
			t.Fatal(err)
		}
		if result.VerifiedReadyDrafts != 0 || result.Shops["shop"].VAT.Matches != 0 {
			t.Fatal("positive VAT scored as not applicable")
		}
	})
	var report HoldoutReport
	if err := report.Score(draft, label); err != nil {
		t.Fatal(err)
	}
	partial := label
	partial.Pages = []map[string]Observed{{"document_number": pages[0]["document_number"]}}
	if err := report.Score(draft, partial); err != nil {
		t.Fatal(err)
	}
	undocumentedOtherPage := label
	undocumentedOtherPage.Pages = []map[string]Observed{pages[0], {}}
	twoPageDraft := draft
	twoPageDraft.PageCount, twoPageDraft.Pages = 2, undocumentedOtherPage.Pages
	if err := report.Score(twoPageDraft, undocumentedOtherPage); err != nil {
		t.Fatal(err)
	}
	partialTax := label
	vat := int64(70)
	partialTax.VAT = &HoldoutTaxLabel{Amount: &vat}
	taxedDraft := draft
	taxedDraft.VAT = TaxReview{State: DraftReady, AmountSatang: &vat}
	if err := report.Score(taxedDraft, partialTax); err != nil {
		t.Fatal(err)
	}
	base := int64(1000)
	partialTax.VAT.Base, taxedDraft.VAT.BaseSatang = &base, &base
	if err := report.Score(taxedDraft, partialTax); err != nil {
		t.Fatal(err)
	}
	draft.Pages = []map[string]Observed{maps.Clone(pages[0])}
	draft.Pages[0]["document_number"] = Observed{State: ObservationFound, Text: "INV-2"}
	if err := report.Score(draft, label); err != nil {
		t.Fatal(err)
	}
	draft.Pages = pages
	label.WHT = nil
	if err := report.Score(draft, label); err != nil {
		t.Fatal(err)
	}
	if report.VerifiedReadyDrafts != 2 || report.Shops["shop"].VerifiedReadyDrafts != 2 {
		t.Fatalf("partial review or mismatched OCR counted as verified: %+v", report)
	}
	if report.Shops["shop"].OCR["document_number"].Labels != 7 || report.Shops["shop"].VAT.Matches != 7 {
		t.Fatalf("partial reviews should still score their labeled fields: %+v", report.Shops["shop"])
	}
}

func TestHoldoutRunsProductionBookingAgainstFrozenHistory(t *testing.T) {
	cutoff := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	makeJournal := func(id, expense string, savedAt time.Time) shopbrain.Journal {
		t.Helper()
		data, err := bson.Marshal(bson.M{
			"guidfixed": id, "docno": id, "docdate": cutoff.AddDate(0, 0, -1), "createdat": savedAt,
			"debtaccounttype": 1, "creditor": bson.M{"code": "C1", "taxid": "0105500000001"},
			"accountdescription": "วัสดุสำนักงาน",
			"journaldetail":      bson.A{bson.M{"accountcode": expense, "debitamount": 107.0}, bson.M{"accountcode": "2100", "creditamount": 107.0}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var journal shopbrain.Journal
		if err := bson.Unmarshal(data, &journal); err != nil {
			t.Fatal(err)
		}
		return journal
	}
	holdout := shopbrain.SelectBookingHoldout([]shopbrain.Journal{
		makeJournal("prior", "5100", cutoff.AddDate(0, 0, -2)),
		makeJournal("future", "5200", cutoff.AddDate(0, 0, 2)),
	}, nil, cutoff)
	master := shopbrain.MasterData{Shop: shopbrain.ShopInfo{ShopID: "shop", Name: "ร้านทดสอบ"},
		Accounts: []shopbrain.Account{{Code: "5100"}, {Code: "5200"}, {Code: "2100"}}}
	brain := shopbrain.Build(master, holdout.History, nil, 0, shopbrain.DefaultOptions(cutoff))
	evaluator := HoldoutEvaluator{
		Extract: func(context.Context, Media) (ExtractedPage, error) {
			read := fixtureExtractedPage()
			for name, value := range map[string]string{"document_date": "30/11/2569", "buyer_name": "ร้านทดสอบ", "seller_tax_id": "0105500000001", "items": "วัสดุสำนักงาน"} {
				read.Fields[name] = Observed{State: ObservationFound, Text: value}
			}
			return read, nil
		},
		Drafts: DraftService{Advise: func(_ context.Context, _ string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			return brain.AdviseBooking(bill, nil), nil
		}},
	}
	report, err := evaluator.Run(context.Background(), []HoldoutCase{
		{ShopID: "shop", GroupID: "heldout", Files: [][]byte{{0xFF, 0xD8, 0xFF, 0x01}}, Label: HoldoutLabel{
			Lines: []shopbrain.BookingLine{{Code: "5100", Side: "D", AmountSatang: 10700}, {Code: "2100", Side: "C", AmountSatang: 10700}},
			State: DraftReady,
		}},
	}, HoldoutLimits{Pages: 1})
	got := report.Shops["shop"]
	if err != nil || got.Sources[shopbrain.BookingHistory] != 1 || got.Accounts.Matches != 1 || got.LineAmounts.Matches != 1 || got.States[DraftReady] != 1 {
		t.Fatalf("frozen history did not produce the recorded booking: %+v, %v", got, err)
	}
}

func TestHoldoutCapsFallbackAndDoesNotRescoreTheSameImage(t *testing.T) {
	image := func(n byte) []byte { return []byte{0xFF, 0xD8, 0xFF, n} }
	fallbacks, reads := 0, 0
	evaluator := HoldoutEvaluator{
		Extract: func(_ context.Context, _ Media) (ExtractedPage, error) {
			reads++
			return fixtureExtractedPage(), nil
		},
		Drafts: DraftService{
			Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
				return shopbrain.BookingAdvice{Source: shopbrain.BookingNoHistory, Candidates: []shopbrain.CodeName{{Code: "1"}, {Code: "2"}}}, nil
			},
			Fallback: func(context.Context, shopbrain.BookingBill, shopbrain.BookingAdvice) ([]shopbrain.BookingLine, error) {
				fallbacks++
				return nil, errors.New("secret from provider logs")
			},
		},
	}
	report, err := evaluator.Run(context.Background(), []HoldoutCase{
		{ShopID: "shop", GroupID: "a", Files: [][]byte{image(1)}},
		{ShopID: "shop", GroupID: "copy", Files: [][]byte{image(1)}},
		{ShopID: "shop", GroupID: "b", Files: [][]byte{image(2)}},
	}, HoldoutLimits{Pages: 5, Proposals: 1})
	if err != nil || reads != 2 || fallbacks != 1 || report.ProposalRequests != 1 || report.Shops["shop"].Failures["duplicate_source"] != 1 ||
		report.Shops["shop"].Failures["draft_failed"] != 1 || report.Shops["shop"].Failures["proposal_budget"] != 1 {
		t.Fatalf("fallback or duplicate was not bounded: %+v %v, reads %d, fallbacks %d", report, err, reads, fallbacks)
	}
}

func TestHoldoutUsesProductionPaymentVoucherPartyRoles(t *testing.T) {
	read := fixtureExtractedPage()
	read.Fields["document_type"] = Observed{State: ObservationFound, Text: "ใบสำคัญจ่าย"}
	read.Fields["seller_name"] = Observed{State: ObservationFound, Text: "บริษัทผู้จ่าย"}
	read.Fields["seller_tax_id"] = Observed{State: ObservationFound, Text: "0123456789123"}
	read.Fields["buyer_name"] = Observed{State: ObservationFound, Text: "ผู้รับเงิน"}
	read.Fields["buyer_tax_id"] = Observed{State: ObservationFound, Text: "1234567890123"}
	var advised shopbrain.BookingBill
	var captured HoldoutObservation
	evaluator := HoldoutEvaluator{
		Extract: func(context.Context, Media) (ExtractedPage, error) { return read, nil },
		Drafts: DraftService{Advise: func(_ context.Context, _ string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			advised = bill
			return shopbrain.BookingAdvice{}, nil
		}},
		Observe: func(outcome HoldoutObservation) { captured = outcome },
	}
	_, err := evaluator.Run(context.Background(), []HoldoutCase{
		{ShopID: "shop-a", GroupID: "voucher", Files: [][]byte{{0xFF, 0xD8, 0xFF, 0xE0}}},
	}, HoldoutLimits{Pages: 1})
	if err != nil || advised.BuyerName != "บริษัทผู้จ่าย" || advised.BuyerTaxID != "0123456789123" ||
		advised.SellerName != "ผู้รับเงิน" || advised.SellerTaxID != "1234567890123" {
		t.Fatalf("booking decision received incorrect voucher roles: %+v, capture failure %s, error %v", advised, captured.Failure, err)
	}
	if captured.Pages[0]["seller_tax_id"].Text != "0123456789123" || captured.Pages[0]["buyer_tax_id"].Text != "1234567890123" {
		t.Fatal("scoring should keep fields as the OCR reported them")
	}
}
