package booking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestBookingLogsTraceTheSameJobAndBatchAfterWorkerRestart(t *testing.T) {
	store, ctx := testStore(t)
	var log bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&log, nil))
	store.Logger = logger
	router := gin.New()
	Handlers{
		Store: store, Authorize: func(context.Context, string, string) error { return nil },
		Resolve: func(_ context.Context, shop string, groups []string) (map[string]Source, error) {
			return map[string]Source{groups[0]: {ShopID: shop, GroupID: groups[0], Version: fixtureVersion}}, nil
		},
	}.Register(router.Group("/billscan/api/v1/booking"))

	const req = `{"shopid":"shop-a","submission_id":"submission","groups":[{"group_id":"group-a"}]}`
	response := requestBooking(router, "POST", "/jobs", "private-fixture-token", req)
	var batch Batch
	if err := json.Unmarshal(response.Body.Bytes(), &batch); response.Code != http.StatusAccepted || err != nil || len(batch.Outcomes) != 1 {
		t.Fatalf("submission: %d %s %v", response.Code, response.Body, err)
	}
	reopened := NewStore(store.jobs.Database())
	reopened.Logger = logger
	w := NewWorker(reopened, testProcessor{read: func(context.Context, Source) (string, error) {
		return "", errors.New("private-fixture-bill-text")
	}})
	if ran, err := w.RunOne(ctx, "shop-a"); !ran || err != nil {
		t.Fatalf("worker: %t %v", ran, err)
	}
	raw := log.String()
	if strings.Contains(raw, "private-fixture") {
		t.Fatalf("logs disclosed protected input: %s", raw)
	}
	events := []map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row["msg"] == "booking_job_event" {
			events = append(events, row)
		}
	}
	if len(events) != 3 {
		t.Fatalf("expected queued/running/needs_action: %s", raw)
	}
	requestID := events[0]["request_id"]
	for i, row := range events {
		if row["job_id"] != batch.Outcomes[0].JobID || row["batch_id"] != batch.ID ||
			row["sequence"] != float64(i+1) || requestID == nil || requestID == "" || row["request_id"] != requestID {
			t.Fatalf("event was not correlated: %+v", row)
		}
	}
	if events[2]["status"] != string(StatusNeedsAction) || events[2]["reason"] != "processing_failed" || events[2]["stage_ms"] == nil {
		t.Fatalf("failed stage cannot be diagnosed: %+v", events[2])
	}
}

func TestBookingReportsGeminiUsageOnlyForNewReads(t *testing.T) {
	store, ctx := testStore(t)
	var log bytes.Buffer
	store.Logger = slog.New(slog.NewJSONHandler(&log, nil))
	providerCalls := 0
	reader := EvidenceReader{
		Store: store, Model: "test-model",
		Manifest: func(_ context.Context, source Source) (Manifest, error) {
			return Manifest{Source: source, Pages: []BlobPage{{ID: "page-a"}}}, nil
		},
		Fetch: func(context.Context, string, BlobPage) (Media, error) {
			return Media{Type: "image/png", Data: []byte("same-page-content")}, nil
		},
		Extract: func(context.Context, Media) (ExtractedPage, error) {
			providerCalls++
			page := fixtureExtractedPage()
			page.TotalTokens = 155
			return page, nil
		},
	}
	for _, id := range []string{"group-1", "group-2"} {
		job, err := store.Submit(ctx, Source{ShopID: "shop-a", GroupID: id, Version: fixtureVersion}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reader.Read(context.WithValue(ctx, workerJobKey{}, job), job.Source); err != nil {
			t.Fatal(err)
		}
	}
	var usage []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(log.String()), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row["msg"] == "booking_ocr_page" {
			usage = append(usage, row)
		}
	}
	if providerCalls != 1 || len(usage) != 2 || usage[0]["total_tokens"] != float64(155) ||
		usage[0]["reused"] != false || usage[1]["total_tokens"] != float64(0) || usage[1]["reused"] != true ||
		strings.Contains(log.String(), "B-020") {
		t.Fatalf("usage missed actual provider calls, charged a cache hit, or logged OCR text: %s", log.String())
	}
}
