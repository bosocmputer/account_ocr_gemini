package booking

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
)

func bookingEvidenceFixture(t *testing.T, store *Store, ctx context.Context, numbers ...string) (Job, string) {
	t.Helper()
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	id := evidenceKey(job.Source.ShopID, job.ID)
	e := Evidence{ID: id, Source: job.Source}
	for i, number := range numbers {
		page := fixtureExtractedPage()
		page.Fields["document_number"] = Observed{State: ObservationFound, Text: number}
		page.Fields["document_date"] = Observed{State: ObservationFound, Text: "๒๖/๑๑/๒๕๖๙"}
		page.Fields["subtotal"] = Observed{State: ObservationFound, Text: "100.00 บาท"}
		page.Fields["vat"] = Observed{State: ObservationFound, Text: "๗.๐๐"}
		page.Fields["withholding"] = Observed{State: ObservationFound, Text: "0.00"}
		ref := PageRef{FileID: "sample", FileNumber: 1, PageNumber: i + 1, ReadID: evidenceKey(job.ID, number)}
		if err := store.putPage(ctx, job.Source.ShopID, ref.ReadID, page); err != nil {
			t.Fatal(err)
		}
		e.Pages = append(e.Pages, ref)
	}
	if err := insertMissing(ctx, store.evidenceCollection(), id, e); err != nil {
		t.Fatal(err)
	}
	return job, id
}

func TestDraftWorkerPersistsRuleAndTaxReadiness(t *testing.T) {
	s, ctx := testStore(t)
	job, evidenceID := bookingEvidenceFixture(t, s, ctx, "B-01")
	calls := 0
	d := DraftService{Store: s, Advise: func(_ context.Context, shop string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		calls++
		if shop != "shop-a" || bill.Date != "2026-11-26" || bill.TotalSatang != 10700 || *bill.VATSatang != 700 {
			t.Fatalf("evidence normalization: %+v", bill)
		}
		return shopbrain.BookingAdvice{
			Source: shopbrain.BookingRule, Direction: "purchase", Date: bill.Date,
			Rules: []shopbrain.BookingRuleRef{{ID: "rule-a", Revision: 3}},
			VAT:   &shopbrain.VatInfo{VatRate: 7},
			Lines: []shopbrain.BookingLine{
				{Code: "500", Side: "D", AmountSatang: 10000},
				{Code: "140", Side: "D", AmountSatang: 700},
				{Code: "200", Side: "C", AmountSatang: 10700},
			},
		}, nil
	}}
	lease, err := s.Claim(ctx, job.Source.ShopID, time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(ctx, lease, evidenceID, time.Now()); err != nil {
		t.Fatal(err)
	}
	w := NewWorker(s, testProcessor{draft: d.Draft})
	if ran, err := w.RunOne(ctx, job.Source.ShopID); !ran || err != nil {
		t.Fatalf("draft stage: %t %v", ran, err)
	}
	saved, err := s.Get(ctx, job.Source.ShopID, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	draft, err := s.GetDraft(ctx, job.Source.ShopID, saved.DraftID)
	if err != nil || draft.State != DraftReady || draft.DocumentID == "" || draft.Advice.Rules[0].Revision != 3 ||
		draft.VAT.State != DraftReady || draft.WHT.State != TaxNotApplicable {
		t.Fatalf("missing draft proof: %+v %v", draft, err)
	}
	router := gin.New()
	Handlers{Store: s, Authorize: func(context.Context, string, string) error { return nil }}.
		Register(router.Group("/billscan/api/v1/booking"))
	route := "/jobs/" + job.ID + "/documents/" + draft.DocumentID + "/draft?shopid="
	result := requestBooking(router, "GET", route+"shop-a", "fixture", "")
	if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), "rule-a") {
		t.Fatalf("persisted draft is unavailable via API: %d %s", result.Code, result.Body)
	}
	result = requestBooking(router, "GET", route+"shop-b", "fixture", "")
	if result.Code != http.StatusNotFound {
		t.Fatalf("different shop could look up a generated draft: %d %s", result.Code, result.Body)
	}
	reused, err := d.Draft(ctx, saved)
	if err != nil || reused != draft.ID || calls != 1 {
		t.Fatalf("draft was not reused: %q %v (%d calls)", reused, err, calls)
	}
}

func TestDraftAsksForGroupingWhenEvidenceContainsDifferentBills(t *testing.T) {
	s, ctx := testStore(t)
	job, id := bookingEvidenceFixture(t, s, ctx, "B-01", "B-02")
	d := DraftService{Store: s, Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		t.Fatal("mixed headers reached the accounting decision")
		return shopbrain.BookingAdvice{}, nil
	}}
	job.EvidenceID = id
	draftID, err := d.Draft(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetDraft(ctx, job.Source.ShopID, draftID)
	if err != nil || got.State != DraftGrouping || got.DocumentID != "" {
		t.Fatalf("mixed documents should wait for grouping: %+v %v", got, err)
	}
	if got.Number != "" || got.DocumentDate != "" || got.TotalSatang != 0 || got.Settlement != nil ||
		got.VAT.AmountSatang != nil || got.WHT.AmountSatang != nil {
		t.Fatalf("mixed pages exposed document-level values before grouping: %+v", got)
	}
}

