package booking

import (
	"context"
	"testing"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

func TestPaymentVoucherSeparatesPayerPayeeAndGrossFromNet(t *testing.T) {
	for _, tc := range []struct {
		name, total, net   string
		wantGross, wantNet int64
	}{
		{"legacy evidence placed net in total", "4,750.00", "", 500000, 475000},
		{"net explicitly recorded", "", "4,750.00", 500000, 475000},
		{"different amount cannot be reconciled", "4,700.00", "", 470000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := fixtureExtractedPage()
			page.Fields = map[string]Observed{}
			for key, value := range map[string]string{
				"document_type": "ใบสำคัญจ่าย", "seller_name": "บริษัทผู้จ่าย", "seller_tax_id": "0123456789123",
				"buyer_name": "ผู้รับเงิน", "buyer_tax_id": "0123456789000", "subtotal": "5,000.00",
				"withholding": "(250.00)", "items": "ค่าเช่ายานพาหนะ 5,000.00\nหัก ณ ที่จ่าย 5% (250.00)",
				"total": tc.total, "net_payable": tc.net,
			} {
				if value != "" {
					page.Fields[key] = Observed{State: ObservationFound, Text: value}
				}
			}
			bill, facts, err := readBillFromPages("group", 1, func(int) (ExtractedPage, error) { return page, nil })
			normalizeVoucherParties("8", &bill, &facts)
			if err != nil || bill.BuyerName != "บริษัทผู้จ่าย" || bill.BuyerTaxID != "0123456789123" || bill.SellerName != "ผู้รับเงิน" {
				t.Fatalf("incorrect voucher roles: %+v, %v", bill, err)
			}
			if bill.TotalSatang != tc.wantGross || observedSatang(facts.netPayable) != tc.wantNet {
				t.Fatalf("wrong voucher settlement: %+v, %+v", bill, facts)
			}
			if tc.wantNet != 0 && (facts.whtRate.rate(0) != 5 || observedSatang(facts.whtBase) != 500000) {
				t.Fatalf("printed withholding was not reconciled: %+v", facts)
			}
			if tc.wantNet == 0 && !facts.amountConflict {
				t.Fatal("the mismatched total must require review")
			}
		})
	}
}

func TestLegacyVoucherPreservesExistingSellerAndBuyerRoles(t *testing.T) {
	bill := shopbrain.BookingBill{DocumentType: "ใบสำคัญจ่าย", SellerName: "ผู้รับเงิน", BuyerName: "กิจการผู้จ่าย"}
	facts := billRead{sellerNameConflict: true}
	normalizeVoucherParties("7", &bill, &facts)
	if bill.BuyerName != "กิจการผู้จ่าย" || bill.SellerName != "ผู้รับเงิน" || !facts.sellerNameConflict || facts.buyerNameConflict {
		t.Fatalf("refresh inverted the parties of an older draft: %+v", bill)
	}
}

func TestPaymentVoucherProposalMustCarryPrintedWithholding(t *testing.T) {
	wht := int64(25000)
	bill := shopbrain.BookingBill{DocumentType: "ใบสำคัญจ่าย", TotalSatang: 500000, WHTSatang: &wht, Description: "ค่าเช่ารถ"}
	advice := shopbrain.BookingAdvice{Direction: "purchase", Candidates: []shopbrain.CodeName{
		{Code: "expense", Name: "ค่าเช่ารถ", Category: 5},
		{Code: "cash", Name: "เงินสดในมือ", Category: 1},
		{Code: "tax", Name: "ภาษีหัก ณ ที่จ่ายค้างจ่าย", Category: 2},
	}}
	if applyFallback(&advice, []shopbrain.BookingLine{
		{Code: "expense", Side: "D", AmountSatang: 500000},
		{Code: "cash", Side: "C", AmountSatang: 500000},
	}, bill) {
		t.Fatal("accepted a proposal that credited the gross to cash")
	}
	if !applyFallback(&advice, []shopbrain.BookingLine{
		{Code: "expense", Side: "D", AmountSatang: 500000},
		{Code: "cash", Side: "C", AmountSatang: 475000},
		{Code: "tax", Side: "C", AmountSatang: 25000},
	}, bill) {
		t.Fatal("rejected a proposal with reconciled net cash and withholding")
	}
}

