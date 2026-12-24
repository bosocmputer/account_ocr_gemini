package shopbrain

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestBookingChartLoadsAccountCategoriesFromMongo(t *testing.T) {
	uri := os.Getenv("SHOPBRAIN_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("SHOPBRAIN_TEST_MONGO_URI not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store := NewMongoFeedback(uri, "shopbrain_test_"+primitive.NewObjectID().Hex())
	db, err := store.database(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Drop(context.Background()) })
	collection := db.Collection("chartofaccounts")
	if _, err := collection.InsertMany(ctx, []any{
		bson.M{"shopid": "shop-a", "accountcode": "cash", "accountname": "เงินสดในมือ", "accountcategory": 1},
		bson.M{"shopid": "shop-a", "accountcode": "supplies", "accountname": "วัสดุสำนักงาน", "accountcategory": 5},
		bson.M{"shopid": "shop-b", "accountcode": "foreign", "accountname": "วัสดุสำนักงาน", "accountcategory": 5},
	}); err != nil {
		t.Fatal(err)
	}
	accounts, err := loadBookingAccounts(ctx, collection, shopFilter("shop-a"))
	if err != nil || len(accounts) != 2 {
		t.Fatalf("load shop chart: %+v %v", accounts, err)
	}
	if !slices.ContainsFunc(accounts, func(a Account) bool { return a.Code == "supplies" && a.Category == 5 }) {
		t.Fatalf("posting chart dropped account category: %+v", accounts)
	}
}

func TestBookingCandidatesKeepOperatingExpensesAmongCashAndTaxAccounts(t *testing.T) {
	main := true
	accounts := []Account{
		{Code: "cash", Name: "เงินสดในมือ", Category: 1},
		{Code: "payables", Name: "เจ้าหนี้การค้า", Category: 2},
		{Code: "tax-payable", Name: "ภาษีหัก ณ ที่จ่ายค้างจ่าย", Category: 2},
	}
	for i := range 35 {
		accounts = append(accounts, Account{Code: fmt.Sprintf("bank-%d", i), Name: "เงินฝากธนาคาร", Category: 1})
	}
	for i := range 15 {
		accounts = append(accounts, Account{Code: fmt.Sprintf("expense-%d", i), Name: "ค่าเดินทาง", Category: 5})
	}
	accounts = append(accounts,
		Account{Code: "supplies", Name: "ค่าวัสดุสิ้นเปลืองสำนักงาน", Category: 5},
		Account{Code: "services", Name: "ค่าบริการอื่น", Category: 5},
		Account{Code: "input-vat", Name: "ภาษีซื้อ", Category: 1},
		Account{Code: "header", Name: "กระดาษ", Category: 5, IsMain: &main},
	)
	wht, vat := int64(6000), int64(7000)
	for _, tc := range []struct {
		desc, want string
	}{{"กระดาษ A4 10 รีม", "supplies"}, {"อุปกรณ์สำนักงาน", "supplies"}, {"ค่าบริการจัดเอกสาร", "services"}} {
		got := BookingChartCandidates(accounts, BookingBill{Description: tc.desc, WHTSatang: &wht, VATSatang: &vat}, "purchase")
		contains := func(code string) bool {
			return slices.ContainsFunc(got, func(row CodeName) bool { return row.Code == code })
		}
		if len(got) != 30 || !contains(tc.want) || !contains("cash") || !contains("payables") || !contains("tax-payable") ||
			!slices.ContainsFunc(got, func(row CodeName) bool { return row.Code == "input-vat" && row.Category == 1 }) || contains("header") {
			t.Fatalf("unbalanced shortlist for %q: %+v", tc.desc, got)
		}
	}
}

func bookingBillFixture() BookingBill {
	vat := int64(700)
	return BookingBill{
		Date: "2026-01-12", SellerTaxID: "0105500000001", BuyerName: "ร้านทดสอบ",
		Description: "ซื้อของ", TotalSatang: 10700, VATSatang: &vat,
	}
}