func TestDraftGroupsPageHeadersByIdentityRatherThanTaxIDFormatting(t *testing.T) {
	fields := func(number, seller, buyer string) ExtractedPage {
		return ExtractedPage{Fields: map[string]Observed{
			"document_number": {State: ObservationFound, Text: number},
			"seller_tax_id":   {State: ObservationFound, Text: seller},
			"buyer_tax_id":    {State: ObservationFound, Text: buyer},
		}}
	}
	first := fields("INV-001", "0105500001000", "0105500002000")
	for _, tc := range []struct {
		name  string
		page  ExtractedPage
		mixed bool
	}{
		{"same identity", fields("INV-๐๐๑", "๐-๑๐๕๕-๐๐๐๐๑-๐๐-๐", "0 1055 00002 00 0"), false},
		{"different buyer", fields("INV-๐๐๑", "0-1055-00001-00-0", "0-1055-00003-00-0"), true},
		{"different bill number", fields("INV-002", "0-1055-00001-00-0", "0105500002000"), true},
		{"different document reference separator", fields("INV/001", "0105500001000", "0105500002000"), true},
		{"ambiguous tax identities", fields("INV-001", "0A10550001000", "0105500002000"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, facts, err := readBillFromPages("fixture", 2, func(n int) (ExtractedPage, error) {
				return []ExtractedPage{first, tc.page}[n], nil
			})
			if err != nil || facts.mixed != tc.mixed {
				t.Fatalf("mixed=%v want %v, err=%v", facts.mixed, tc.mixed, err)
			}
		})
	}
	if !holdoutOCRMatch("seller_tax_id", first.Fields["seller_tax_id"], fields("INV-001", "0-1055-00001-00-0", "").Fields["seller_tax_id"]) {
		t.Fatal("a correctly read tax ID should be scored as a match across formatting")
	}
}

func TestDraftGroupsRelatedDocumentsEvenWithoutPrintedNumbers(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		mixed               bool
		action              string
	}{
		{"invoice and transfer", "ใบกำกับภาษี", "สลิปโอนเงิน", true, ""},
		{"certificate and invoice", "หนังสือรับรองหัก ณ ที่จ่าย", "Invoice", true, reviewWithholdingEvidence},
		{"credit note and transfer", "ใบลดหนี้", "Proof of Payment", true, "review_credit_adjustment"},
		{"combined receipt title", "ใบเสร็จรับเงิน/ใบกำกับภาษี", "Tax Invoice", false, ""},
		{"continuation of a certificate", "หนังสือรับรองหัก ณ ที่จ่าย", "หน้าต่อ", false, reviewWithholdingEvidence},
		{"certificate title on a later page", "หน้าต่อ", "Withholding Tax Certificate", false, reviewWithholdingEvidence},
		{"same bilingual certificate", "Withholding Tax Certificate", "50 ทวิ", false, reviewWithholdingEvidence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := []ExtractedPage{fixtureExtractedPage(), fixtureExtractedPage()}
			for i, title := range []string{tc.first, tc.second} {
				delete(pages[i].Fields, "document_number")
				pages[i].Fields["document_type"] = Observed{State: ObservationFound, Text: title}
			}
			bill, facts, err := readBillFromPages("fixture", len(pages), func(n int) (ExtractedPage, error) {
				return pages[n], nil
			})
			if err != nil || facts.mixed != tc.mixed || relatedAction(bill.DocumentType) != tc.action {
				t.Fatalf("mixed=%v want %v, type=%q, action want %q, err=%v", facts.mixed, tc.mixed, bill.DocumentType, tc.action, err)
			}
		})
	}
}

func TestColdStartFallbackRejectsUnknownOrUnbalancedAccounts(t *testing.T) {
	advice := &shopbrain.BookingAdvice{
		Source: shopbrain.BookingNoHistory, Direction: "purchase",
		Candidates: []shopbrain.CodeName{{Code: "500", Name: "ค่าใช้จ่าย"}, {Code: "200", Name: "เจ้าหนี้"}},
	}
	for _, test := range []struct {
		code   string
		amount int64
		valid  bool
	}{
		{"other-shop", 10700, false},
		{"200", 10701, false},
		{"200", 10700, true},
		{"500", 10700, false},
	} {
		result := *advice
		valid := applyFallback(&result, []shopbrain.BookingLine{
			{Code: "500", Side: "D", AmountSatang: 10700},
			{Code: test.code, Side: "C", AmountSatang: test.amount},
		}, shopbrain.BookingBill{TotalSatang: 10700})
		if valid != test.valid || len(result.Refs) != 0 || (!test.valid && len(result.Lines) != 0) {
			t.Fatalf("invalid model output could reach draft: %+v %+v", test, result)
		}
		if test.valid && (result.Source != DraftAI || result.Lines[1].Name != "เจ้าหนี้") {
			t.Fatalf("missing fallback label or authoritative account name: %+v", result)
		}
	}
}