func TestBookingKeepsTaxableGrossAndNetPayableSeparate(t *testing.T) {
	p := fixtureExtractedPage()
	for name, value := range map[string]string{
		"total": "42,638.85", "subtotal": "40,920.00", "vat": "1,718.85", "withholding": "(1,554.90)",
		"vat_taxable_base": "24,555.00", "vat_exempt_base": "16,365.00", "net_payable": "41,083.95",
		"withholding_base": "31,098.00", "withholding_breakdown": "3%: 736.65; 5%: 818.25",
	} {
		p.Fields[name] = Observed{State: ObservationFound, Text: value}
	}
	bill, facts, err := readBillFromPages("group", 1, func(int) (ExtractedPage, error) { return p, nil })
	if err != nil || !p.valid() {
		t.Fatalf("structured observations rejected: %v", err)
	}
	d := DraftService{Advise: func(_ context.Context, _ string, got shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		if got.TotalSatang != 4263885 || got.WHTSatang == nil || *got.WHTSatang != 155490 {
			t.Fatalf("pricing used net or signed deductions: %+v", got)
		}
		return settlementTestAdvice(got.TotalSatang), nil
	}}
	result := Draft{}
	if err := d.draftFromBill(context.Background(), &result, bill, facts); err != nil {
		t.Fatal(err)
	}
	if result.State != DraftReady || result.TotalSatang != 4263885 || result.Settlement == nil || result.Settlement.NetPayable == nil ||
		*result.Settlement.NetPayable != 4108395 || result.Settlement.GrossCalculated {
		t.Fatalf("incorrect displayed settlement facts: %+v", result)
	}
	if result.VAT.State != DraftReady || result.VAT.BaseSatang == nil || *result.VAT.BaseSatang != 2455500 ||
		result.VAT.ExemptSatang == nil || *result.VAT.ExemptSatang != 1636500 {
		t.Fatalf("mixed VAT base did not reconcile: %+v", result.VAT)
	}
	if result.WHT.State != DraftInformation || !result.WHT.MultipleRates || result.WHT.BaseSatang != nil {
		t.Fatalf("multi-rate withholding should need separate confirmation: %+v", result.WHT)
	}
}

func TestBookingReconcilesGrossOnlyFromMatchingPrintedParts(t *testing.T) {
	for _, tc := range []struct {
		name, gross, net, retention, reason string
		wantGross                           int64
		calculated                          bool
	}{
		{"no gross printed but amounts agree", "", "104.00", "", "", 10700, true},
		{"net differs from visible components", "107.00", "103.00", "", "observed_settlement_needs_review", 10700, false},
		{"net alone cannot become the total", "", "103.00", "", "missing_or_nonpositive_total", 0, false},
		{"explicit zero gross cannot be replaced", "0", "104.00", "", "missing_or_nonpositive_total", 0, false},
		{"retention must reach a reviewer", "", "94.00", "(10.00)", "retention_requires_review", 10700, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixtureExtractedPage()
			for name, value := range map[string]string{"total": tc.gross, "subtotal": "100.00", "vat": "7.00", "withholding": "-3.00",
				"net_payable": tc.net, "retention": tc.retention} {
				field := Observed{State: ObservationMissing}
				if value != "" {
					field = Observed{State: ObservationFound, Text: value}
				}
				p.Fields[name] = field
			}
			bill, facts, err := readBillFromPages("group", 1, func(int) (ExtractedPage, error) { return p, nil })
			if err != nil {
				t.Fatal(err)
			}
			d := DraftService{Advise: func(_ context.Context, _ string, got shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
				if tc.reason != "" && got.TotalSatang != 0 || tc.reason == "" && got.TotalSatang != tc.wantGross {
					t.Fatalf("unsafe amount reached proposal: %+v", got)
				}
				return settlementTestAdvice(got.TotalSatang), nil
			}}
			draft := Draft{}
			if err := d.draftFromBill(context.Background(), &draft, bill, facts); err != nil || draft.Reason != tc.reason ||
				draft.TotalSatang != tc.wantGross || draft.Settlement == nil || draft.Settlement.GrossCalculated != tc.calculated {
				t.Fatalf("unexpected draft: %+v %v", draft, err)
			}
			if tc.reason != "" && (draft.State != DraftInformation || len(draft.Advice.Lines) != 0) {
				t.Fatalf("unverified amounts shouldn't suggest booking lines: %+v", draft)
			}
		})
	}
}

func settlementTestAdvice(gross int64) shopbrain.BookingAdvice {
	return shopbrain.BookingAdvice{Source: shopbrain.BookingHistory, VAT: &shopbrain.VatInfo{VatRate: 7}, WHT: &shopbrain.WhtInfo{TaxRate: 5},
		Lines: []shopbrain.BookingLine{{Code: "debit", Side: "D", AmountSatang: gross}, {Code: "credit", Side: "C", AmountSatang: gross}}}
}
