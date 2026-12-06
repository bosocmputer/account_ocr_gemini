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
	"go.mongodb.org/mongo-driver/bson"
)

func TestOriginalJournalLinkIsPerDocumentAndUsesCurrentLedgerIdentity(t *testing.T) {
	s, ctx := testStore(t)
	job := submitFixture(t, ctx, s, "shop-a", time.Now())
	evidence := Evidence{ID: "evidence-related", Source: job.Source}
	for i, kind := range []string{"ใบลดหนี้", "หนังสือรับรองการหักภาษี ณ ที่จ่าย", "หลักฐานการโอนเงิน"} {
		page := fixtureExtractedPage()
		page.Fields["document_type"] = Observed{State: ObservationFound, Text: kind}
		page.Fields["document_number"] = Observed{State: ObservationFound, Text: fmt.Sprintf("RELATED-%d", i+1)}
		page.Fields["withholding"] = Observed{State: ObservationFound, Text: "๓๐.๐๐"}
		page.Fields["withholding_base"] = Observed{State: ObservationFound, Text: "๑,๐๐๐.๐๐"}
		if i == 0 {
			for key, value := range map[string]string{"original_invoice_number": "INV-๑๒๓", "original_taxable_base": "๑,๐๐๐.๐๐", "corrected_taxable_base": "๘๐๐.๐๐",
				"adjustment_base": "๒๐๐.๐๐", "adjustment_vat": "๑๔.๐๐", "adjustment_total": "๒๑๔.๐๐"} {
				page.Fields[key] = Observed{State: ObservationFound, Text: value}
			}
		}
		if i == 2 {
			for key, value := range map[string]string{"document_date": "30/11/2569", "payment_reference": "TRX-๑๒๓", "payment_invoice_number": "INV-123",
				"paid_amount": "๑,๐๔๐.๐๐", "total": "1,070.00"} {
				page.Fields[key] = Observed{State: ObservationFound, Text: value}
			}
		}
		ref := PageRef{FileID: "one-pdf", FileNumber: 1, PageNumber: i + 1, ReadID: fmt.Sprintf("page-%d", i+1)}
		if err := s.putPage(ctx, "shop-a", ref.ReadID, page); err != nil {
			t.Fatal(err)
		}
		evidence.Pages = append(evidence.Pages, ref)
	}
	if err := insertMissing(ctx, s.evidenceCollection(), evidence.ID, evidence); err != nil {
		t.Fatal(err)
	}
	lease, err := s.Claim(ctx, "shop-a", time.Now(), stageLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Advance(ctx, lease, evidence.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	drafter := DraftService{Store: s, Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
		t.Fatal("a related document reached independent booking advice")
		return shopbrain.BookingAdvice{}, nil
	}}
	worker := NewWorker(s, testProcessor{draft: drafter.Draft})
	run := func() {
		t.Helper()
		if ran, err := worker.RunOne(ctx, "shop-a"); !ran || err != nil {
			t.Fatalf("draft worker: %t %v", ran, err)
		}
	}
	run()
	grouped, err := s.SetGrouping(ctx, "shop-a", job.ID, 0, [][]int{{1}, {2}, {3}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	run()
	run()
	run()
	first, second, third := grouped.Grouping.Documents[0].ID, grouped.Grouping.Documents[1].ID, grouped.Grouping.Documents[2].ID

	ledger := s.jobs.Database().Collection("fixture_ledger")
	now := time.Now().UTC().Truncate(time.Millisecond)
	paymentDate := time.Date(2026, 11, 29, 17, 0, 0, 0, time.UTC)
	for _, row := range []bson.M{
		{"shopid": "shop-a", "guidfixed": "journal-a", "docno": "PV-100", "docdate": paymentDate.AddDate(0, 0, -3), "updatedat": now, "bookcode": "PV",
			"debtaccounttype": 1, "creditor": bson.M{"code": "V17"},
			"vats": bson.A{bson.M{"vatdocno": "INV-123", "vatbase": 1000.0, "vatrate": 7.0, "vatamount": 70.0}}},
		{"shopid": "shop-a", "guidfixed": "journal-c", "docno": "PV-101", "docdate": now, "updatedat": now, "bookcode": "PV",
			"taxes": bson.A{bson.M{"taxdocno": "RELATED-2", "details": bson.A{bson.M{"taxbase": 1000.0, "taxamount": 30.0}}}}},
		{"shopid": "shop-a", "guidfixed": "pending-journal", "docno": "PV-102", "docdate": now, "updatedat": now, "bookcode": "PV", "documentref": "original-group"},
		{"shopid": "shop-b", "guidfixed": "journal-b", "docno": "PV-100", "docdate": now, "updatedat": now, "bookcode": "PV"},
		{"shopid": "shop-a", "guidfixed": "payment-journal", "docno": "PV-103", "docdate": paymentDate, "exdocrefno": "TRX-123",
			"debtaccounttype": 1, "creditor": bson.M{"code": "V17"},
			"journaldetail": bson.A{bson.M{"debitamount": 1040.0}, bson.M{"creditamount": 1040.0}}},
	} {
		if _, err := ledger.InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	prior, err := s.Submit(ctx, Source{ShopID: "shop-a", GroupID: "original-group", Version: fixtureVersion}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.jobs.UpdateOne(ctx, jobScope("shop-a", prior.ID), bson.M{"$set": bson.M{
		"save_attempts": []SaveAttempt{{DocNo: "PV-102", State: SaveAwaiting}},
	}}); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	Handlers{Store: s, Authorize: func(context.Context, string, string) error { return nil },
		ReviewActor: func(context.Context, string) (string, error) { return "accountant", nil },
		Resolve: func(context.Context, string, []string) (map[string]Source, error) {
			return map[string]Source{job.Source.GroupID: job.Source}, nil
		}, Ledger: NewJournalReader(ledger).FindByNumber, OriginalLedger: NewJournalReader(ledger).FindByID,
		OriginalWithholding: NewJournalReader(ledger).FindWithholdingByID,
		OriginalAdjustment:  NewJournalReader(ledger).FindAdjustmentByID,
		OriginalPayment:     NewJournalReader(ledger).FindPaymentOriginalByID,
		PaymentJournals:     NewJournalReader(ledger).FindPaymentJournals,
	}.Register(router.Group("/billscan/api/v1/booking"))

	path := func(doc string) string { return "/jobs/" + job.ID + "/documents/" + doc }
	selectJournal := func(doc, id, number string, revision int, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"shopid":"shop-a","journal_id":%q,"docno":%q,"expected_version":1,"expected_link_revision":%d}`, id, number, revision)
		res := requestBooking(router, "PUT", path(doc)+"/original-journal", "accountant", body)
		if res.Code != want {
			t.Fatalf("link expected %d, got %d: %s", want, res.Code, res.Body)
		}
	}
	type relatedView struct {
		Status     string `json:"status"`
		NextAction string `json:"next_action"`
		Original   *struct {
			ID       string `json:"journal_id"`
			Revision int    `json:"revision"`
		} `json:"original_journal"`
	}
	read := func(doc string) relatedView {
		t.Helper()
		res := requestBooking(router, "GET", path(doc)+"/draft?shopid=shop-a", "accountant", "")
		var view struct {
			Draft
			Related relatedView `json:"related_document"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &view); res.Code != http.StatusOK || err != nil || view.State != DraftInformation || len(view.Advice.Lines) != 0 {
			t.Fatalf("expected advisory draft: %d %s %v", res.Code, res.Body, err)
		}
		return view.Related
	}
	selectJournal(first, "journal-b", "PV-100", 0, http.StatusNotFound)
	selectJournal(first, "pending-journal", "PV-102", 0, http.StatusConflict)
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": "pending-journal"}, bson.M{"$unset": bson.M{"documentref": ""}}); err != nil {
		t.Fatal(err)
	}
	selectJournal(first, "pending-journal", "PV-102", 0, http.StatusConflict)
	selectJournal(first, "journal-a", "PV-100", 0, http.StatusOK)
	selectJournal(first, "journal-a", "PV-100", 0, http.StatusOK)
	selectJournal(first, "journal-c", "PV-101", 0, http.StatusConflict)
	credit := read(first)
	if credit.Status != "linked" || credit.NextAction != "review_credit_adjustment" || credit.Original == nil || credit.Original.ID != "journal-a" || credit.Original.Revision != 1 {
		t.Fatalf("credit note used an invalid or duplicate link: %+v", credit)
	}
	adjustmentPath := path(first) + "/adjustment-check?shopid=shop-a&link_revision=1"
	preview := requestBooking(router, "GET", adjustmentPath, "accountant", "")
	var amounts adjustmentCheck
	if err := json.Unmarshal(preview.Body.Bytes(), &amounts); preview.Code != http.StatusOK || err != nil || amounts.Status != "consistent" || amounts.Amounts == nil || amounts.Amounts.Total != 21400 {
		t.Fatalf("did not use the linked invoice and selected page's adjustment: %d %s %v", preview.Code, preview.Body, err)
	}
	paymentPath := path(third) + "/payment-check?shopid=shop-a&link_revision=1"
	if beforeLink := requestBooking(router, "GET", paymentPath, "accountant", ""); beforeLink.Code != http.StatusConflict {
		t.Fatalf("could check payment without a linked invoice: %d %s", beforeLink.Code, beforeLink.Body)
	}
	selectJournal(third, "journal-a", "PV-100", 0, http.StatusOK)
	paymentResponse := requestBooking(router, "GET", paymentPath, "accountant", "")
	var payment paymentCheck
	if err := json.Unmarshal(paymentResponse.Body.Bytes(), &payment); paymentResponse.Code != http.StatusOK || err != nil ||
		payment.Status != "matched_journal" || payment.Match == nil || payment.Match.ID != "payment-journal" ||
		payment.Document == nil || payment.Document.Amount == nil || *payment.Document.Amount != 104000 {
		t.Fatalf("did not use the selected proof and the posted payment: %d %s %v", paymentResponse.Code, paymentResponse.Body, err)
	}
	certificate := read(second)
	if certificate.Status != "select_original" || certificate.NextAction != "review_withholding_evidence" || certificate.Original != nil {
		t.Fatalf("second document inherited a link or wrong action: %+v", certificate)
	}
	check := path(second) + "/withholding-check?shopid=shop-a&link_revision=1"
	if beforeLink := requestBooking(router, "GET", check, "accountant", ""); beforeLink.Code != http.StatusConflict {
		t.Fatalf("could compare without a linked journal: %d %s", beforeLink.Code, beforeLink.Body)
	}
	selectJournal(second, "journal-c", "PV-101", 0, http.StatusOK)
	checked := requestBooking(router, "GET", check, "accountant", "")
	var result withholdingCheck
	if err := json.Unmarshal(checked.Body.Bytes(), &result); checked.Code != http.StatusOK || err != nil || result.Status != "consistent" ||
		result.Ledger.Number != "RELATED-2" || result.Fields["withheld"] != "match" {
		t.Fatalf("wire comparison did not use selected document and ledger detail: %d %s %v", checked.Code, checked.Body, err)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": "journal-c"}, bson.M{"$set": bson.M{"updatedat": now.Add(time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	if revised := requestBooking(router, "GET", check, "accountant", ""); revised.Code != http.StatusConflict {
		t.Fatalf("could compare against a stale link: %d %s", revised.Code, revised.Body)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": "journal-a"}, bson.M{"$set": bson.M{"updatedat": now.Add(time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	if changed := read(first); changed.Status != "original_changed" {
		t.Fatalf("revised journal still claims a fresh link: %+v", changed)
	}
	if stale := requestBooking(router, "GET", adjustmentPath, "accountant", ""); stale.Code != http.StatusConflict {
		t.Fatalf("stale journal produced an adjustment preview: %d %s", stale.Code, stale.Body)
	}
	if stale := requestBooking(router, "GET", paymentPath, "accountant", ""); stale.Code != http.StatusConflict {
		t.Fatalf("stale invoice produced a payment preview: %d %s", stale.Code, stale.Body)
	}
	selectJournal(first, "journal-a", "PV-100", 1, http.StatusOK)
	if renewed := read(first); renewed.Status != "linked" || renewed.Original.Revision != 2 {
		t.Fatalf("cannot acknowledge the latest version: %+v", renewed)
	}
	post := requestBooking(router, "POST", path(first)+"/actions", "accountant", `{"shopid":"shop-a","action":"begin_save","expected_version":1,"journal":{}}`)
	if post.Code != http.StatusConflict || post.Body.String() != `{"error":"related_action_required"}` {
		t.Fatalf("could post an independent journal for a linked credit note: %d %s", post.Code, post.Body)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": "journal-a"}, bson.M{"$set": bson.M{"deletedat": now.Add(time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	if deleted := read(first); deleted.Status != "original_missing" {
		t.Fatalf("deleted journal still claims a live link: %+v", deleted)
	}
	saved, err := s.Get(ctx, "shop-a", job.ID)
	if err != nil || len(saved.SaveAttempts) != 0 || saved.Events[len(saved.Events)-1].Actor != "accountant" {
		t.Fatalf("link changed save state or missed audit: %+v %v", saved, err)
	}
}
