package booking

import "testing"

func TestWithholdingComparisonUsesCertificateNumberAndExactAmounts(t *testing.T) {
	amount, base := int64(3000), int64(100000)
	legacyAmount := 30.0
	conflictingTotal := 31.0
	draft := Draft{Number: " WH-๐๑ ", WHT: TaxReview{AmountSatang: &amount, BaseSatang: &base}}
	tax := LedgerWHT{Number: "WH-01", Details: []LedgerWHTLine{{Base: 700, Amount: 21}, {Base: 300, Amount: 9}}}
	for _, test := range []struct {
		name   string
		draft  Draft
		taxes  []LedgerWHT
		status string
		field  string
		value  string
	}{
		{"same number and satang", draft, []LedgerWHT{{Number: "WH-02"}, tax}, "consistent", "withheld", "match"},
		{"duplicate certificate number", draft, []LedgerWHT{tax, tax}, "ambiguous", "withheld", "missing"},
		{"no recorded tax", draft, nil, "unrecorded", "certificate_number", "missing"},
		{"same amount other certificate", draft, []LedgerWHT{{Number: "WH-02", Details: tax.Details}}, "needs_review", "certificate_number", "different"},
		{"amount off by a satang", draft, []LedgerWHT{{Number: "WH-01", Details: []LedgerWHTLine{{Base: 1000, Amount: 30.01}}}}, "needs_review", "withheld", "different"},
		{"do not fill missing certificate data", Draft{Number: "WH-01"}, []LedgerWHT{tax}, "needs_review", "withheld", "missing"},
		{"do not treat missing detail as zero", draft, []LedgerWHT{{Number: "WH-01", Details: []LedgerWHTLine{{Base: 1000, Amount: 30}, {Base: 10}}}}, "needs_review", "withheld", "missing"},
		{"keep a legacy header amount without inferring the base", draft, []LedgerWHT{{Number: "WH-01", LegacyAmount: &legacyAmount}}, "needs_review", "withheld", "match"},
		{"conflicting header amount", draft, []LedgerWHT{{Number: "WH-01", Details: tax.Details, LegacyAmount: &conflictingTotal}}, "needs_review", "withheld", "missing"},
		{"foreign currency", Draft{Number: "WH-01", Currency: "USD", WHT: draft.WHT}, []LedgerWHT{tax}, "currency_review", "withheld", "missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := compareWithholding(test.draft, test.taxes)
			if got.Status != test.status || got.Fields[test.field] != test.value {
				t.Fatalf("comparison = %+v", got)
			}
		})
	}
}