func TestBookingHistoryUsesOriginalDateAndSkipsIncompleteEntries(t *testing.T) {
	m, _, images := fixture()
	m.Templates = append(m.Templates, Template{DocCode: "AQ-", Description: "ใบสำคัญจ่าย"})
	payee := creditor("C1", "0105500000001")
	incomplete := purchase("empty-september", 30, payee, "51212", 100)
	incomplete.DocumentRef = "empty-source"
	incomplete.DocDate = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	incomplete.OriginalDate = time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	incomplete.Details = nil
	incomplete.DocFormat = ""
	complete := purchase("september", 30, payee, "51212", 100)
	complete.DocumentRef, complete.DocDate, complete.OriginalDate = "september-source", incomplete.DocDate, incomplete.OriginalDate
	complete.DocFormat = ""
	future := purchase("november", 30, payee, "53000", 100)
	future.DocumentRef, future.DocDate = "november-source", incomplete.DocDate
	future.OriginalDate = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	future.DocFormat = ""
	otherPayee := future
	otherPayee.GuidFixed, otherPayee.DocumentRef, otherPayee.Creditor = "other-payee", "other-source", creditor("C2", "0105500000002")
	missingLines := future
	missingLines.GuidFixed, missingLines.DocumentRef, missingLines.Details = "empty-november", "empty-november-source", nil
	otherFormat := complete
	otherFormat.GuidFixed, otherFormat.DocFormat = "different-format", "OTHER"
	bill := bookingBillFixture()
	bill.Date, bill.GroupID, bill.DocumentType = "2026-10-31", "october-source", "ใบสำคัญจ่าย"
	opts := mechanicsOptions(day(10))
	withoutExample := Build(m, []Journal{incomplete, otherFormat, otherPayee, missingLines}, images, 0, opts).AdviseBooking(bill, nil)
	if withoutExample.Source != BookingNoHistory || withoutExample.HistoryStatus != "incomplete_example" || len(withoutExample.Refs) != 0 {
		t.Fatalf("incomplete entries or another payee became eligible: %+v", withoutExample)
	}
	onlyLater := Build(m, []Journal{incomplete, future, otherFormat, otherPayee, missingLines}, images, 0, opts).AdviseBooking(bill, nil)
	if onlyLater.Source != BookingHistory || len(onlyLater.Refs) != 1 || onlyLater.Refs[0].ID != future.GuidFixed || len(onlyLater.Warnings) == 0 ||
		len(onlyLater.LaterComparisons) != 0 {
		t.Fatalf("a bill keyed out of order should use the same payee's later entry and say so: %+v", onlyLater)
	}
	got := Build(m, []Journal{complete, incomplete, future, otherFormat}, images, 0, opts).AdviseBooking(bill, nil)
	if got.Source != BookingHistory || len(got.Refs) != 1 || got.Refs[0].ID != complete.GuidFixed ||
		got.Refs[0].Date != "2026-12-09" || got.Refs[0].DocumentDate != "2026-09-30" {
		t.Fatalf("original bill date did not establish the September reference: %+v", got)
	}
}

func TestBookingAdviceAppliesDatedStoreRuleFirst(t *testing.T) {
	b := build(t)
	bill := bookingBillFixture()
	rule := KnowledgeItem{ID: "rule-a", Active: true, Kind: "rule", Revision: 3, Data: KnowledgeData{
		PartyTaxID: bill.SellerTaxID, BillType: "purchase", EffectiveDate: "2026-01-10",
		Lines: []KnowledgeLine{{AccountCode: "53000", Side: "D"}, {AccountCode: "11541", Side: "D", Basis: "vat"}, {AccountCode: "11111", Side: "C"}},
	}}
	advice := b.AdviseBooking(bill, []KnowledgeItem{rule})
	if advice.Source != BookingRule || advice.Direction != "purchase" || len(advice.Rules) != 1 ||
		advice.Rules[0].ID != rule.ID || advice.Rules[0].Revision != 3 || len(advice.Lines) != 3 ||
		advice.Lines[0].Code != "53000" || advice.Lines[0].AmountSatang != 10000 ||
		advice.Lines[1].AmountSatang != 700 {
		t.Fatalf("rule must override history and retain its revision: %+v", advice)
	}
	bill.Date = "2026-01-09"
	if got := b.AdviseBooking(bill, []KnowledgeItem{rule}); got.Source != BookingHistory || len(got.Refs) != 3 {
		t.Fatalf("future rule applied, or dated historical entries missing: %+v", got)
	}
}

