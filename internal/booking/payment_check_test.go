package booking

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
)

func TestPaymentEvidenceUsesPrintedSettlementFields(t *testing.T) {
	page := fixtureExtractedPage()
	page.Fields["payment_reference"] = Observed{State: ObservationFound, Text: "TRX-๑๒๓"}
	page.Fields["payment_invoice_number"] = Observed{State: ObservationFound, Text: "INV-17"}
	page.Fields["paid_amount"] = Observed{State: ObservationFound, Text: "๑,๐๔๐.๐๐"}
	result := PaymentEvidence{Date: "2026-11-30"}
	result.observe(page.Fields)
	if result.Reference != "TRX-๑๒๓" || result.InvoiceNumber != "INV-17" || result.Amount == nil || *result.Amount != 104000 || result.Conflicting {
		t.Fatalf("missing explicitly printed payment facts: %+v", result)
	}
	if slices.Contains(pageSchema().Properties["fields"].Required, "payment_reference") || pageSchema().Properties["fields"].Properties["payment_reference"] == nil {
		t.Fatal("payment fields must be defined and optional for ordinary invoices")
	}
	page.Fields["paid_amount"] = Observed{State: ObservationFound, Text: "1070.00"}
	result.observe(page.Fields)
	if !result.Conflicting {
		t.Fatal("conflicting paid amounts must require review")
	}
}

func TestPaymentEvidenceOnlySuggestsAnExistingJournalWithMatchingFacts(t *testing.T) {
	amount := int64(104000)
	facts := PaymentEvidence{Date: "2026-11-30", Reference: "TRX-๑๒๓", InvoiceNumber: "INV-17", Amount: &amount}
	journal := LedgerJournal{ID: "invoice", DocNo: "PV-17", ExternalRef: "INV-17", PartyType: 1, Creditor: LedgerParty{Code: "V17"},
		DocDate: time.Date(2026, 11, 25, 17, 0, 0, 0, time.UTC)}
	payment := LedgerJournal{ID: "payment", DocNo: "PV-18", ExternalRef: "TRX-123", PartyType: 1, Creditor: journal.Creditor,
		DocDate: time.Date(2026, 11, 29, 17, 0, 0, 0, time.UTC), Lines: []LedgerLine{{Code: "2110", Debit: 1040}, {Code: "1120", Credit: 1040}}}
	wrongParty, wrongAmount, wrongDate := payment, payment, payment
	wrongParty.Creditor = LedgerParty{Code: "OTHER"}
	wrongAmount.Lines = []LedgerLine{{Code: "2110", Debit: 1070}, {Code: "1120", Credit: 1070}}
	wrongDate.DocDate = journal.DocDate
	for _, tc := range []struct {
		name, status, currency string
		invoice                string
		payments               []LedgerJournal
	}{
		{"verified candidate", "matched_journal", "THB", "INV-17", []LedgerJournal{payment}},
		{"no reference found", "payment_not_matched", "THB", "INV-17", nil},
		{"different original invoice", "different_invoice", "THB", "INV-18", []LedgerJournal{payment}},
		{"unlinked bank slip", "invoice_reference_missing", "THB", "", []LedgerJournal{payment}},
		{"ambiguous reference", "ambiguous_payment", "THB", "INV-17", []LedgerJournal{payment, payment}},
		{"different creditor", "payment_facts_differ", "THB", "INV-17", []LedgerJournal{wrongParty}},
		{"different amount", "payment_facts_differ", "THB", "INV-17", []LedgerJournal{wrongAmount}},
		{"different day", "payment_facts_differ", "THB", "INV-17", []LedgerJournal{wrongDate}},
		{"foreign currency", "currency_review", "USD", "INV-17", []LedgerJournal{payment}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := facts
			input.InvoiceNumber = tc.invoice
			got := comparePayment(Draft{Currency: tc.currency, Payment: &input}, journal, tc.payments)
			if got.Status != tc.status || (got.Match != nil) != (tc.status == "matched_journal") {
				t.Fatalf("expected %s, got %+v", tc.status, got)
			}
			if got.Match != nil && got.Match.Number != "PV-18" {
				t.Fatalf("wrong journal surfaced: %+v", got.Match)
			}
		})
	}
}

func TestPaymentJournalLookupUsesShopReferenceAndAccountingDay(t *testing.T) {
	s, ctx := testStore(t)
	ledger := s.jobs.Database().Collection("payment_test_ledger")
	at := time.Date(2026, 11, 29, 17, 0, 0, 0, time.UTC)
	seed := func(ctx context.Context, shop, id, ref string, date time.Time, deleted time.Time) {
		t.Helper()
		row := bson.M{"shopid": shop, "guidfixed": id, "docno": "DOC-" + id, "exdocrefno": ref, "docdate": date}
		if !deleted.IsZero() {
			row["deletedat"] = deleted
		}
		if _, err := ledger.InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	seed(ctx, "shop-a", "existing", "TRX-123", at, time.Time{})
	seed(ctx, "shop-a", "original", "TRX-123", at, time.Time{})
	seed(ctx, "shop-b", "other-shop", "TRX-123", at, time.Time{})
	seed(ctx, "shop-a", "different-day", "TRX-123", at.Add(-time.Minute), time.Time{})
	seed(ctx, "shop-a", "different-ref", "TRX-1234", at, time.Time{})
	seed(ctx, "shop-a", "removed", "TRX-123", at, at)
	rows, err := NewJournalReader(ledger).FindPaymentJournals(ctx, "shop-a", "original", "TRX-๑๒๓", "2026-11-30")
	if err != nil || len(rows) != 1 || rows[0].ID != "existing" {
		t.Fatalf("ledger lookup used an out-of-scope or approximate match: %+v %v", rows, err)
	}
}
