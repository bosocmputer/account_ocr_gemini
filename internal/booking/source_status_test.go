package booking

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
)

func TestBookingSourceStatusesDistinguishIntakeAndActualDraftState(t *testing.T) {
	store, ctx := testStore(t)
	mixed, evidenceID := bookingEvidenceFixture(t, store, ctx, "B-01", "B-02")
	lease, err := store.Claim(ctx, "shop-a", time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Advance(ctx, lease, evidenceID, time.Now()); err != nil {
		t.Fatal(err)
	}
	drafter := DraftService{Store: store, Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		t.Error("mixed document reached advice")
		return shopbrain.BookingAdvice{}, nil
	}}
	if ran, err := NewWorker(store, testProcessor{draft: drafter.Draft}).RunOne(ctx, "shop-a"); !ran || err != nil {
		t.Fatalf("draft stage: %t %v", ran, err)
	}
	queued, err := store.Submit(ctx, Source{ShopID: "shop-a", GroupID: "queued", Version: fixtureVersion}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Submit(ctx, Source{ShopID: "shop-b", GroupID: "other-shop", Version: fixtureVersion}, time.Now()); err != nil {
		t.Fatal(err)
	}
	changed := queued.Source
	changed.Version = strings.Repeat("f", 64)
	router := gin.New()
	Handlers{Store: store, ReviewActor: func(context.Context, string) (string, error) { return "accountant", nil }, Authorize: func(_ context.Context, token, shop string) error {
		if token != shop {
			return ErrForbidden
		}
		return nil
	}, Resolve: func(context.Context, string, []string) (map[string]Source, error) {
		return map[string]Source{mixed.Source.GroupID: mixed.Source, queued.Source.GroupID: queued.Source,
			"new":        {ShopID: "shop-a", GroupID: "new", Version: fixtureVersion},
			"other-shop": {ShopID: "shop-b", GroupID: "other-shop", Version: fixtureVersion}}, nil
	}}.Register(router.Group("/billscan/api/v1/booking"))

	request := `{"shopid":"shop-a","group_ids":["` + mixed.Source.GroupID + `","new","queued","other-shop"]}`
	res := requestBooking(router, "POST", "/jobs/status", "shop-a", request)
	var rows []SourceStatus
	if err := json.Unmarshal(res.Body.Bytes(), &rows); res.Code != http.StatusOK || err != nil || len(rows) != 4 {
		t.Fatalf("status lookup: %d %s %v", res.Code, res.Body, err)
	}
	want := []string{DraftGrouping, "not_queued", "queued", "source_not_ready"}
	for i, row := range rows {
		if row.Status != want[i] {
			t.Fatalf("row %d = %+v", i, row)
		}
	}
	if rows[0].JobID != mixed.ID || rows[1].SourceVersion != fixtureVersion || rows[3].JobID != "" || rows[3].SourceVersion != "" {
		t.Fatalf("status lost scope or intake information: %+v", rows)
	}
	if len(rows[0].Documents) != 1 || rows[0].Documents[0].Reason != "multiple_document_headers" {
		t.Fatalf("queue lost the reason that the draft needs attention: %+v", rows[0])
	}
	var controls []struct {
		UnstartedReadRevision int64 `json:"unstarted_read_revision"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &controls); err != nil || controls[2].UnstartedReadRevision != queued.Revision || controls[0].UnstartedReadRevision != 0 {
		t.Fatalf("expected cancel control for only the unread job: %+v, %v", controls, err)
	}
	if _, err := store.Claim(ctx, "shop-a", time.Now(), stageLease); err != nil {
		t.Fatal(err)
	}
	inFlight := requestBooking(router, "POST", "/jobs/status", "shop-a", request)
	controls = nil
	if err := json.Unmarshal(inFlight.Body.Bytes(), &controls); inFlight.Code != http.StatusOK || err != nil || len(controls) != 4 || controls[2].UnstartedReadRevision != 0 {
		t.Fatalf("running work exposed the unused-queue control: %d %s, %v", inFlight.Code, inFlight.Body, err)
	}
	cancelPath := "/jobs/" + queued.ID + "/actions"
	cancelRequest := fmt.Sprintf(`{"shopid":"shop-a","action":"cancel","expected_revision":%d}`, queued.Revision)
	if rec := requestBooking(router, "POST", cancelPath, "shop-a", cancelRequest); rec.Code != http.StatusConflict {
		t.Fatalf("the unread snapshot should not cancel work that started: %d %s", rec.Code, rec.Body)
	}
	if job, err := store.Get(ctx, "shop-a", queued.ID); err != nil || job.Status != StatusRunning {
		t.Fatalf("stale cancellation affected the active read: %s %v", job.Status, err)
	}
	unread, err := store.Submit(ctx, Source{ShopID: "shop-a", GroupID: "new", Version: fixtureVersion}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cancelRequest = fmt.Sprintf(`{"shopid":"shop-a","action":"cancel","expected_revision":%d}`, unread.Revision)
	if rec := requestBooking(router, "POST", "/jobs/"+unread.ID+"/actions", "shop-a", cancelRequest); rec.Code != http.StatusOK {
		t.Fatalf("the unread job should cancel: %d %s", rec.Code, rec.Body)
	}
	if job, err := store.Get(ctx, "shop-a", unread.ID); err != nil || job.Status != StatusCancelled || job.Attempt != 0 {
		t.Fatalf("unused job was not cancelled before OCR: %s %v", job.Status, err)
	}
	if rec := requestBooking(router, "POST", "/jobs/status", "shop-b", request); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign caller received state: %d %s", rec.Code, rec.Body)
	}
	old, err := store.sourceStatuses(ctx, "shop-a", []string{"queued"}, map[string]Source{"queued": changed})
	if err != nil || len(old) != 1 || old[0].Status != "not_queued" || old[0].JobID != "" {
		t.Fatalf("the old version leaked into status: %+v %v", old, err)
	}
}

func TestBookedInvoiceMarkFollowsTheLedgerRule(t *testing.T) {
	document := func(direction, party, number string) []DocumentStatus {
		return []DocumentStatus{{Number: number, Status: DraftReady, direction: direction, partyCode: party}}
	}
	journal := func(docNo, ref string, side int, creditor, number string) LedgerJournal {
		return LedgerJournal{DocNo: docNo, DocumentRef: ref, PartyType: side, Creditor: LedgerParty{Code: creditor}, VAT: []LedgerVAT{{Number: number}}}
	}
	rows := []SourceStatus{
		{GroupID: "copy", Documents: document("purchase", "AP1", "INV-1")},
		{GroupID: "itself", Documents: document("purchase", "AP1", "INV-2")},
		{GroupID: "other-creditor", Documents: document("purchase", "AP2", "INV-1")},
		{GroupID: "sale", Documents: document("sale", "", "INV-3")},
		{GroupID: "sale-with-purchase-number", Documents: document("sale", "", "INV-1")},
		{GroupID: "no-creditor", Documents: document("purchase", "", "INV-1")},
		{GroupID: "saving", Documents: []DocumentStatus{{Number: "INV-1", SaveAttemptID: "save", direction: "purchase", partyCode: "AP1"}}},
	}
	var asked []string
	h := Handlers{TaxInvoiceJournals: func(_ context.Context, shop string, numbers []string) ([]LedgerJournal, error) {
		asked = numbers
		return []LedgerJournal{journal("JV-1", "original", 1, "AP1", "INV-1"), journal("JV-2", "itself", 1, "AP1", "INV-2"), journal("JV-3", "sold", 0, "", "INV-3")}, nil
	}}
	h.markBookedInvoices(context.Background(), "shop-a", rows)
	if strings.Join(asked, " ") != "INV-1 INV-2 INV-3" {
		t.Fatalf("asked for %v", asked)
	}
	want := map[string]string{"copy": "JV-1", "sale": "JV-3"}
	for _, row := range rows {
		if got := row.Documents[0].BookedDocNo; got != want[row.GroupID] {
			t.Errorf("%s: booked as %q, want %q", row.GroupID, got, want[row.GroupID])
		}
	}
	rows[0].Documents[0].BookedDocNo = ""
	h.TaxInvoiceJournals = func(context.Context, string, []string) ([]LedgerJournal, error) { return nil, ErrInput }
	h.markBookedInvoices(context.Background(), "shop-a", rows[:1])
	if rows[0].Documents[0].BookedDocNo != "" {
		t.Fatal("a failed lookup marked a bill")
	}
}

func TestTaxInvoiceLookupStaysInTheShop(t *testing.T) {
	s, ctx := testStore(t)
	ledger := s.jobs.Database().Collection("invoice_test_ledger")
	for _, row := range []bson.M{
		{"shopid": "shop-a", "docno": "JV-1", "documentref": "g", "debtaccounttype": 1, "creditor": bson.M{"code": "AP1"}, "vats": bson.A{bson.M{"vatdocno": "INV-1"}}},
		{"shopid": "shop-b", "docno": "JV-2", "vats": bson.A{bson.M{"vatdocno": "INV-1"}}},
		{"shopid": "shop-a", "docno": "JV-3", "deletedat": time.Now(), "vats": bson.A{bson.M{"vatdocno": "INV-1"}}},
		{"shopid": "shop-a", "docno": "JV-4", "vats": bson.A{bson.M{"vatdocno": "INV-10"}}},
	} {
		if _, err := ledger.InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	got, err := NewJournalReader(ledger).FindByTaxInvoices(ctx, "shop-a", []string{"INV-1"})
	if err != nil || len(got) != 1 || got[0].DocNo != "JV-1" || got[0].Creditor.Code != "AP1" || got[0].PartyType != 1 || got[0].DocumentRef != "g" || got[0].VAT[0].Number != "INV-1" {
		t.Fatalf("invoice lookup: %+v %v", got, err)
	}
}
