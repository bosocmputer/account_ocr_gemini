package booking

import (
	"math"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

const (
	statutoryVATRate = 7.0

	// Notes tell the accountant why a tax needs attention.
	taxNoteRateCalculated     = "rate_calculated"
	taxNoteConfirmDeduction   = "confirm_deduction"
	taxNoteAbbreviatedInvoice = "abbreviated_invoice"
)

func withinSatang(a, b int64) bool {
	return a-b >= -1 && a-b <= 1
}

func percentSatang(amount int64, rate, of float64) int64 {
	return int64(math.Round(float64(amount) * rate / of))
}

// reconcileVAT settles which printed subtotal is the taxable base. Bills often
// print a pre-discount or VAT-inclusive subtotal and omit the rate. A value is
// only replaced when total, VAT and the statutory rate agree to the satang.
func reconcileVAT(bill *shopbrain.BookingBill, facts *billRead, subtotals []int64) {
	if bill.VATSatang == nil || *bill.VATSatang <= 0 || bill.TotalSatang <= *bill.VATSatang || !facts.totalReported ||
		facts.mixed || facts.unreadable || facts.vatUnclear || facts.vatRate.unclear ||
		facts.conflicts["total"] || facts.conflicts["vat"] || facts.conflicts["vat_taxable_base"] || facts.conflicts["vat_exempt_base"] {
		return
	}
	if facts.vatRate.value != nil && *facts.vatRate.value != statutoryVATRate {
		return
	}
	vat, exempt := *bill.VATSatang, observedSatang(facts.vatExempt)
	atRate := func(base int64) bool {
		return base > 0 && withinSatang(percentSatang(base, statutoryVATRate, 100), vat)
	}

	// The printed total may already be net of withholding: base + VAT - WHT.
	if wht := observedSatang(bill.WHTSatang); wht > 0 && !facts.withholdingUnclear && !facts.conflicts["withholding"] &&
		(facts.netPayable == nil || withinSatang(*facts.netPayable, bill.TotalSatang)) {
		for _, base := range subtotals {
			if atRate(base) && wht < base && withinSatang(base+vat+exempt-wht, bill.TotalSatang) {
				net := bill.TotalSatang
				facts.netPayable, facts.totalWasNet = &net, true
				bill.TotalSatang = base + vat + exempt
				break
			}
		}
	}

	base := bill.TotalSatang - vat - exempt
	if !atRate(base) {
		return
	}
	if facts.vatBase != nil && !withinSatang(*facts.vatBase, base) {
		return
	}
	subtotal := base + exempt
	facts.vatBase, bill.SubtotalSatang = &base, &subtotal
	delete(facts.conflicts, "subtotal")
	if facts.vatRate.value == nil {
		rate := statutoryVATRate
		facts.vatRate.value, facts.vatRateCalculated = &rate, true
	}
}

// withholdingDeducted reports printed proof that the payer kept the tax back.
// A service bill can print the amount only as a reminder, with nothing deducted.
func (r billRead) withholdingDeducted(bill shopbrain.BookingBill) bool {
	wht := observedSatang(bill.WHTSatang)
	switch {
	case wht <= 0:
		return false
	case isPaymentVoucher(bill.DocumentType) || r.totalWasNet:
		return true
	case r.netPayable != nil:
		return !withinSatang(*r.netPayable, bill.TotalSatang)
	default:
		return taxMatches(TaxReview{AmountSatang: bill.WHTSatang, BaseSatang: r.whtBase}, r.whtRate.rate(0))
	}
}
