package booking

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/gin-gonic/gin"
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
	Handlers{Store: store, Authorize: func(_ context.Context, token, shop string) error {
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
	if rec := requestBooking(router, "POST", "/jobs/status", "shop-b", request); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign caller received state: %d %s", rec.Code, rec.Body)
	}
	old, err := store.sourceStatuses(ctx, "shop-a", []string{"queued"}, map[string]Source{"queued": changed})
	if err != nil || len(old) != 1 || old[0].Status != "not_queued" || old[0].JobID != "" {
		t.Fatalf("the old version leaked into status: %+v %v", old, err)
	}
}
