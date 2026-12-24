package booking

import (
	"context"
	"testing"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

func amountPage(values map[string]string) ExtractedPage {
	page := ExtractedPage{Fields: map[string]Observed{}}
	for name, value := range values {
		page.Fields[name] = Observed{State: ObservationFound, Text: value}
	}
	return page
}

func TestVATReconcilesPrintedAmounts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pages      []map[string]string
		ready      bool
		base, rate float64
		total      float64
		calculated bool
	}{
		{"rate not printed", []map[string]string{{"subtotal": "2,900.00", "vat": "203.00", "total": "3,103.00"}}, true, 2900, 7, 3103, true},
		{"subtotal before discount", []map[string]string{{"subtotal": "2,995.00", "vat": "189.07", "total": "2,890.00"}}, true, 2700.93, 7, 2890, true},
		{"discount with printed base and rate", []map[string]string{{"subtotal": "1,920", "vat_taxable_base": "1,542.06", "vat_rate": "7", "vat": "107.94", "total": "1,650.00"}}, true, 1542.06, 7, 1650, false},
		{"VAT-inclusive subtotal", []map[string]string{{"subtotal": "1,070.00", "vat": "70.00", "total": "1,070.00"}}, true, 1000, 7, 1070, true},
		{"original and copy read different subtotals", []map[string]string{{"subtotal": "1,350.00", "vat": "75.17", "total": "1,149.00"}, {"subtotal": "1,073.83", "vat": "75.17", "total": "1,149.00"}}, true, 1073.83, 7, 1149, true},
		{"taxable and exempt goods", []map[string]string{{"subtotal": "1,500.00", "vat_exempt_base": "500.00", "vat": "70.00", "total": "1,570.00"}}, true, 1000, 7, 1570, true},
		{"total printed after withholding", []map[string]string{{"subtotal": "1,000.00", "vat": "70.00", "withholding": "30.00", "total": "1,040.00"}}, true, 1000, 7, 1070, true},
		{"VAT does not fit seven percent", []map[string]string{{"subtotal": "1,000.00", "vat": "50.00", "total": "1,050.00"}}, false, 0, 0, 1050, false},
		{"pages disagree on the total", []map[string]string{{"vat": "70.00", "total": "1,070.00"}, {"vat": "70.00", "total": "1,170.00"}}, false, 0, 0, 1070, false},
		{"another printed rate", []map[string]string{{"subtotal": "1,000.00", "vat": "70.00", "vat_rate": "10%", "total": "1,070.00"}}, false, 0, 0, 1070, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := make([]ExtractedPage, len(tc.pages))
			for i, values := range tc.pages {
				pages[i] = amountPage(values)
			}
			bill, facts, err := readBillFromPages("group", len(pages), func(i int) (ExtractedPage, error) { return pages[i], nil })
			if err != nil {
				t.Fatal(err)
			}
			service := DraftService{Advise: func(_ context.Context, _ string, got shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
				return settlementTestAdvice(got.TotalSatang), nil
			}}
			var draft Draft
			if err := service.draftFromBill(context.Background(), &draft, bill, facts); err != nil {
				t.Fatal(err)
			}
			if float64(bill.TotalSatang)/100 != tc.total || (draft.VAT.State == DraftReady) != tc.ready {
				t.Fatalf("total=%d draft=%s/%s VAT=%+v", bill.TotalSatang, draft.State, draft.Reason, draft.VAT)
			}
			if !tc.ready {
				return
			}
			if draft.State != DraftReady || float64(*draft.VAT.BaseSatang)/100 != tc.base || *draft.VAT.Rate != tc.rate || (draft.VAT.Note == taxNoteRateCalculated) != tc.calculated {
				t.Fatalf("draft=%s/%s base=%d VAT=%+v", draft.State, draft.Reason, *draft.VAT.BaseSatang, draft.VAT)
			}
		})
	}
}