func TestColdStartWithoutEnoughPostingAccountsExplainsWhatToAdd(t *testing.T) {
	d := DraftService{
		Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			return shopbrain.BookingAdvice{Source: shopbrain.BookingNoHistory, Direction: "purchase", Candidates: []shopbrain.CodeName{{Code: "500", Name: "ค่าใช้จ่าย"}}}, nil
		},
		Fallback: func(context.Context, shopbrain.BookingBill, shopbrain.BookingAdvice) ([]shopbrain.BookingLine, error) {
			t.Fatal("Gemini should not be called with a chart lacking posting accounts")
			return nil, nil
		},
	}
	var draft Draft
	err := d.decide(context.Background(), &draft, shopbrain.BookingBill{TotalSatang: 10700}, billRead{})
	if err != nil || draft.State != DraftInformation || draft.Reason != "posting_accounts_missing" || draft.Advice.Question == "" || len(draft.Advice.Refs) != 0 {
		t.Fatalf("expected a specific request to complete the chart of accounts: %+v %v", draft, err)
	}
}

func TestColdStartFallbackCannotTreatSaleTotalAsUnobservedVAT(t *testing.T) {
	vat := int64(700)
	for _, tc := range []struct {
		name      string
		observed  *int64
		proposed  int64
		wantState string
	}{
		{"full sale to VAT without observed amount", nil, 10700, DraftManual},
		{"VAT differs from document", &vat, 800, DraftManual},
		{"VAT matches document", &vat, 700, DraftReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := DraftService{
				Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
					return shopbrain.BookingAdvice{
						Source: shopbrain.BookingNoHistory, Direction: "sale",
						Candidates: []shopbrain.CodeName{{Code: "cash", Name: "เงินสด"}, {Code: "sale", Name: "รายได้จากการขาย"}, {Code: "vat", Name: "ภาษีขาย"}},
					}, nil
				},
				Fallback: func(context.Context, shopbrain.BookingBill, shopbrain.BookingAdvice) ([]shopbrain.BookingLine, error) {
					lines := []shopbrain.BookingLine{{Code: "cash", Side: "D", AmountSatang: 10700}, {Code: "vat", Side: "C", AmountSatang: tc.proposed}}
					if tc.proposed < 10700 {
						lines = append(lines, shopbrain.BookingLine{Code: "sale", Side: "C", AmountSatang: 10700 - tc.proposed})
					}
					return lines, nil
				},
			}
			var draft Draft
			err := d.decide(context.Background(), &draft, shopbrain.BookingBill{TotalSatang: 10700, VATSatang: tc.observed}, billRead{})
			if err != nil || draft.State != tc.wantState {
				t.Fatalf("draft state=%q, want %q, error=%v", draft.State, tc.wantState, err)
			}
		})
	}
}