func TestBookingAdviceUsesComparableHistoryAndDatedRemap(t *testing.T) {
	m, journals, images := fixture()
	c1 := creditor("C1", "0105500000001")
	var conflicting Journal = purchase("other-format", 4, c1, "53000", 100)
	conflicting.DocFormat = "OJ"
	conflicting.AccountDescription = "ซื้อเครื่องมือช่าง"
	journals = append(journals, conflicting)
	b := Build(m, journals, images, 0, mechanicsOptions(day(10)))
	bill := bookingBillFixture()
	bill.Description = journals[0].AccountDescription
	remap := KnowledgeItem{ID: "remap", Kind: "remap", Active: true, Revision: 2, Data: KnowledgeData{
		EffectiveDate: "2026-01-11", FromAccount: "51212", ToAccount: "99999",
	}}
	got := b.AdviseBooking(bill, []KnowledgeItem{remap})
	if got.Source != BookingHistory || len(got.Refs) != 3 || len(got.Rules) != 1 || !hasBookingAccount(got.Lines, "99999", 10000) {
		t.Fatalf("historical match and dated remap not preferred: %+v", got)
	}
	bill.Date = "2026-01-09"
	got = b.AdviseBooking(bill, []KnowledgeItem{remap})
	if len(got.Rules) != 0 || !hasBookingAccount(got.Lines, "51212", 10000) {
		t.Fatalf("remap used before effective date: %+v", got)
	}
}

func TestBookingAdviceAppliesRemapAfterTheLegacyAccountIsRemoved(t *testing.T) {
	m, journals, images := fixture()
	m.Accounts = append(m.Accounts[:2], m.Accounts[3:]...)
	b := Build(m, journals, images, 0, mechanicsOptions(day(10)))
	bill := bookingBillFixture()
	remap := KnowledgeItem{ID: "replacement", Kind: "remap", Active: true, Revision: 4, Data: KnowledgeData{
		EffectiveDate: "2026-01-11", FromAccount: "51212", ToAccount: "99999",
	}}
	got := b.AdviseBooking(bill, []KnowledgeItem{remap})
	if got.Source != BookingHistory || !hasBookingAccount(got.Lines, "99999", 10000) || len(got.Refs) == 0 || len(got.Rules) != 1 || got.Rules[0].Revision != 4 {
		t.Fatalf("the historical account must be remapped after removal: %+v", got)
	}
	remap.Data.ToAccount = "new-account-not-in-snapshot"
	got = b.AdviseBooking(bill, []KnowledgeItem{remap})
	if !hasBookingAccount(got.Lines, remap.Data.ToAccount, 10000) || hasBookingAccount(got.Lines, "51212", 10000) {
		t.Fatalf("preserve the dated destination code for verification against the current chart: %+v", got)
	}
}