func TestPrintedWithholdingNeedsProofOfDeduction(t *testing.T) {
	bill := map[string]string{"subtotal": "400.00", "vat": "28.00", "total": "428.00", "withholding": "12.00"}
	with := func(extra map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range []map[string]string{bill, extra} {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		page    map[string]string
		history *shopbrain.WhtInfo
		want    int64
		note    string
	}{
		{"reminder on the bill", bill, nil, 0, taxNoteConfirmDeduction},
		{"paid in full", with(map[string]string{"net_payable": "428.00", "withholding_rate": "3%", "withholding_base": "400.00"}), nil, 0, taxNoteConfirmDeduction},
		{"net payment proves it", with(map[string]string{"net_payable": "416.00"}), nil, 1200, ""},
		{"printed base and rate", with(map[string]string{"withholding_rate": "3%", "withholding_base": "400.00"}), nil, 1200, ""},
		{"shop always deducts", bill, &shopbrain.WhtInfo{TaxType: 1, ConditionTaxType: 1, TaxRate: 3}, 1200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := amountPage(tc.page)
			got, facts, err := readBillFromPages("group", 1, func(int) (ExtractedPage, error) { return page, nil })
			if err != nil {
				t.Fatal(err)
			}
			var booked int64
			service := DraftService{Advise: func(_ context.Context, _ string, b shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
				booked = observedSatang(b.WHTSatang)
				advice := settlementTestAdvice(b.TotalSatang)
				advice.WHT = tc.history
				return advice, nil
			}}
			var draft Draft
			if err := service.draftFromBill(context.Background(), &draft, got, facts); err != nil {
				t.Fatal(err)
			}
			if booked != tc.want || draft.WHT.Note != tc.note || observedSatang(draft.WHT.AmountSatang) != 1200 {
				t.Fatalf("booked=%d state=%s/%s WHT=%+v", booked, draft.State, draft.Reason, draft.WHT)
			}
		})
	}
}

func TestAbbreviatedPurchaseInvoiceDoesNotClaimVAT(t *testing.T) {
	page := amountPage(map[string]string{"document_type": "ใบเสร็จรับเงิน/ใบกำกับภาษีอย่างย่อ", "vat": "7.00", "total": "107.00"})
	bill, facts, err := readBillFromPages("group", 1, func(int) (ExtractedPage, error) { return page, nil })
	if err != nil {
		t.Fatal(err)
	}
	for direction, want := range map[string]int64{"purchase": 0, "sale": 700} {
		var booked int64
		service := DraftService{Advise: func(_ context.Context, _ string, b shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			booked = observedSatang(b.VATSatang)
			advice := settlementTestAdvice(b.TotalSatang)
			advice.Direction = direction
			return advice, nil
		}}
		var draft Draft
		if err := service.draftFromBill(context.Background(), &draft, bill, facts); err != nil {
			t.Fatal(err)
		}
		if booked != want || (draft.VAT.State == TaxNotApplicable) != (direction == "purchase") {
			t.Fatalf("%s: booked VAT %d, review %+v", direction, booked, draft.VAT)
		}
	}
}

func TestUnsettledBillStillIdentifiesTheParty(t *testing.T) {
	page := amountPage(map[string]string{"seller_name": "ผู้ขาย", "subtotal": "1,000.00", "vat": "50.00", "total": "1,200.00", "document_number": "B-1", "document_date": "2026-10-14"})
	bill, facts, err := readBillFromPages("group", 1, func(int) (ExtractedPage, error) { return page, nil })
	if err != nil {
		t.Fatal(err)
	}
	service := DraftService{Advise: func(_ context.Context, _ string, b shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		advice := settlementTestAdvice(b.TotalSatang)
		advice.Direction, advice.PartyCode = "purchase", "C1"
		return advice, nil
	}}
	var draft Draft
	if err := service.draftFromBill(context.Background(), &draft, bill, facts); err != nil {
		t.Fatal(err)
	}
	if draft.State != DraftInformation || draft.Advice.Direction != "purchase" || draft.Advice.PartyCode != "C1" || draft.CounterpartyName != "ผู้ขาย" || len(draft.Advice.Lines) != 0 {
		t.Fatalf("known header facts were lost: %+v", draft)
	}
}