func TestColdStartPurchaseNeedsADebitForTheItems(t *testing.T) {
	bill := shopbrain.BookingBill{Description: "อุปกรณ์สำนักงาน 389.50", TotalSatang: 38950}
	for _, tc := range []struct {
		account shopbrain.CodeName
		want    bool
	}{
		{shopbrain.CodeName{Code: "payable", Name: "เจ้าหนี้การค้าและเจ้าหนี้อื่น", Category: 2}, false},
		{shopbrain.CodeName{Code: "deposit", Name: "เงินฝากธนาคาร", Category: 1}, false},
		{shopbrain.CodeName{Code: "expense", Name: "ค่าเครื่องเขียน", Category: 5}, true},
		{shopbrain.CodeName{Code: "asset", Name: "อุปกรณ์สำนักงาน", Category: 1}, true},
	} {
		t.Run(tc.account.Code, func(t *testing.T) {
			advice := shopbrain.BookingAdvice{
				Source: shopbrain.BookingNoHistory, Direction: "purchase",
				Candidates: []shopbrain.CodeName{tc.account, {Code: "cash", Name: "เงินสดในมือ", Category: 1}},
			}
			lines := []shopbrain.BookingLine{
				{Code: tc.account.Code, Side: "D", AmountSatang: bill.TotalSatang},
				{Code: "cash", Side: "C", AmountSatang: bill.TotalSatang},
			}
			if got := applyFallback(&advice, lines, bill); got != tc.want {
				t.Fatalf("accepted purchase proposal = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestColdStartPurchaseTaxExpenseRequiresEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, description string
		want              bool
	}{
		{"office paper", "กระดาษถ่ายเอกสาร 2 รีม 480 บาท ไม่มี VAT และไม่มีหัก ณ ที่จ่าย", false},
		{"VAT wording", "ค่ากระดาษถ่ายเอกสาร รวมภาษีมูลค่าเพิ่ม", false},
		{"stamp duty", "ค่าอากรแสตมป์ตามใบเสร็จ", true},
		{"tax payment", "ชำระภาษีที่ดินและสิ่งปลูกสร้าง", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bill := shopbrain.BookingBill{Description: tc.description, TotalSatang: 48000}
			advice := shopbrain.BookingAdvice{
				Source: shopbrain.BookingNoHistory, Direction: "purchase",
				Candidates: []shopbrain.CodeName{
					{Code: "53100", Name: "ค่าภาษีอากรอื่น ๆ", Category: 5},
					{Code: "1112", Name: "เงินสดย่อย", Category: 1},
				},
			}
			lines := []shopbrain.BookingLine{
				{Code: "53100", Side: "D", AmountSatang: 48000},
				{Code: "1112", Side: "C", AmountSatang: 48000},
			}
			if got := applyFallback(&advice, lines, bill); got != tc.want {
				t.Fatalf("accepted tax expense = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCashPurchaseProposalDoesNotUsePayablesForFullPayment(t *testing.T) {
	for _, test := range []struct {
		name, document, payment, credit string
		want                            bool
	}{
		{"cash receipt paid", "ใบกำกับภาษี / ใบเสร็จรับเงิน", "รับชำระเงินสดสุทธิ 2,080.00 บาท", "payable", false},
		{"cash payment explicitly complete", "ใบกำกับภาษี", "ชำระเงินสดแล้ว 2,080.00 บาท", "payable", false},
		{"settled in cash", "ใบเสร็จรับเงิน", "ชำระเงินสดแล้ว 2,080.00 บาท", "cash", true},
		{"cash terms only", "ใบแจ้งหนี้", "กำหนดชำระเงินสด", "payable", true},
		{"not yet paid in cash", "ใบแจ้งหนี้", "ยังไม่ได้ชำระเงินสด", "payable", true},
		{"partial cash payment", "ใบเสร็จรับเงิน", "ชำระเงินสดแล้วบางส่วน", "payable", true},
		{"not yet paid in English", "Invoice", "Not yet paid in cash", "payable", true},
		{"mixed payment", "ใบเสร็จรับเงิน", "ชำระเงินสดและโอนเงินแล้ว", "payable", true},
		{"no payment evidence", "ใบแจ้งหนี้", "", "payable", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			bill := shopbrain.BookingBill{Description: "ค่าบริการจัดเอกสาร", DocumentType: test.document, Payment: test.payment, TotalSatang: 214000}
			advice := shopbrain.BookingAdvice{Source: shopbrain.BookingNoHistory, Direction: "purchase", Candidates: []shopbrain.CodeName{
				{Code: "expense", Name: "ค่าบริการอื่น", Category: 5}, {Code: "payable", Name: "เจ้าหนี้การค้าและเจ้าหนี้อื่น", Category: 2},
				{Code: "cash", Name: "เงินสดในมือ", Category: 1}, {Code: "wht", Name: "ภาษีเงินได้หัก ณ ที่จ่ายค้างจ่าย", Category: 2},
			}}
			lines := []shopbrain.BookingLine{{Code: "expense", Side: "D", AmountSatang: 214000},
				{Code: "wht", Side: "C", AmountSatang: 6000}, {Code: test.credit, Side: "C", AmountSatang: 208000}}
			if got := applyFallback(&advice, lines, bill); got != test.want {
				t.Fatalf("accepted proposal = %v, want %v", got, test.want)
			}
		})
	}
}

func TestBookingFallbackRereadsCurrentShopPostingAccounts(t *testing.T) {
	const shop = "shop-a"
	bill := shopbrain.BookingBill{TotalSatang: 10700}
	for _, scenario := range []struct {
		name, source, state string
		loadCalls, aiCalls  int
		unavailable         bool
	}{
		{name: "accounts replaced since cache", source: shopbrain.BookingNoHistory, state: DraftReady, loadCalls: 1, aiCalls: 1},
		{name: "ledger evidence already supplies answer", source: shopbrain.BookingHistory, state: DraftReady},
		{name: "posting chart unavailable", source: shopbrain.BookingNoHistory, loadCalls: 1, unavailable: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			loads, proposals := 0, 0
			lines := []shopbrain.BookingLine{{Code: "current-expense", Side: "D", AmountSatang: 10700}, {Code: "current-cash", Side: "C", AmountSatang: 10700}}
			d := DraftService{
				Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
					advice := shopbrain.BookingAdvice{Source: scenario.source, Direction: "purchase"}
					if scenario.source == shopbrain.BookingHistory {
						advice.Lines = lines
					} else {
						advice.Candidates = []shopbrain.CodeName{{Code: "stale-account", Name: "ยกเลิกแล้ว"}}
					}
					return advice, nil
				},
				LoadAccounts: func(_ context.Context, shopID string) ([]shopbrain.Account, error) {
					loads++
					if shopID != shop {
						t.Fatalf("unexpected chart owner: %q", shopID)
					}
					if scenario.unavailable {
						return nil, errors.New("database unavailable")
					}
					return []shopbrain.Account{{Code: "current-expense", Name: "ค่าใช้จ่าย"}, {Code: "current-cash", Name: "เงินสด"}}, nil
				},
				Fallback: func(_ context.Context, _ shopbrain.BookingBill, advice shopbrain.BookingAdvice) ([]shopbrain.BookingLine, error) {
					proposals++
					if len(advice.Candidates) != 2 || advice.Candidates[0].Code != "current-cash" || advice.Candidates[1].Code != "current-expense" {
						t.Fatalf("Gemini received old or incomplete accounts: %+v", advice.Candidates)
					}
					return lines, nil
				},
			}
			draft := Draft{Source: Source{ShopID: shop}}
			err := d.decide(context.Background(), &draft, bill, billRead{})
			var failure *ProcessingError
			if scenario.unavailable {
				if !errors.As(err, &failure) || !failure.Retryable || failure.Code != "posting_chart_unavailable" {
					t.Fatalf("chart outage must be retryable: %v", err)
				}
			} else if err != nil || draft.State != scenario.state {
				t.Fatalf("unexpected draft state %q: %v", draft.State, err)
			}
			if loads != scenario.loadCalls || proposals != scenario.aiCalls {
				t.Fatalf("chart loads=%d and Gemini calls=%d", loads, proposals)
			}
		})
	}
}

func TestDraftChecksHistoricalAccountsAgainstCurrentPostingChart(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		accounts    []shopbrain.Account
	}{
		{"replacement can post", DraftReady, []shopbrain.Account{{Code: "replacement", Name: "ค่าใช้จ่ายใหม่"}}},
		{"replacement deleted", DraftInformation, nil},
		{"replacement is a header", DraftInformation, []shopbrain.Account{{Code: "replacement", Name: "หัวหมวด", ConsolidateAccountCode: "replacement"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := DraftService{
				Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
					return shopbrain.BookingAdvice{Source: shopbrain.BookingHistory,
						Lines: []shopbrain.BookingLine{{Code: "replacement", Side: "D", AmountSatang: 10700}, {Code: "cash", Side: "C", AmountSatang: 10700}},
						Refs:  []shopbrain.BookingReference{{ID: "prior-journal"}},
					}, nil
				},
				LoadSelectedAccounts: func(_ context.Context, shopID string, accounts []string) ([]shopbrain.Account, error) {
					if shopID != "shop-a" || len(accounts) != 2 || accounts[0] != "replacement" || accounts[1] != "cash" {
						t.Fatalf("wrong posting chart scope: %s %v", shopID, accounts)
					}
					return append([]shopbrain.Account{{Code: "cash", Name: "เงินสด"}}, tc.accounts...), nil
				},
				Fallback: func(context.Context, shopbrain.BookingBill, shopbrain.BookingAdvice) ([]shopbrain.BookingLine, error) {
					t.Fatal("an account problem in known history must not start a Gemini fallback")
					return nil, nil
				},
			}
			draft := Draft{Source: Source{ShopID: "shop-a"}}
			if err := d.decide(context.Background(), &draft, shopbrain.BookingBill{TotalSatang: 10700}, billRead{}); err != nil || draft.State != tc.state || len(draft.Advice.Refs) != 1 {
				t.Fatalf("unexpected draft: %+v %v", draft, err)
			}
			if tc.state == DraftReady && draft.Advice.Lines[0].Name != "ค่าใช้จ่ายใหม่" {
				t.Fatalf("expected current posting name: %+v", draft.Advice.Lines)
			}
			if tc.state == DraftInformation && (draft.Reason != "posting_account_needs_review" || !strings.Contains(draft.Advice.Question, "replacement")) {
				t.Fatalf("missing account details for accountant: %+v", draft)
			}
		})
	}
}

func TestDraftRequestsOriginalJournalForDocumentsThatAdjustAnEarlierEntry(t *testing.T) {
	for _, kind := range []string{"ใบลดหนี้", "ใบเพิ่มหนี้", "หนังสือรับรองการหักภาษี ณ ที่จ่าย", "50ทวิ", "หลักฐานการโอนเงิน", "หลักฐานชำระเงิน", "Proof of Payment"} {
		d := DraftService{Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			t.Fatalf("%s unexpectedly requested an independent journal", kind)
			return shopbrain.BookingAdvice{}, nil
		}}
		var draft Draft
		err := d.decide(context.Background(), &draft, shopbrain.BookingBill{DocumentType: kind, TotalSatang: 10000}, billRead{})
		if err != nil || draft.State != DraftInformation || draft.Reason != "original_journal_required" {
			t.Fatalf("expected a link request for %s: %+v %v", kind, draft, err)
		}
	}
}

func TestDraftDistinguishesZeroMissingAndUnclearTaxAmounts(t *testing.T) {
	svc := DraftService{Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		return shopbrain.BookingAdvice{
			Source: shopbrain.BookingRule, VAT: &shopbrain.VatInfo{VatRate: 7}, WHT: &shopbrain.WhtInfo{TaxRate: 3},
			Lines: []shopbrain.BookingLine{{Code: "500", Side: "D", AmountSatang: 10700}, {Code: "200", Side: "C", AmountSatang: 10700}},
		}, nil
	}}
	for _, test := range []struct {
		name, field, base, printed, state, observation string
		secondUnclear                                  bool
	}{
		{"printed VAT", "vat", "vat_taxable_base", "700.00", DraftReady, ObservationFound, false},
		{"blurry VAT on another page", "vat", "vat_taxable_base", "700.00", DraftInformation, ObservationUnclear, true},
		{"blurry withholding on another page", "withholding", "withholding_base", "300.00", DraftInformation, ObservationUnclear, true},
		{"missing VAT", "vat", "", "", DraftInformation, ObservationMissing, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			pages := []ExtractedPage{fixtureExtractedPage(), fixtureExtractedPage()}
			for i := range pages {
				pages[i].Fields["total"] = Observed{State: ObservationFound, Text: "10,700.00"}
				pages[i].Fields["withholding"] = Observed{State: ObservationFound, Text: "0.00"}
			}
			if test.printed != "" {
				pages[0].Fields[test.field] = Observed{State: ObservationFound, Text: test.printed}
				pages[0].Fields[test.base] = Observed{State: ObservationFound, Text: "10,000.00"}
				delete(pages[1].Fields, test.field)
			}
			if test.secondUnclear {
				pages[1].Fields[test.field] = Observed{State: ObservationUnclear}
			}
			bill, facts, err := readBillFromPages("bill", len(pages), func(i int) (ExtractedPage, error) { return pages[i], nil })
			var draft Draft
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.draftFromBill(context.Background(), &draft, bill, facts); err != nil {
				t.Fatal(err)
			}
			actual := draft.VAT
			if test.field == "withholding" {
				actual = draft.WHT
			}
			if actual.State != test.state || actual.AmountObservation != test.observation {
				t.Fatalf("got tax evidence %+v, want %s/%s", actual, test.state, test.observation)
			}
		})
	}
	zero := int64(0)
	if review := taxReview(&zero, nil, false); review.State != TaxNotApplicable || review.AmountObservation != ObservationFound {
		t.Fatalf("explicit zero cannot be treated as absent or unreadable: %+v", review)
	}
}

func TestDraftUsesExplicitTaxRatesWithoutShopHistory(t *testing.T) {
	service := DraftService{Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		return shopbrain.BookingAdvice{
			Source: DraftAI, Direction: "purchase",
			Lines: []shopbrain.BookingLine{{Code: "500", Side: "D", AmountSatang: 107000}, {Code: "100", Side: "C", AmountSatang: 107000}},
		}, nil
	}}
	for _, tc := range []struct {
		name, vatRate, whtRate, secondRate string
		wantVAT, wantWHT                   string
	}{
		{"printed rates", "๗%", "3.00 %", "", DraftReady, DraftReady},
		{"missing rates", "", "", "", DraftReady, DraftInformation},
		{"amount mismatches the rate", "8%", "5%", "", DraftInformation, DraftInformation},
		{"conflicting page rates", "7%", "3%", "8%", DraftInformation, DraftReady},
		{"unverified rate text", "7-10%", "3 บาท", "", DraftInformation, DraftInformation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := []ExtractedPage{fixtureExtractedPage(), {Fields: map[string]Observed{}}}
			for field, value := range map[string]string{
				"total": "1070.00", "vat": "70.00", "vat_taxable_base": "1000.00",
				"withholding": "30.00", "withholding_base": "1000.00",
				"vat_rate": tc.vatRate, "withholding_rate": tc.whtRate,
			} {
				if value != "" {
					pages[0].Fields[field] = Observed{State: ObservationFound, Text: value}
				}
			}
			if tc.secondRate != "" {
				pages[1].Fields["vat_rate"] = Observed{State: ObservationFound, Text: tc.secondRate}
			}
			raw, err := json.Marshal(map[string]any{"fields": pages[0].Fields})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodePage(raw); err != nil {
				t.Fatalf("OCR output rejected explicit rate fields: %v", err)
			}
			bill, facts, err := readBillFromPages("bill", len(pages), func(i int) (ExtractedPage, error) { return pages[i], nil })
			var draft Draft
			if err != nil {
				t.Fatal(err)
			}
			if err := service.draftFromBill(context.Background(), &draft, bill, facts); err != nil {
				t.Fatal(err)
			}
			if draft.State != DraftReady || draft.VAT.State != tc.wantVAT || draft.WHT.State != tc.wantWHT {
				t.Fatalf("got draft=%s VAT=%s WHT=%s, want %s/%s/%s", draft.State, draft.VAT.State, draft.WHT.State, DraftReady, tc.wantVAT, tc.wantWHT)
			}
		})
	}
}