func TestBookingAdviceReturnsBothWaysWhenPaymentHistoryConflicts(t *testing.T) {
	m, journals, images := fixture()
	m.Accounts = append(m.Accounts, Account{Code: "21000", Name: "เจ้าหนี้การค้า"})
	for i := 0; i < 3; i++ {
		journals[i].AccountDescription = "ซื้ออะไหล่ ชำระแล้ว"
	}
	credit := purchase("credit", 5, creditor("C1", "0105500000001"), "51212", 100)
	credit.Details[2].AccountCode = "21000"
	credit.AccountDescription = "ซื้ออะไหล่ ค้างชำระ"
	journals = append(journals, credit)
	b := Build(m, journals, images, 0, mechanicsOptions(day(10)))
	bill := bookingBillFixture()
	bill.Description = "ซื้ออะไหล่"
	got := b.AdviseBooking(bill, nil)
	if got.Source != BookingConflict || len(got.Options) != 2 || len(got.Lines) != 0 || got.Question == "" {
		t.Fatalf("conflicting history should ask a question: %+v", got)
	}
	bill.Payment = "ค้างชำระ"
	got = b.AdviseBooking(bill, nil)
	if got.Source != BookingHistory || !hasBookingAccount(got.Lines, "21000", 10700) {
		t.Fatalf("printed settlement failed to disambiguate history: %+v", got)
	}
}

func TestBookingTreatsDuplicateCashCodesAsOneWay(t *testing.T) {
	m, _, images := fixture()
	m.Accounts = append(m.Accounts, Account{Code: "11110", Name: "เงินสดในมือ", Category: 1}, Account{Code: "11119", Name: "เงินสดในมือ", Category: 1})
	payee := creditor("C1", "0105500000001")
	entryWith := func(id, account, cash string, d int) Journal {
		j := purchase(id, d, payee, account, 100)
		j.Details[2].AccountCode = cash
		return j
	}
	bill := bookingBillFixture()
	same := []Journal{entryWith("a", "51212", "11110", 3), entryWith("b", "51212", "11110", 4), entryWith("c", "51212", "11119", 5)}
	got := Build(m, same, images, 0, mechanicsOptions(day(10))).AdviseBooking(bill, nil)
	if got.Source != BookingHistory || len(got.Refs) != 3 || !hasBookingAccount(got.Lines, "11110", 10700) {
		t.Fatalf("cash code choice must not block a known booking: %+v", got)
	}
	got = Build(m, append(same, entryWith("d", "53000", "11110", 6)), images, 0, mechanicsOptions(day(10))).AdviseBooking(bill, nil)
	if got.Source != BookingConflict || len(got.Options) != 2 || len(got.Lines) != 0 {
		t.Fatalf("a different item account still needs a person: %+v", got)
	}
	for _, option := range got.Options {
		if !hasBookingAccount(option.Lines, "11110", 10700) {
			t.Fatalf("options must carry the amounts to choose from: %+v", option)
		}
	}
}

func TestBookingCandidatesOfferPurchaseAccounts(t *testing.T) {
	accounts := []Account{{Code: "goods", Name: "ซื้อสินค้า มี VAT", Category: 5}, {Code: "supplies", Name: "ซื้อวัสดุสิ้นเปลือง มี VAT", Category: 5}}
	for i := range 40 {
		accounts = append(accounts, Account{Code: fmt.Sprintf("a-expense-%02d", i), Name: "ค่าพาหนะ", Category: 5})
	}
	got := BookingChartCandidates(accounts, BookingBill{Description: "แผงควบคุมแอร์"}, "purchase")
	for _, code := range []string{"goods", "supplies"} {
		if !slices.ContainsFunc(got, func(row CodeName) bool { return row.Code == code }) {
			t.Fatalf("purchase account %s is missing from %+v", code, got)
		}
	}
}

func TestBookingAdviceColdStartOffersChartOnlyAndRequiresBillDate(t *testing.T) {
	m, _, images := fixture()
	b := Build(m, nil, images, 0, mechanicsOptions(day(10)))
	bill := bookingBillFixture()
	got := b.AdviseBooking(bill, nil)
	if got.Source != BookingNoHistory || len(got.Refs) != 0 || len(got.Candidates) != len(m.Accounts) {
		t.Fatalf("cold start evidence or allowed chart is wrong: %+v", got)
	}
	bill.Date = ""
	got = b.AdviseBooking(bill, nil)
	if got.Source != BookingMissing || got.Question == "" {
		t.Fatalf("missing bill date did not block the dated decision: %+v", got)
	}
}

