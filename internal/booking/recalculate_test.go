package booking

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
)

func TestRefreshHistoryKeepsOriginalAmountsUntilUsableReferenceAppears(t *testing.T) {
	store, ctx := testStore(t)
	job, evidenceID := bookingEvidenceFixture(t, store, ctx, "OCT-01")
	lease, err := store.Claim(ctx, job.Source.ShopID, time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Advance(ctx, lease, evidenceID, time.Now()); err != nil {
		t.Fatal(err)
	}
	lines := []shopbrain.BookingLine{{Code: "cash", Side: "C", AmountSatang: 10700}, {Code: "expense", Side: "D", AmountSatang: 10700}}
	var hasReference bool
	var comparisons []shopbrain.BookingReference
	var fallbackCalls int
	drafter := DraftService{Store: store, Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		if hasReference {
			return shopbrain.BookingAdvice{Source: shopbrain.BookingHistory, Lines: lines, Refs: []shopbrain.BookingReference{{ID: "september"}}}, nil
		}
		return shopbrain.BookingAdvice{Source: shopbrain.BookingNoHistory, HistoryStatus: "incomplete_example", LaterComparisons: comparisons, Candidates: []shopbrain.CodeName{
			{Code: "cash", Name: "เงินสดในมือ", Category: 1}, {Code: "expense", Name: "ค่าเช่ายานพาหนะ", Category: 5},
		}}, nil
	}, Fallback: func(context.Context, shopbrain.BookingBill, shopbrain.BookingAdvice) ([]shopbrain.BookingLine, error) {
		fallbackCalls++
		return append([]shopbrain.BookingLine(nil), lines...), nil
	}}
	worker := NewWorker(store, testProcessor{draft: drafter.Draft})
	run := func() Job {
		t.Helper()
		if ran, err := worker.RunOne(ctx, job.Source.ShopID); !ran || err != nil {
			t.Fatalf("run worker: %t %v", ran, err)
		}
		current, err := store.Get(ctx, job.Source.ShopID, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	read := func(current Job) Draft {
		t.Helper()
		draft, err := store.documentDraft(ctx, current, "")
		if err != nil {
			t.Fatal(err)
		}
		return draft
	}
	current := run()
	first := read(current)
	if first.Advice.Source != DraftAI || fallbackCalls != 1 {
		t.Fatalf("expected one original fallback draft: %+v (%d Gemini calls)", first, fallbackCalls)
	}
	queue := func(j Job, d Draft) {
		t.Helper()
		if _, err := store.queueRecalculation(ctx, j, d, "accountant", "", true, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	queue(current, first)
	current = run()
	if got := read(current); got.ID != first.ID || got.Version != first.Version || fallbackCalls != 1 {
		t.Fatalf("history check should have kept the original draft without Gemini: %+v", got)
	}
	if event := current.Events[len(current.Events)-1]; event.Reason != "booking_history_unchanged" || event.DraftVersion != first.Version || event.ResultID != first.ID {
		t.Fatalf("history check event should refer to the retained draft: %+v", event)
	}
	comparisons = []shopbrain.BookingReference{{ID: "november", DocumentDate: "2026-11-30"}}
	queue(current, first)
	current = run()
	withComparison := read(current)
	if withComparison.Version != first.Version+1 || withComparison.EvidenceID != first.EvidenceID || withComparison.Advice.Source != DraftAI ||
		len(withComparison.Advice.Refs) != 0 || len(withComparison.Advice.LaterComparisons) != 1 || withComparison.Advice.LaterComparisons[0].ID != "november" ||
		len(withComparison.Advice.Lines) != 2 || withComparison.Advice.Lines[0].AmountSatang != first.Advice.Lines[0].AmountSatang || fallbackCalls != 1 {
		t.Fatalf("comparison refresh should retain the fallback without using later evidence: %+v", withComparison)
	}
	hasReference = true
	queue(current, withComparison)
	current = run()
	got := read(current)
	if got.Advice.Source != shopbrain.BookingHistory || len(got.Advice.Refs) != 1 || got.Advice.Refs[0].ID != "september" ||
		got.Version != withComparison.Version+1 || got.PreviousID != withComparison.ID || got.EvidenceID != first.EvidenceID || fallbackCalls != 1 {
		t.Fatalf("history refresh did not use the saved evidence and new reference: %+v", got)
	}
	if event := current.Events[len(current.Events)-1]; event.Reason != "draft_recalculated" || event.DraftVersion != got.Version || event.ResultID != got.ID {
		t.Fatalf("history refresh event should refer to the new draft: %+v", event)
	}
}

func TestRecalculateReadsMissingPrintedWithholdingRateFromLegacyEvidence(t *testing.T) {
	store, ctx := testStore(t)
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	persistEvidence := func(schema string, withRate bool) string {
		t.Helper()
		page := fixtureExtractedPage()
		page.Fields["withholding_base"] = Observed{State: ObservationFound, Text: "100.00"}
		page.Fields["withholding"] = Observed{State: ObservationFound, Text: "3.00"}
		if withRate {
			page.Fields["withholding_rate"] = Observed{State: ObservationFound, Text: "3%"}
		}
		id := evidenceKey(job.ID, schema)
		ref := PageRef{FileID: "sample", FileNumber: 1, PageNumber: 1, ReadID: evidenceKey(id, "page")}
		if err := store.putPage(ctx, job.Source.ShopID, ref.ReadID, page); err != nil {
			t.Fatal(err)
		}
		evidence := Evidence{ID: id, Source: job.Source, Schema: schema, Pages: []PageRef{ref}}
		if err := insertMissing(ctx, store.evidenceCollection(), id, evidence); err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldID := persistEvidence("5", false)
	lease, err := store.Claim(ctx, job.Source.ShopID, time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Advance(ctx, lease, oldID, time.Now()); err != nil {
		t.Fatal(err)
	}
	refreshes := 0
	drafter := DraftService{Store: store, Advise: func(_ context.Context, _ string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		return shopbrain.BookingAdvice{Source: shopbrain.BookingRule, Direction: "purchase", Lines: []shopbrain.BookingLine{
			{Code: "500", Side: "D", AmountSatang: bill.TotalSatang}, {Code: "200", Side: "C", AmountSatang: bill.TotalSatang},
		}}, nil
	}, RefreshEvidence: func(_ context.Context, source Source) (string, error) {
		if source != job.Source {
			t.Fatalf("refresh used a different source: %+v", source)
		}
		refreshes++
		return persistEvidence(evidenceSchemaVersion, true), nil
	}}
	worker := NewWorker(store, testProcessor{draft: drafter.Draft})
	run := func() (Job, Draft) {
		t.Helper()
		if ran, err := worker.RunOne(ctx, job.Source.ShopID); !ran || err != nil {
			t.Fatalf("run worker: %t %v", ran, err)
		}
		current, err := store.Get(ctx, job.Source.ShopID, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		draft, err := store.documentDraft(ctx, current, "")
		if err != nil {
			t.Fatal(err)
		}
		return current, draft
	}
	current, draft := run()
	if draft.WHT.State != DraftInformation || draft.WHT.AmountSatang == nil || draft.WHT.BaseSatang == nil || draft.WHT.Rate != nil {
		t.Fatalf("invalid legacy withholding fixture: %+v", draft.WHT)
	}
	if _, err := store.queueRecalculation(ctx, current, draft, "accountant", "", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	current, draft = run()
	if refreshes != 0 || draft.EvidenceID != oldID || draft.WHT.Rate != nil {
		t.Fatalf("history-only refresh read the PDF or invented a rate: calls=%d withholding=%+v", refreshes, draft.WHT)
	}
	if _, err := store.queueRecalculation(ctx, current, draft, "accountant", "", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	latest, newDraft := run()
	if refreshes != 1 || newDraft.PreviousID != draft.ID || newDraft.EvidenceID == oldID || newDraft.WHT.State != DraftReady || newDraft.WHT.Rate == nil || *newDraft.WHT.Rate != 3 {
		t.Fatalf("explicit recalculation did not recover the printed rate: calls=%d evidence=%s withholding=%+v", refreshes, newDraft.EvidenceID, newDraft.WHT)
	}
	for _, want := range []Draft{draft, newDraft} {
		got, err := store.historicDraft(ctx, latest, newDraft, want.Version)
		if err != nil || got.ID != want.ID || got.EvidenceID != want.EvidenceID || (got.WHT.Rate == nil) != (want.WHT.Rate == nil) {
			t.Fatalf("cannot open version %d with its own evidence: %v", want.Version, err)
		}
	}
}

func TestRecalculatingGroupedDraftReusesEvidenceAndKeepsReviewHistory(t *testing.T) {
	store, ctx := testStore(t)
	job, evidenceID := bookingEvidenceFixture(t, store, ctx, "A-01", "B-02")
	lease, err := store.Claim(ctx, job.Source.ShopID, time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Advance(ctx, lease, evidenceID, time.Now()); err != nil {
		t.Fatal(err)
	}
	var ruleRevision int64 = 1
	var decisions []string
	var dates []string
	drafter := DraftService{Store: store, Advise: func(_ context.Context, _ string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		decisions = append(decisions, bill.Number)
		dates = append(dates, bill.Date)
		if ruleRevision == 3 {
			return shopbrain.BookingAdvice{}, fmt.Errorf("knowledge fixture unavailable")
		}
		return shopbrain.BookingAdvice{Source: shopbrain.BookingRule,
			Rules: []shopbrain.BookingRuleRef{{ID: "rule-fixture", Revision: ruleRevision}},
			Lines: []shopbrain.BookingLine{{Code: "500", Side: "D", AmountSatang: 10700}, {Code: "200", Side: "C", AmountSatang: 10700}},
		}, nil
	}}
	worker := NewWorker(store, testProcessor{draft: drafter.Draft})
	run := func() {
		t.Helper()
		if ran, err := worker.RunOne(ctx, "shop-a"); !ran || err != nil {
			t.Fatalf("draft worker: %t %v", ran, err)
		}
	}
	run()
	group, err := store.SetGrouping(ctx, "shop-a", job.ID, 0, [][]int{{1}, {2}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	run()
	run()
	group, err = store.Get(ctx, "shop-a", group.ID)
	if err != nil {
		t.Fatal(err)
	}
	first, second := group.Grouping.Documents[0], group.Grouping.Documents[1]
	base, err := store.documentDraft(ctx, group, second.ID)
	if err != nil || base.Number != "B-02" {
		t.Fatalf("second document: %+v %v", base, err)
	}
	manual := []shopbrain.BookingLine{{Code: "501", Side: "D", AmountSatang: 10700}, {Code: "200", Side: "C", AmountSatang: 10700}}
	if _, err := store.publishReview(ctx, group, base, manual, "reviewer", time.Now()); err != nil {
		t.Fatal(err)
	}
	before, err := store.Get(ctx, "shop-a", group.ID)
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	Handlers{Store: store, Authorize: func(context.Context, string, string) error { return nil },
		ReviewActor: func(context.Context, string) (string, error) { return "accountant", nil },
		Resolve: func(context.Context, string, []string) (map[string]Source, error) {
			return map[string]Source{job.Source.GroupID: job.Source}, nil
		},
	}.Register(router.Group("/billscan/api/v1/booking"))
	doc := "/jobs/" + job.ID + "/documents/" + second.ID
	queue := func(version int64, confirmedDate string, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"shopid":"shop-a","action":"recalculate_draft","expected_version":%d,"confirmed_document_date":%q}`, version, confirmedDate)
		rec := requestBooking(router, "POST", doc+"/actions", "accountant", body)
		if rec.Code != want {
			t.Fatalf("queue expected %d, got %d: %s", want, rec.Code, rec.Body)
		}
	}
	read := func(query string) Draft {
		t.Helper()
		res := requestBooking(router, "GET", doc+"/draft?shopid=shop-a"+query, "accountant", "")
		var draft Draft
		if err := json.Unmarshal(res.Body.Bytes(), &draft); res.Code != http.StatusOK || err != nil {
			t.Fatalf("read draft %q: %d %s %v", query, res.Code, res.Body, err)
		}
		return draft
	}

	ruleRevision = 2
	queue(1, "2026-11-24", http.StatusConflict)
	queue(2, "2026-02-31", http.StatusBadRequest)
	queue(2, "2026-11-24", http.StatusAccepted)
	queue(2, "2026-11-24", http.StatusAccepted)
	queue(2, "2026-11-25", http.StatusConflict)
	if got := read(""); got.Version != 2 || len(decisions) != 2 {
		t.Fatalf("queued recalculation changed a review or reran advice: %+v (%v)", got, decisions)
	}
	reopened := NewStore(store.jobs.Database())
	drafter.Store = reopened
	worker = NewWorker(reopened, testProcessor{draft: drafter.Draft})
	run()
	current := read("")
	if current.Version != 3 || current.ID == base.ID || current.EvidenceID != evidenceID || current.Review != nil ||
		current.Advice.Rules[0].Revision != 2 || len(decisions) != 3 || decisions[2] != "B-02" || dates[2] != "2026-11-24" ||
		current.DateConfirmation == nil || current.DateConfirmation.Actor != "accountant" ||
		current.DocumentDate != "2026-11-24" || current.PrintedDate != "๒๖/๑๑/๒๕๖๙" {
		t.Fatalf("bad new draft or repeated/incorrect input: %+v %v", current, decisions)
	}
	if old := read("&version=2"); old.Version != 2 || old.Review == nil || old.Review.Lines[0].Code != "501" || old.Advice.Rules[0].Revision != 1 {
		t.Fatalf("accountant's reviewed version was lost: %+v", old)
	}
	if original := read("&version=1"); original.ID != base.ID || original.Review != nil || original.Advice.Rules[0].Revision != 1 ||
		original.DateConfirmation != nil || original.DocumentDate != "2026-11-26" {
		t.Fatalf("original advice was changed: %+v", original)
	}
	history := requestBooking(router, "GET", doc+"/draft/versions?shopid=shop-a", "accountant", "")
	var versions []struct{ Version int64 }
	if err := json.Unmarshal(history.Body.Bytes(), &versions); history.Code != http.StatusOK || err != nil || len(versions) != 3 || versions[0].Version != 3 || versions[2].Version != 1 {
		t.Fatalf("history: %d %s %v", history.Code, history.Body, err)
	}
	after, err := store.Get(ctx, "shop-a", job.ID)
	if err != nil || after.Status != StatusCompleted || before.Grouping.Version != after.Grouping.Version {
		t.Fatalf("invalid published job: %+v %v", after, err)
	}
	other, err := store.documentDraft(ctx, after, first.ID)
	if err != nil || other.Version != 1 || other.Number != "A-01" {
		t.Fatalf("sibling draft changed: %+v %v", other, err)
	}
	if _, _, err := store.reserveSave(ctx, before, base, SaveAttempt{DocumentID: second.ID}); err != ErrVersionConflict {
		t.Fatalf("a stale sibling draft could get reserved for save: %v", err)
	}

	ruleRevision = 3
	queue(3, "", http.StatusAccepted)
	clock := time.Now().Add(time.Second)
	worker.now = func() time.Time { return clock }
	for range maxStageAttempts {
		run()
		clock = clock.Add(time.Minute)
	}
	recovered, err := store.Get(ctx, "shop-a", job.ID)
	if err != nil || recovered.Status != StatusCompleted || recovered.Recalculation != nil ||
		recovered.Events[len(recovered.Events)-1].Reason != "shop_knowledge_unavailable" {
		t.Fatalf("failed recalculation did not release prior draft: %+v %v", recovered, err)
	}
	if active := read(""); active.ID != current.ID || active.Version != current.Version {
		t.Fatalf("failed attempt changed published version: %+v", active)
	}
	ruleRevision = 4
	queue(3, "", http.StatusAccepted)
	run()
	if next := read(""); next.Version != 4 || next.DocumentDate != "2026-11-24" || next.DateConfirmation == nil ||
		next.DateConfirmation.Actor != "accountant" || dates[len(dates)-1] != "2026-11-24" {
		t.Fatalf("recalculation lost a previously confirmed date: %+v (%v)", next, dates)
	}
}

func TestDraftHistoryRejectsUnrelatedEvidence(t *testing.T) {
	source := Source{ShopID: "a", GroupID: "bill"}
	page := PageRef{FileID: "file", FileNumber: 1, PageNumber: 1}
	current := Evidence{Source: source, Pages: []PageRef{page}}
	for _, other := range []Evidence{
		{Source: Source{ShopID: "b", GroupID: "bill"}, Pages: []PageRef{page}},
		{Source: source, Pages: []PageRef{{FileID: "other", FileNumber: 1, PageNumber: 1}}},
		{Source: source, Pages: []PageRef{{FileID: "file", FileNumber: 1, PageNumber: 2}}},
		{Source: source, Pages: []PageRef{page, page}},
		{Source: source},
	} {
		if sameDraftPage(source, current, other) {
			t.Fatalf("accepted unrelated evidence: %+v", other)
		}
	}
}