func TestReadWithholdingCertificateAcceptsPrintedTHBAmounts(t *testing.T) {
	fields := map[string]Observed{
		"document_type":    {State: ObservationFound, Text: "WITHHOLDING TAX CERTIFICATE (50 BIS)"},
		"currency":         {State: ObservationFound, Text: "THB"},
		"withholding":      {State: ObservationFound, Text: "THB 60.00"},
		"withholding_base": {State: ObservationFound, Text: "2,000.00 THB"},
	}
	bill, facts, err := readBillFromPages("fixture", 1, func(int) (ExtractedPage, error) {
		return ExtractedPage{Fields: fields}, nil
	})
	if err != nil || facts.amountConflict || observedSatang(bill.WHTSatang) != 6000 || observedSatang(facts.whtBase) != 200000 {
		t.Fatalf("printed baht amounts should remain verifiable: %+v %+v %v", bill, facts, err)
	}
	if value, ok := parseObservedAmount("withholding", "THB (60.00)"); !ok || value != 6000 {
		t.Fatalf("printed deduction in baht: amount %d, recognized %t", value, ok)
	}
	if _, ok := parseSatang("USD 60.00"); ok {
		t.Fatal("a foreign currency must not be interpreted as baht")
	}
}

func TestDraftUsesOnlyAnUnambiguousPrintedCounterpartyForItsDirection(t *testing.T) {
	for _, tc := range []struct{ direction, secondSeller, want string }{
		{"purchase", "ผู้ขาย", "ผู้ขาย"},
		{"purchase", "ผู้ขายอื่น", ""},
		{"sale", "ผู้ขาย", "ผู้ซื้อ"},
	} {
		t.Run(tc.direction+"/"+tc.secondSeller, func(t *testing.T) {
			pages := []ExtractedPage{fixtureExtractedPage(), {Fields: map[string]Observed{}}}
			pages[0].Fields["seller_name"] = Observed{State: ObservationFound, Text: "ผู้ขาย"}
			pages[0].Fields["buyer_name"] = Observed{State: ObservationFound, Text: "ผู้ซื้อ"}
			pages[1].Fields["seller_name"] = Observed{State: ObservationFound, Text: tc.secondSeller}
			bill, facts, err := readBillFromPages("bill", len(pages), func(i int) (ExtractedPage, error) { return pages[i], nil })
			if err != nil {
				t.Fatal(err)
			}
			service := DraftService{Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
				return shopbrain.BookingAdvice{Source: DraftAI, Direction: tc.direction}, nil
			}}
			var draft Draft
			if err := service.draftFromBill(context.Background(), &draft, bill, facts); err != nil {
				t.Fatal(err)
			}
			if draft.CounterpartyName != tc.want {
				t.Fatalf("printed counterparty = %q, want %q", draft.CounterpartyName, tc.want)
			}
		})
	}
}

