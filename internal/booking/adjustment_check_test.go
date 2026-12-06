package booking

import (
	"encoding/json"
	"testing"
)

func TestAdjustmentFactsAreOptionalAndExact(t *testing.T) {
	page := fixtureExtractedPage()
	encode := func() []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{"fields": page.Fields})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if _, err := decodePage(encode()); err != nil {
		t.Fatalf("ordinary bill must not require adjustment fields: %v", err)
	}
	page.Fields["original_invoice_number"] = Observed{State: ObservationFound, Text: "INV-123"}
	page.Fields["adjustment_base"] = Observed{State: ObservationFound, Text: "๒๐๐.๐๐"}
	if decoded, err := decodePage(encode()); err != nil || decoded.Fields["original_invoice_number"].Text != "INV-123" {
		t.Fatalf("adjustment fields were rejected: %v", err)
	}
	page.Fields["suggested_account"] = Observed{State: ObservationFound, Text: "400"}
	if _, err := decodePage(encode()); err == nil {
		t.Fatal("unrequested fields were accepted")
	}
}

func TestAdjustmentEstimatesOnlyTheVerifiedDifference(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	credit := AdjustmentEvidence{InvoiceNumber: "INV-๑๒๓", OriginalBase: n(100000), CorrectedBase: n(80000),
		BaseDifference: n(-20000), VATDifference: n(-1400), TotalDifference: n(-21400)}
	debit := AdjustmentEvidence{InvoiceNumber: "INV-123", OriginalBase: n(100000), CorrectedBase: n(120000),
		BaseDifference: n(20000), VATDifference: n(1400), TotalDifference: n(21400)}
	vat := LedgerVAT{Number: "INV-123", Base: 1000, Rate: 7, Amount: 70}
	wrongVAT := credit
	wrongVAT.VATDifference, wrongVAT.TotalDifference = n(-4000), n(-24000)
	zeroVAT := credit
	zeroVAT.VATDifference, zeroVAT.TotalDifference = n(0), n(-20000)
	rounded := credit
	rounded.VATDifference, rounded.TotalDifference = n(-1399), n(-21399)
	noRate := LedgerVAT{Number: "INV-123", Base: 1000, Amount: 70}
	zeroRate := LedgerVAT{Number: "INV-123", Base: 1000}
	for _, test := range []struct {
		name, kind, currency string
		evidence             AdjustmentEvidence
		rows                 []LedgerVAT
		status               string
	}{
		{"signed credit", "ใบลดหนี้", "", credit, []LedgerVAT{vat}, "consistent"},
		{"debit", "ใบเพิ่มหนี้", "THB", debit, []LedgerVAT{vat}, "consistent"},
		{"balanced numbers at wrong VAT rate", "ใบลดหนี้", "THB", wrongVAT, []LedgerVAT{vat}, "amount_conflict"},
		{"zero VAT on taxed original", "ใบลดหนี้", "THB", zeroVAT, []LedgerVAT{vat}, "amount_conflict"},
		{"zero-rated original", "ใบลดหนี้", "THB", zeroVAT, []LedgerVAT{zeroRate}, "consistent"},
		{"one satang from separate rounding", "ใบลดหนี้", "THB", rounded, []LedgerVAT{vat}, "consistent"},
		{"original VAT rate unavailable", "ใบลดหนี้", "THB", credit, []LedgerVAT{noRate}, "amount_conflict"},
		{"wrong adjustment direction", "ใบเพิ่มหนี้", "THB", credit, []LedgerVAT{vat}, "amount_conflict"},
		{"do not fall back to original GL amount", "ใบลดหนี้", "THB", AdjustmentEvidence{}, []LedgerVAT{vat}, "missing_source"},
		{"invoice number differs", "ใบลดหนี้", "THB", credit, []LedgerVAT{{Number: "INV-1234", Base: 1000}}, "invoice_not_found"},
		{"duplicate invoice row", "ใบลดหนี้", "THB", credit, []LedgerVAT{vat, vat}, "ambiguous_invoice"},
		{"original base differs", "ใบลดหนี้", "THB", credit, []LedgerVAT{{Number: "INV-123", Base: 1001}}, "original_base_mismatch"},
		{"original has exempt amounts", "ใบลดหนี้", "THB", credit, []LedgerVAT{{Number: "INV-123", Base: 1000, Exempt: 200}}, "mixed_original_base"},
		{"currency", "ใบลดหนี้", "USD", credit, []LedgerVAT{vat}, "currency_review"},
	} {
		t.Run(test.name, func(t *testing.T) {
			draft := Draft{DocumentType: test.kind, Currency: test.currency, TotalSatang: 107000, Adjustment: &test.evidence}
			got := compareAdjustment(draft, test.rows)
			if got.Status != test.status {
				t.Fatalf("expected %s, got %+v", test.status, got)
			}
			if test.status == "consistent" {
				if got.Amounts == nil || got.Amounts.Base != 20000 || got.Amounts.VAT != absoluteAdjustment(*test.evidence.VATDifference) ||
					got.Amounts.Total != 20000+got.Amounts.VAT {
					t.Fatalf("wrong adjustment amounts: %+v", got.Amounts)
				}
			} else if got.Amounts != nil {
				t.Fatalf("unverified adjustment amounts were published: %+v", got.Amounts)
			}
		})
	}
	credit.TotalDifference = n(-21401)
	if got := compareAdjustment(Draft{DocumentType: "ใบลดหนี้", Adjustment: &credit}, []LedgerVAT{vat}); got.Status != "amount_conflict" || got.Amounts != nil {
		t.Fatalf("unexpected one-satang discrepancy result: %+v", got)
	}
}