func TestColdStartChartIncludesOnlyAccountsThatAllowPosting(t *testing.T) {
	m, _, _ := fixture()
	main, posting := true, false
	m.Accounts = []Account{
		{Code: "500000", Name: "ค่าใช้จ่าย", IsMain: &main},
		{Code: "100000", Name: "เงินสด", ConsolidateAccountCode: "100000"},
		{Code: "101000", Name: "เงินสดในมือ", ConsolidateAccountCode: "101000", IsMain: &posting},
		{Code: "501000", Name: "ค่าขนส่ง", ConsolidateAccountCode: "500000"},
	}
	b := Build(m, nil, nil, 0, mechanicsOptions(day(10)))
	got := b.AdviseBooking(bookingBillFixture(), nil)
	if got.Source != BookingNoHistory || len(got.Candidates) != 2 || got.Candidates[0].Code != "101000" || got.Candidates[1].Code != "501000" || len(got.Refs) != 0 {
		t.Fatalf("cold start should only offer historical and current posting accounts: %+v", got)
	}
}

func TestBookingAdviceNeverInfersMissingTaxFromHistory(t *testing.T) {
	bill := bookingBillFixture()
	bill.VATSatang = nil
	got := build(t).AdviseBooking(bill, nil)
	if got.Source != BookingHistory || got.VAT == nil || len(got.Lines) == 0 {
		t.Fatalf("expected a historical shape and tax context: %+v", got)
	}
	for _, line := range got.Lines {
		if line.AmountSatang != 0 {
			t.Fatalf("OCR never supplied VAT, but historical amounts were inferred: %+v", got)
		}
	}
}

func TestAbbreviatedSaleReceiptUsesConsistentShopVATOnly(t *testing.T) {
	m, _, _ := fixture()
	m.Accounts = []Account{
		{Code: "cash", Name: "เงินสดในมือ"},
		{Code: "sales", Name: "รายได้จากการขาย"},
		{Code: "vat", Name: "ภาษีขาย"},
	}
	first := Journal{
		GuidFixed: "first", DocNo: "RV01", DocDate: day(1), DocumentRef: "other-image",
		AccountDescription: "อย่างย่อ", DebtAccountType: 0, Debtor: &rawParty{Code: "walk-in"},
		Details: []rawDetail{{AccountCode: "cash", Debit: 107}, {AccountCode: "sales", Credit: 100}, {AccountCode: "vat", Credit: 7}},
		Vats:    []rawVat{{VatRate: 7, VatBase: 100, VatAmount: 7}},
	}
	second := first
	second.GuidFixed, second.DocNo, second.DocDate, second.DocumentRef = "second", "RV02", day(2), "second-image"
	second.Vats = []rawVat{{VatRate: 7, VatBase: 100, VatAmount: 6.99}}
	bill := BookingBill{GroupID: "current-image", Date: dateText(day(3)), DocumentType: "ใบเสร็จรับเงิน/ใบกำกับภาษีอย่างย่อ",
		SellerName: m.Shop.Name, SellerTaxID: m.Shop.TaxID, Description: "อะไหล่", Payment: "เงินสด", TotalSatang: 70000}
	advice := Build(m, []Journal{first, second}, nil, 0, mechanicsOptions(day(10))).AdviseBooking(bill, nil)
	if advice.Source != BookingHistory || len(advice.Refs) != 2 || advice.EstimatedVAT == nil || *advice.EstimatedVAT != 4579 ||
		!hasBookingAccount(advice.Lines, "cash", 70000) || !hasBookingAccount(advice.Lines, "sales", 65421) || !hasBookingAccount(advice.Lines, "vat", 4579) {
		t.Fatalf("abbreviated receipt ignored the shop's recorded inclusive VAT: %+v", advice)
	}
	t.Run("short label follows the same inclusive VAT checks", func(t *testing.T) {
		input := bill
		input.DocumentType = "ใบเสร็จรับเงิน/ใบกำกับภาษีย่อ"
		got := Build(m, []Journal{first, second}, nil, 0, mechanicsOptions(day(10))).AdviseBooking(input, nil)
		if got.Source != BookingHistory || got.EstimatedVAT == nil || *got.EstimatedVAT != *advice.EstimatedVAT || len(got.Refs) != len(advice.Refs) {
			t.Error("the short label did not use the same eligible VAT references")
		}
		withoutHistory := Build(m, nil, nil, 0, mechanicsOptions(day(10)))
		got = withoutHistory.AdviseBooking(input, nil)
		want := withoutHistory.AdviseBooking(bill, nil)
		if got.Source != BookingMissing || got.Question != want.Question || got.EstimatedVAT != nil || len(got.Lines) != 0 {
			t.Errorf("the short label did not request the same VAT confirmation: %+v", got)
		}
	})
	for _, tc := range []struct {
		name   string
		change func(*BookingBill, *Journal)
	}{
		{"payment differs", func(b *BookingBill, _ *Journal) { b.Payment = "โอนเงิน" }},
		{"different tax rate", func(_ *BookingBill, j *Journal) {
			j.Vats = []rawVat{{VatRate: 5, VatBase: 100, VatAmount: 5}}
		}},
		{"same image not a reference", func(b *BookingBill, j *Journal) { j.DocumentRef = b.GroupID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, journal := bill, second
			tc.change(&input, &journal)
			got := Build(m, []Journal{first, journal}, nil, 0, mechanicsOptions(day(10))).AdviseBooking(input, nil)
			if got.Source != BookingMissing || got.EstimatedVAT != nil || len(got.Lines) != 0 {
				t.Fatalf("weak evidence was used for an inclusive VAT estimate: %+v", got)
			}
		})
	}
}