func TestDraftCarriesOnlyACounterpartyTaxIDWhoseCheckDigitAgrees(t *testing.T) {
	bill := shopbrain.BookingBill{SellerTaxID: "0 5055 35003 47 1", BuyerTaxID: "0-5055-61004-72-2"}
	for direction, want := range map[string]string{"purchase": "0505535003471", "sale": "0505561004722", "unknown": ""} {
		draft := Draft{Advice: shopbrain.BookingAdvice{Direction: direction}}
		draft.nameCounterparty(bill, billRead{})
		if draft.CounterpartyTax != want {
			t.Fatalf("%s: tax ID = %q, want %q", direction, draft.CounterpartyTax, want)
		}
	}
	for _, value := range []string{"", "0505535003472", "050553500347", "0000000000000", "05055350034711"} {
		if got := checkedTaxID(value); got != "" {
			t.Fatalf("checkedTaxID(%q) = %q", value, got)
		}
	}
	if checkedTaxID("๐๑๐๗๕๓๖๐๐๐๑๐๒") != "0107536000102" {
		t.Fatal("Thai digits must be accepted")
	}
}

func TestDraftAsksWhichTotalToBookWhenObservedAmountsDisagree(t *testing.T) {
	d := DraftService{Advise: func(_ context.Context, _ string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		if bill.TotalSatang != 0 || bill.VATSatang != nil || bill.SubtotalSatang != nil {
			t.Fatal("amount mismatch reached the booking decision")
		}
		return shopbrain.BookingAdvice{Direction: "purchase", PartyCode: "C1"}, nil
	}}
	base, vat := int64(10000), int64(700)
	var draft Draft
	err := d.decide(context.Background(), &draft, shopbrain.BookingBill{SubtotalSatang: &base, VATSatang: &vat, TotalSatang: 10400}, billRead{})
	if err != nil || draft.State != DraftInformation || draft.Reason != "observed_total_needs_review" {
		t.Fatalf("expected evidence discrepancy: %+v %v", draft, err)
	}
}

