package booking

import (
	"context"
	"testing"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
)

func TestPrintedBillDateAcceptsExplicitCalendarsAndRequiresFullYear(t *testing.T) {
	for raw, want := range map[string]string{
		"วันที่ ๑๐ เดือน สิงหาคม พ.ศ. ๒๕๖๙": "2026-08-10",
		"19 มี.ค. พ. ศ. 2569":    "2026-03-19",
		"30 November 2026":       "2026-11-30",
		"18 Mar 2026":            "2026-03-18",
		"วันที่ 30/11/ค.ศ. 2026": "2026-11-30",
		"วันที่ 30/11/2569 ค.ศ.": "",
		"๒/๑๐/๖๙":                "",
		"10 ส.ค. 69":             "",
		"วันที่ 31 เดือน กุมภาพันธ์ พ.ศ. 2569": "",
	} {
		if got := billDate(raw); got != want {
			t.Errorf("%q: want %q, got %q", raw, want, got)
		}
	}
}

func TestAmbiguousDatesRequireConfirmationBeforeChoosingDatedRules(t *testing.T) {
	p := fixtureExtractedPage()
	p.Fields["document_date"] = Observed{State: ObservationFound, Text: "๒/๑๐/๖๙"}
	bill, facts, err := readBillFromPages("group", 1, func(int) (ExtractedPage, error) { return p, nil })
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	drafter := DraftService{Advise: func(_ context.Context, _ string, got shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		calls++
		if got.Date != "2026-10-02" {
			t.Fatalf("rule used unverified date %q", got.Date)
		}
		return settlementTestAdvice(got.TotalSatang), nil
	}}
	var draft Draft
	if err := drafter.draftFromBill(context.Background(), &draft, bill, facts); err != nil || draft.Reason != "document_date_needs_confirmation" ||
		draft.PrintedDate != "๒/๑๐/๖๙" || draft.DocumentDate != "" || calls != 0 {
		t.Fatalf("ambiguous OCR reached booking rules: %+v %v", draft, err)
	}
	confirmed := Draft{DateConfirmation: &DocumentDateConfirmation{Date: "2026-10-02", Actor: "accountant"}}
	if err := drafter.draftFromBill(context.Background(), &confirmed, bill, facts); err != nil || confirmed.State != DraftReady ||
		confirmed.DocumentDate != "2026-10-02" || confirmed.PrintedDate != draft.PrintedDate || calls != 1 {
		t.Fatalf("confirmed date did not unlock the appropriate rules: %+v %v", confirmed, err)
	}
	q := fixtureExtractedPage()
	q.Fields["document_date"] = Observed{State: ObservationFound, Text: "03/10/69"}
	_, conflicting, _ := readBillFromPages("group", 2, func(index int) (ExtractedPage, error) { return []ExtractedPage{p, q}[index], nil })
	if !conflicting.mixed {
		t.Fatal("different ambiguous dates were silently merged")
	}
}
