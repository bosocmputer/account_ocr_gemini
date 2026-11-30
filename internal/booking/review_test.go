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

func TestBookingReviewRejectsStaleEditsAndKeepsOriginalAdvice(t *testing.T) {
	s, ctx := testStore(t)
	job, evidenceID := bookingEvidenceFixture(t, s, ctx, "B-01")
	lease, err := s.Claim(ctx, job.Source.ShopID, time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(ctx, lease, evidenceID, time.Now()); err != nil {
		t.Fatal(err)
	}
	drafter := DraftService{Store: s, Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		return shopbrain.BookingAdvice{
			Source: shopbrain.BookingRule, Rules: []shopbrain.BookingRuleRef{{ID: "rule-a", Revision: 2}},
			Lines: []shopbrain.BookingLine{{Code: "500", Side: "D", AmountSatang: 10700}, {Code: "200", Side: "C", AmountSatang: 10700}},
		}, nil
	}}
	if ran, err := NewWorker(s, testProcessor{draft: drafter.Draft}).RunOne(ctx, "shop-a"); !ran || err != nil {
		t.Fatalf("produce draft: %t %v", ran, err)
	}

	source := job.Source
	router := gin.New()
	Handlers{
		Store: s,
		Authorize: func(_ context.Context, token, shop string) error {
			if shop != "shop-a" || (token != "reviewer-a" && token != "reviewer-b") {
				return ErrForbidden
			}
			return nil
		},
		Resolve: func(context.Context, string, []string) (map[string]Source, error) {
			return map[string]Source{source.GroupID: source}, nil
		},
		ReviewActor: func(_ context.Context, token string) (string, error) { return token, nil },
		ReviewAccounts: func(_ context.Context, shop string) ([]shopbrain.Account, error) {
			if shop != job.Source.ShopID {
				t.Fatalf("wrong chart: %q", shop)
			}
			main := true
			return []shopbrain.Account{
				{Code: "500", Name: "ค่าบริการ"},
				{Code: "501", Name: "ค่าขนส่ง"},
				{Code: "200", Name: "เจ้าหนี้"},
				{Code: "HEADER", Name: "ค่าใช้จ่าย", IsMain: &main},
			}, nil
		},
	}.Register(router.Group("/billscan/api/v1/booking"))

	prefix := "/jobs/" + job.ID
	var initial Draft
	response := requestBooking(router, "GET", prefix+"/draft?shopid=shop-a", "reviewer-a", "")
	if err := json.Unmarshal(response.Body.Bytes(), &initial); response.Code != http.StatusOK || err != nil || initial.DocumentID == "" {
		t.Fatalf("initial draft: %d %s %v", response.Code, response.Body, err)
	}
	path := prefix + "/documents/" + initial.DocumentID + "/draft"
	const valid = `{"shopid":"shop-a","expected_version":1,"lines":[{"account_code":"501","side":"D","amount_satang":10700},{"account_code":"200","side":"C","amount_satang":10700}]}`
	for _, bad := range []string{
		strings.Replace(valid, "501", "wrong-shop", 1),
		strings.Replace(valid, "501", "HEADER", 1),
		strings.Replace(valid, "10700", "10701", 1),
		strings.Replace(valid, "10700", "-1", 1),
	} {
		if rec := requestBooking(router, "PATCH", path, "reviewer-a", bad); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid lines accepted: %d %s", rec.Code, rec.Body)
		}
	}
	if rec := requestBooking(router, "PATCH", path, "outside-shop", valid); rec.Code != http.StatusForbidden {
		t.Fatalf("cross shop edit: %d %s", rec.Code, rec.Body)
	}

	type reply struct {
		actor string
		code  int
		body  string
	}
	replies := make(chan reply, 2)
	for _, actor := range []string{"reviewer-a", "reviewer-b"} {
		go func() {
			rec := requestBooking(router, "PATCH", path, actor, valid)
			replies <- reply{actor, rec.Code, rec.Body.String()}
		}()
	}
	first, second := <-replies, <-replies
	if first.code != http.StatusOK {
		first, second = second, first
	}
	if first.code != http.StatusOK || second.code != http.StatusConflict {
		t.Fatalf("concurrent edits: %+v / %+v", first, second)
	}
	var current Draft
	readback := requestBooking(router, "GET", path+"?shopid=shop-a", "reviewer-b", "")
	if err := json.Unmarshal(readback.Body.Bytes(), &current); readback.Code != http.StatusOK || err != nil ||
		current.Version != 2 || current.Advice.Lines[0].Code != "500" || current.Advice.Rules[0].Revision != 2 ||
		current.Review == nil || current.Review.Lines[0].Code != "501" || current.Review.Lines[0].Name != "ค่าขนส่ง" || current.Review.Actor != first.actor {
		t.Fatalf("wrong draft or review: %d %s %v", readback.Code, readback.Body, err)
	}
	readRoot := requestBooking(router, "GET", prefix+"/draft?shopid=shop-a", "reviewer-a", "")
	if readRoot.Body.String() != readback.Body.String() {
		t.Fatalf("root and document routes disagree: %s / %s", readRoot.Body, readback.Body)
	}
	next := strings.Replace(strings.Replace(valid, `"expected_version":1`, `"expected_version":2`, 1), "501", "500", 1)
	if rec := requestBooking(router, "PATCH", path, "reviewer-b", next); rec.Code != http.StatusOK {
		t.Fatalf("review of current version: %d %s", rec.Code, rec.Body)
	}
	stored, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil {
		t.Fatal(err)
	}
	previous := stored.Events[len(stored.Events)-2]
	latest := stored.Events[len(stored.Events)-1]
	if previous.ResultID != current.Review.ID || previous.Actor != first.actor || previous.DraftVersion != 2 ||
		latest.DraftVersion != 3 || latest.DocumentID != current.DocumentID || latest.Reason != "draft_reviewed" {
		t.Fatalf("missing audit history: %+v / %+v", previous, latest)
	}

	source.Version = strings.Repeat("e", 64)
	nowStale := strings.Replace(valid, `"expected_version":1`, `"expected_version":3`, 1)
	if rec := requestBooking(router, "PATCH", path, "reviewer-b", nowStale); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "source_changed") {
		t.Fatalf("review accepted on replaced source: %d %s", rec.Code, rec.Body)
	}
}
