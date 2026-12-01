package booking

import (
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
)

type PaymentEvidence struct {
	Reference     string `bson:"reference,omitempty" json:"reference,omitempty"`
	InvoiceNumber string `bson:"invoice_number,omitempty" json:"invoice_number,omitempty"`
	Date          string `bson:"date,omitempty" json:"date,omitempty"`
	Amount        *int64 `bson:"amount,omitempty" json:"amount_satang,omitempty"`
	Conflicting   bool   `bson:"conflicting,omitempty" json:"-"`
}

func (p *PaymentEvidence) observe(fields map[string]Observed) {
	for name, target := range map[string]*string{"payment_reference": &p.Reference, "payment_invoice_number": &p.InvoiceNumber} {
		if field := fields[name]; field.State == ObservationFound {
			value := strings.TrimSpace(field.Text)
			if *target == "" {
				*target = value
			} else if documentNumberKey(*target) != documentNumberKey(value) {
				p.Conflicting = true
			}
		}
	}
	if field := fields["paid_amount"]; field.State == ObservationFound {
		amount, ok := parseSatang(field.Text)
		if ok && p.Amount == nil {
			p.Amount = &amount
		} else if ok && *p.Amount != amount {
			p.Conflicting = true
		}
	}
}

type paymentJournalMatch struct {
	ID     string `json:"journal_id"`
	Number string `json:"docno"`
}

type paymentCheck struct {
	Status   string               `json:"status"`
	Currency string               `json:"currency,omitempty"`
	Document *PaymentEvidence     `json:"document,omitempty"`
	Match    *paymentJournalMatch `json:"match,omitempty"`
}

func (h Handlers) paymentCheck(c *gin.Context) {
	selected, ok := h.prepareLinkedDocument(c)
	if !ok {
		return
	}
	if relatedAction(selected.draft.DocumentType) != reviewPaymentEvidence {
		writeError(c, ErrRelatedActionRequired)
		return
	}
	ctx := c.Request.Context()
	original, err := h.verifiedLinkedLedger(ctx, selected, h.OriginalPayment)
	if err != nil {
		writeError(c, err)
		return
	}
	result := comparePayment(selected.draft, original, nil)
	if result.Status == "payment_not_matched" {
		rows, err := h.PaymentJournals(ctx, selected.job.Source.ShopID, original.ID, result.Document.Reference, result.Document.Date)
		if err != nil {
			writeError(c, err)
			return
		}
		result = comparePayment(selected.draft, original, rows)
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, result)
}

func comparePayment(draft Draft, original LedgerJournal, candidates []LedgerJournal) paymentCheck {
	facts := draft.Payment
	result := paymentCheck{Status: "missing_payment_facts", Document: facts}
	if !localBillCurrency(draft.Currency) {
		result.Status, result.Currency = "currency_review", draft.Currency
		return result
	}
	if facts == nil {
		return result
	}
	if facts.Conflicting {
		result.Status = "conflicting_payment_facts"
		return result
	}
	if !validPaymentReference(facts.Reference) || facts.Date == "" || facts.Amount == nil || *facts.Amount <= 0 {
		return result
	}
	if !validPaymentReference(facts.InvoiceNumber) {
		result.Status = "invoice_reference_missing"
		return result
	}
	if !matchesInvoiceReference(original, facts.InvoiceNumber) {
		result.Status = "different_invoice"
		return result
	}
	party := settlementParty(original)
	if party == "" || original.DocDate.IsZero() || ledgerDay(original.DocDate).Format(time.DateOnly) > facts.Date {
		result.Status = "original_needs_review"
		return result
	}
	switch len(candidates) {
	case 0:
		result.Status = "payment_not_matched"
	case 1:
		result.Status = "payment_facts_differ"
		candidate := candidates[0]
		ref := documentNumberKey(facts.Reference)
		if candidate.ID != "" && candidate.ID != original.ID && candidate.DocNo != "" &&
			(documentNumberKey(candidate.DocNo) == ref || documentNumberKey(candidate.ExternalRef) == ref) &&
			candidate.PartyType == original.PartyType && settlementParty(candidate) == party &&
			ledgerDay(candidate.DocDate).Format(time.DateOnly) == facts.Date &&
			journalMatchesPaidTotal(candidate.Lines, *facts.Amount) {
			result.Status = "matched_journal"
			result.Match = &paymentJournalMatch{ID: candidate.ID, Number: candidate.DocNo}
		}
	default:
		result.Status = "ambiguous_payment"
	}
	return result
}

func validPaymentReference(value string) bool {
	return len(value) <= 128 && documentNumberKey(value) != "" && strings.IndexFunc(value, unicode.IsControl) < 0
}

func matchesInvoiceReference(original LedgerJournal, value string) bool {
	key := documentNumberKey(value)
	if documentNumberKey(original.DocNo) == key || documentNumberKey(original.ExternalRef) == key {
		return true
	}
	for _, row := range original.VAT {
		if documentNumberKey(row.Number) == key {
			return true
		}
	}
	return false
}

func settlementParty(row LedgerJournal) string {
	switch row.PartyType {
	case 0:
		return strings.TrimSpace(row.Debtor.Code)
	case 1:
		return strings.TrimSpace(row.Creditor.Code)
	}
	return ""
}

func journalMatchesPaidTotal(lines []LedgerLine, amount int64) bool {
	var debit, credit int64
	for _, line := range lines {
		d, validDebit := ledgerSatang(line.Debit)
		c, validCredit := ledgerSatang(line.Credit)
		if !validDebit || !validCredit || (d > 0 && c > 0) || d > amount-debit || c > amount-credit {
			return false
		}
		debit += d
		credit += c
	}
	return debit == amount && credit == amount
}
