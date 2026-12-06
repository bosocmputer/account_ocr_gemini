package booking

import (
	"math"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

type AdjustmentEvidence struct {
	InvoiceNumber   string `bson:"invoice_number,omitempty" json:"invoice_number,omitempty"`
	OriginalBase    *int64 `bson:"original_base,omitempty" json:"original_base_satang,omitempty"`
	CorrectedBase   *int64 `bson:"corrected_base,omitempty" json:"corrected_base_satang,omitempty"`
	BaseDifference  *int64 `bson:"base_difference,omitempty" json:"base_difference_satang,omitempty"`
	VATDifference   *int64 `bson:"vat_difference,omitempty" json:"vat_difference_satang,omitempty"`
	TotalDifference *int64 `bson:"total_difference,omitempty" json:"total_difference_satang,omitempty"`
	Conflicting     bool   `bson:"conflicting,omitempty" json:"-"`
}

func (a *AdjustmentEvidence) observe(fields map[string]Observed) {
	if invoice := fields["original_invoice_number"]; invoice.State == ObservationFound {
		value := strings.TrimSpace(invoice.Text)
		if a.InvoiceNumber == "" {
			a.InvoiceNumber = value
		} else if documentNumberKey(a.InvoiceNumber) != documentNumberKey(value) {
			a.Conflicting = true
		}
	}
	for _, field := range []struct {
		name  string
		value **int64
	}{
		{"original_taxable_base", &a.OriginalBase}, {"corrected_taxable_base", &a.CorrectedBase},
		{"adjustment_base", &a.BaseDifference}, {"adjustment_vat", &a.VATDifference}, {"adjustment_total", &a.TotalDifference},
	} {
		observed := fields[field.name]
		if observed.State != ObservationFound {
			continue
		}
		amount, ok := parseSatang(strings.ReplaceAll(observed.Text, "−", "-"))
		if !ok {
			continue
		}
		if *field.value == nil {
			*field.value = &amount
		} else if **field.value != amount {
			a.Conflicting = true
		}
	}
}

type adjustmentAmounts struct {
	Base  int64 `json:"base_satang"`
	VAT   int64 `json:"vat_satang"`
	Total int64 `json:"total_satang"`
}

type adjustmentCheck struct {
	Status        string              `json:"status"`
	Direction     string              `json:"direction"`
	Currency      string              `json:"currency,omitempty"`
	Document      *AdjustmentEvidence `json:"document,omitempty"`
	LedgerInvoice string              `json:"ledger_invoice_number,omitempty"`
	LedgerBase    *int64              `json:"ledger_base_satang,omitempty"`
	Amounts       *adjustmentAmounts  `json:"amounts,omitempty"`
}

func isAdjustmentAction(action string) bool {
	return action == "review_credit_adjustment" || action == "review_debit_adjustment"
}

func (h Handlers) adjustmentCheck(c *gin.Context) {
	selected, ok := h.prepareLinkedDocument(c)
	if !ok {
		return
	}
	if !isAdjustmentAction(relatedAction(selected.draft.DocumentType)) {
		writeError(c, ErrRelatedActionRequired)
		return
	}
	ledger, err := h.verifiedLinkedLedger(c.Request.Context(), selected, h.OriginalAdjustment)
	if err != nil {
		writeError(c, err)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, compareAdjustment(selected.draft, ledger.VAT))
}

func compareAdjustment(draft Draft, rows []LedgerVAT) adjustmentCheck {
	credit := relatedAction(draft.DocumentType) == "review_credit_adjustment"
	result := adjustmentCheck{Status: "missing_source", Direction: "increase", Document: draft.Adjustment}
	if credit {
		result.Direction = "decrease"
	}
	if !localBillCurrency(draft.Currency) {
		result.Status, result.Currency = "currency_review", draft.Currency
		return result
	}
	facts := draft.Adjustment
	if facts == nil {
		return result
	}
	if facts.Conflicting {
		result.Status = "amount_conflict"
		return result
	}
	invoice := documentNumberKey(facts.InvoiceNumber)
	if invoice == "" || facts.OriginalBase == nil || facts.CorrectedBase == nil ||
		facts.BaseDifference == nil || facts.VATDifference == nil || facts.TotalDifference == nil {
		return result
	}
	var matched []LedgerVAT
	for _, row := range rows {
		if documentNumberKey(row.Number) == invoice {
			matched = append(matched, row)
		}
	}
	switch len(matched) {
	case 0:
		result.Status = "invoice_not_found"
		return result
	case 1:
		row := matched[0]
		result.LedgerInvoice = row.Number
		if base, ok := ledgerSatang(row.Base); ok && base > 0 {
			result.LedgerBase = &base
		}
		if row.Exempt != 0 {
			result.Status = "mixed_original_base"
			return result
		}
		if result.LedgerBase == nil || *result.LedgerBase != *facts.OriginalBase {
			result.Status = "original_base_mismatch"
			return result
		}
	default:
		result.Status = "ambiguous_invoice"
		return result
	}
	amounts, ok := verifiedAdjustmentAmounts(facts, credit)
	if !ok || !adjustmentVATMatchesOriginal(amounts, matched[0], *result.LedgerBase) {
		result.Status = "amount_conflict"
		return result
	}
	result.Status, result.Amounts = "consistent", &amounts
	return result
}

func adjustmentVATMatchesOriginal(amounts adjustmentAmounts, original LedgerVAT, originalBase int64) bool {
	rate := original.Rate
	if !(rate >= 0 && rate <= 100) {
		return false
	}
	originalVAT, ok := ledgerSatang(original.Amount)
	if !ok {
		return false
	}
	if rate == 0 {
		return originalVAT == 0 && amounts.VAT == 0
	}
	// A rounded difference can vary by one satang when the two bases were rounded separately.
	withinSatang := func(base, vat int64) bool {
		expected := int64(math.Round(float64(base) * (rate / 100)))
		difference := vat - expected
		return difference >= -1 && difference <= 1
	}
	return withinSatang(originalBase, originalVAT) && withinSatang(amounts.Base, amounts.VAT)
}

func verifiedAdjustmentAmounts(facts *AdjustmentEvidence, credit bool) (adjustmentAmounts, bool) {
	original, corrected := *facts.OriginalBase, *facts.CorrectedBase
	if original <= 0 || corrected < 0 {
		return adjustmentAmounts{}, false
	}
	expected := corrected - original
	amounts := adjustmentAmounts{Base: *facts.BaseDifference, VAT: *facts.VATDifference, Total: *facts.TotalDifference}
	if credit {
		expected = -expected
		amounts.Base = absoluteAdjustment(amounts.Base)
		amounts.VAT = absoluteAdjustment(amounts.VAT)
		amounts.Total = absoluteAdjustment(amounts.Total)
	}
	return amounts, expected > 0 && amounts.Base == expected && amounts.VAT >= 0 && amounts.Total == amounts.Base+amounts.VAT
}

func absoluteAdjustment(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}