func TestDraftRequiresCurrencyConversionContextForForeignBills(t *testing.T) {
	d := DraftService{Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		t.Fatal("foreign amount was used directly as a baht total")
		return shopbrain.BookingAdvice{}, nil
	}}
	var draft Draft
	err := d.decide(context.Background(), &draft, shopbrain.BookingBill{Currency: "USD", TotalSatang: 10700}, billRead{})
	if err != nil || draft.State != DraftInformation || draft.Reason != "currency_conversion_required" {
		t.Fatalf("expected currency input to be requested: %+v, %v", draft, err)
	}
}

func TestSubmitPDFReachesReviewableStoreRuleDraft(t *testing.T) {
	store, ctx := testStore(t)
	source := Source{ShopID: "shop-a", GroupID: "images", Version: fixtureVersion}
	router := gin.New()
	Handlers{
		Store: store, Authorize: func(context.Context, string, string) error { return nil },
		Resolve: func(context.Context, string, []string) (map[string]Source, error) {
			return map[string]Source{source.GroupID: source}, nil
		},
	}.Register(router.Group("/billscan/api/v1/booking"))
	body := `{"shopid":"shop-a","submission_id":"pdf-1","groups":[{"group_id":"images"}]}`
	response := requestBooking(router, "POST", "/jobs", "fixture", body)
	var batch Batch
	if err := json.Unmarshal(response.Body.Bytes(), &batch); response.Code != http.StatusAccepted ||
		err != nil || len(batch.Outcomes) != 1 || batch.Outcomes[0].JobID == "" {
		t.Fatalf("submit: %d %s", response.Code, response.Body)
	}

	reader := &EvidenceReader{
		Store: store, Model: "fixture",
		Manifest: func(_ context.Context, _ Source) (Manifest, error) {
			return Manifest{Source: source, Pages: []BlobPage{{ID: "bill"}}}, nil
		},
		Fetch: func(context.Context, string, BlobPage) (Media, error) {
			return Media{Type: "application/pdf", Data: testPDF()}, nil
		},
		Extract: func(context.Context, Media) (ExtractedPage, error) {
			page := fixtureExtractedPage()
			for field, text := range map[string]string{
				"document_date": "24 พ.ย. 2569", "seller_tax_id": "0105500000001",
				"buyer_name": "ร้านตัวอย่าง", "subtotal": "100", "vat": "7", "currency": "THB",
			} {
				page.Fields[field] = Observed{State: ObservationFound, Text: text}
			}
			return page, nil
		},
	}
	brain := shopbrain.Build(shopbrain.MasterData{
		Shop: shopbrain.ShopInfo{ShopID: "shop-a", Name: "ร้านตัวอย่าง"},
		Accounts: []shopbrain.Account{
			{Code: "500", Name: "ค่าใช้จ่าย"}, {Code: "140", Name: "ภาษีซื้อ"}, {Code: "200", Name: "เจ้าหนี้"},
		},
	}, nil, nil, 0, shopbrain.DefaultOptions(time.Now()))
	rule := shopbrain.KnowledgeItem{ID: "dated-rule", Kind: "rule", Active: true, Revision: 2, Data: shopbrain.KnowledgeData{
		PartyTaxID: "0105500000001", BillType: "purchase", EffectiveDate: "2026-11-23",
		VAT: &shopbrain.VatInfo{VatRate: 7},
		Lines: []shopbrain.KnowledgeLine{
			{AccountCode: "500", Side: "D"}, {AccountCode: "140", Side: "D", Basis: "vat"}, {AccountCode: "200", Side: "C"},
		},
	}}
	drafter := DraftService{
		Store: store,
		Advise: func(_ context.Context, _ string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			return brain.AdviseBooking(bill, []shopbrain.KnowledgeItem{rule}), nil
		},
		Fallback: func(context.Context, shopbrain.BookingBill, shopbrain.BookingAdvice) ([]shopbrain.BookingLine, error) {
			t.Fatal("an exact store rule should not ask Gemini for accounting lines")
			return nil, nil
		},
	}
	dispatch := stageDispatcher{worker: NewWorker(store, testProcessor{read: reader.Read, draft: drafter.Draft})}
	for range 2 {
		if ok, err := dispatch.run(ctx); !ok || err != nil {
			t.Fatalf("dispatch: %t %v", ok, err)
		}
	}
	response = requestBooking(router, "GET", "/jobs/"+batch.Outcomes[0].JobID+"/draft?shopid=shop-a", "fixture", "")
	var draft Draft
	if err := json.Unmarshal(response.Body.Bytes(), &draft); response.Code != http.StatusOK || err != nil ||
		draft.State != DraftReady || draft.Advice.Source != shopbrain.BookingRule || draft.Advice.Date != "2026-11-24" ||
		len(draft.Advice.Rules) != 1 || draft.Advice.Rules[0].ID != rule.ID || draft.VAT.State != DraftReady {
		t.Fatalf("readable draft not available: %d %s", response.Code, response.Body)
	}
}
