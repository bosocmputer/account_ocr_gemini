package booking

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

type withholdingValues struct {
	Number       string `json:"certificate_number,omitempty"`
	AmountSatang *int64 `json:"amount_satang,omitempty"`
	BaseSatang   *int64 `json:"base_satang,omitempty"`
	Currency     string `json:"currency,omitempty"`
}

type withholdingCheck struct {
	Status   string            `json:"status"`
	Document withholdingValues `json:"document"`
	Ledger   withholdingValues `json:"ledger"`
	Fields   map[string]string `json:"fields"`
}

func (h Handlers) withholdingCheck(c *gin.Context) {
	selected, ok := h.prepareLinkedDocument(c)
	if !ok {
		return
	}
	draft := selected.draft
	if relatedAction(draft.DocumentType) != reviewWithholdingEvidence {
		writeError(c, ErrRelatedActionRequired)
		return
	}
	ledger, err := h.verifiedLinkedLedger(c.Request.Context(), selected, h.OriginalWithholding)
	if err != nil {
		writeError(c, err)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, compareWithholding(draft, ledger.WHT))
}

func compareWithholding(draft Draft, rows []LedgerWHT) withholdingCheck {
	result := withholdingCheck{
		Status:   "needs_review",
		Document: withholdingValues{Number: draft.Number, AmountSatang: draft.WHT.AmountSatang, BaseSatang: draft.WHT.BaseSatang},
		Fields:   map[string]string{"certificate_number": "missing", "withheld": "missing", "base": "missing"},
	}
	if !localBillCurrency(draft.Currency) {
		result.Status, result.Document.Currency = "currency_review", draft.Currency
		return result
	}
	if len(rows) == 0 {
		result.Status = "unrecorded"
		return result
	}
	number := documentNumberKey(draft.Number)
	var candidates []LedgerWHT
	for _, row := range rows {
		if number != "" && documentNumberKey(row.Number) == number {
			candidates = append(candidates, row)
		}
	}
	if len(candidates) == 0 {
		candidates = rows
	}
	if len(candidates) != 1 {
		result.Status = "ambiguous"
		return result
	}
	row := candidates[0]
	result.Ledger = withholdingValues{
		Number:       row.Number,
		AmountSatang: sumWithholding(row.Details, func(detail LedgerWHTLine) float64 { return detail.Amount }),
		BaseSatang:   sumWithholding(row.Details, func(detail LedgerWHTLine) float64 { return detail.Base }),
	}
	if row.LegacyAmount != nil {
		if amount, valid := ledgerSatang(*row.LegacyAmount); valid && amount > 0 {
			if len(row.Details) == 0 {
				result.Ledger.AmountSatang = &amount
			} else if result.Ledger.AmountSatang != nil && *result.Ledger.AmountSatang != amount {
				result.Ledger.AmountSatang = nil
			}
		}
	}
	if recorded := documentNumberKey(row.Number); number != "" && recorded != "" {
		result.Fields["certificate_number"] = "different"
		if number == recorded {
			result.Fields["certificate_number"] = "match"
		}
	}
	result.Fields["withheld"] = compareWithholdingAmount(result.Document.AmountSatang, result.Ledger.AmountSatang)
	result.Fields["base"] = compareWithholdingAmount(result.Document.BaseSatang, result.Ledger.BaseSatang)
	if result.Fields["certificate_number"] == "match" && result.Fields["withheld"] == "match" && result.Fields["base"] == "match" {
		result.Status = "consistent"
	}
	return result
}

func documentNumberKey(number string) string {
	number = strings.TrimSpace(strings.ToUpper(thaiDigits(number)))
	if strings.Trim(number, "—–-") == "" {
		return ""
	}
	return number
}

func sumWithholding(details []LedgerWHTLine, value func(LedgerWHTLine) float64) *int64 {
	var total int64
	for _, detail := range details {
		amount, ok := ledgerSatang(value(detail))
		// Existing line shapes decode missing amounts as zero. Keep that
		// uncertainty instead of counting such rows as verified amounts.
		if !ok || amount == 0 || amount > maxExactSatang-total {
			return nil
		}
		total += amount
	}
	if total == 0 {
		return nil
	}
	return &total
}

func compareWithholdingAmount(evidence, ledger *int64) string {
	if evidence == nil || *evidence <= 0 || ledger == nil || *ledger <= 0 {
		return "missing"
	}
	if *evidence != *ledger {
		return "different"
	}
	return "match"
}