func hasBookingAccount(lines []BookingLine, code string, satang int64) bool {
	for _, line := range lines {
		if line.Code == code && line.AmountSatang == satang {
			return true
		}
	}
	return false
}

func TestBookingHistoryUsesWithholdingDetailsWhenHeaderIsZero(t *testing.T) {
	m, _, images := fixture()
	j := purchase("september", 30, creditor("C1", "0105500000001"), "53061", 30000)
	j.DocumentRef, j.DocFormat, j.Vats = "september-source", "", nil
	j.DocDate = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	j.OriginalDate = time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	j.Details = []rawDetail{{AccountCode: "53061", Debit: 30000}, {AccountCode: "21720", Credit: 1500}, {AccountCode: "11110", Credit: 28500}}
	j.Taxes = []rawTax{{TaxType: 1, Details: []rawTaxDetail{{TaxBase: 10000, TaxRate: 5, TaxAmount: 500}, {TaxBase: 20000, TaxRate: 5, TaxAmount: 1000}}}}
	bill := bookingBillFixture()
	bill.Date, bill.GroupID, bill.DocumentType = "2026-10-31", "october-source", "ใบสำคัญจ่าย"
	wht := int64(100000)
	bill.TotalSatang, bill.VATSatang, bill.WHTSatang = 2000000, nil, &wht
	for _, header := range []float64{0, 1500} {
		j.Taxes[0].TaxAmount = header
		b := Build(m, []Journal{j}, images, 0, mechanicsOptions(day(10)))
		got := b.AdviseBooking(bill, nil)
		if got.Source != BookingHistory || len(got.Refs) != 1 || got.Refs[0].ID != j.GuidFixed || !hasBookingAccount(got.Lines, "53061", 2000000) || !hasBookingAccount(got.Lines, "21720", 100000) || !hasBookingAccount(got.Lines, "11110", 1900000) {
			t.Fatalf("header %v: did not apply current bill amounts to prior accounts: %+v", header, got)
		}
		ref := b.refJournal(b.entries[0])
		if len(ref.Taxes) != 1 || ref.Taxes[0].TaxAmount != 1500 {
			t.Fatalf("missing or doubled reference tax: %+v", ref.Taxes)
		}
	}
}
