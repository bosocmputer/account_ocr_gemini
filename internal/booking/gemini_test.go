package booking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/google/generative-ai-go/genai"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

func TestGeminiIdentifiesInvalidKeyWithoutCheckpointingAnUnreadablePage(t *testing.T) {
	response := &http.Response{StatusCode: http.StatusBadRequest}
	body := []byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID","domain":"googleapis.com"}]}}`)
	failure := geminiReadError(googleapi.CheckResponseWithBody(response, body))
	pages, err := evidenceFileIssue(PageRef{FileID: "fixture"}, failure)
	var processing *ProcessingError
	if len(pages) != 0 || !errors.As(err, &processing) || processing.Code != "gemini_credentials_invalid" || !processing.Retryable {
		t.Fatalf("invalid credentials became an unreadable source: %+v, %v", pages, err)
	}
	other := []byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INVALID_MEDIA"}]}}`)
	failure = geminiReadError(googleapi.CheckResponseWithBody(response, other))
	pages, err = evidenceFileIssue(PageRef{FileID: "fixture"}, failure)
	if err != nil || len(pages) != 1 || pages[0].ErrorCode != "gemini_request_rejected" {
		t.Fatalf("an invalid request should remain visible as a source issue: %+v, %v", pages, err)
	}
}

func TestUnavailableGeminiModelDoesNotBecomeAnUnreadablePage(t *testing.T) {
	failure := geminiReadError(&googleapi.Error{Code: http.StatusNotFound})
	pages, err := evidenceFileIssue(PageRef{FileID: "fixture"}, failure)
	var processing *ProcessingError
	if len(pages) != 0 || !errors.As(err, &processing) || processing.Code != "gemini_model_unavailable" || !processing.Retryable {
		t.Fatalf("unavailable Gemini model became an unreadable source: %+v, %v", pages, err)
	}
}

func TestGeminiOCRUsesStructuredFactsAndReportsProviderLimits(t *testing.T) {
	expected := fixtureExtractedPage()
	modelOutput, err := json.Marshal(struct {
		Fields map[string]Observed `json:"fields"`
	}{expected.Fields})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasSuffix(req.URL.Path, "/models/test-model:generateContent") {
			t.Errorf("unexpected API route: %s", req.URL.Path)
		}
		payload, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.Contains(string(payload), "cmF0ZS1saW1pdA==") {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`))
			return
		}
		for _, name := range []string{"application/json", "seller_tax_id", "inlineData", "application/pdf", "systemInstruction"} {
			if !strings.Contains(string(payload), name) {
				t.Errorf("missing %s in generate request", name)
			}
		}
		if strings.Contains(string(payload), "functionDeclarations") {
			t.Error("OCR unexpectedly gave model a tool")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []any{map[string]any{
				"content":      map[string]any{"parts": []any{map[string]any{"text": string(modelOutput)}}},
				"finishReason": "STOP",
			}},
			"usageMetadata": map[string]int{"promptTokenCount": 101, "candidatesTokenCount": 54, "totalTokenCount": 173},
		})
	}))
	defer server.Close()
	client, err := genai.NewClient(context.Background(), option.WithEndpoint(server.URL), option.WithAPIKey("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ocr := GeminiOCR{client: client, model: "test-model", wait: func(context.Context) error { return nil }}
	result, err := ocr.Extract(context.Background(), Media{Type: "application/pdf", Data: testPDF()})
	if err != nil || result.InputTokens != 101 || result.OutputTokens != 54 || result.TotalTokens != 173 ||
		result.Fields["total"].Text != "107.00" {
		t.Fatalf("wrong OCR evidence: %+v, %v", result, err)
	}
	_, err = ocr.Extract(context.Background(), Media{Type: "application/pdf", Data: []byte("rate-limit")})
	var failure *ProcessingError
	if !errors.As(err, &failure) || failure.Code != "provider_rate_limited" || !failure.Retryable {
		t.Fatalf("429 was not reported as retryable: %v", err)
	}
}

func TestGeminiUsageSurvivesAWorkerRestartAndShowsUnknownCosts(t *testing.T) {
	store, ctx := testStore(t)
	job := submitFixture(t, ctx, store, "shop-a", time.Now())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "limited-model") {
			http.Error(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"lines\":[]}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":15,"candidatesTokenCount":25,"totalTokenCount":140}}`))
	}))
	defer server.Close()
	client, err := genai.NewClient(ctx, option.WithEndpoint(server.URL), option.WithAPIKey("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ocr := GeminiOCR{client: client, model: "test-model", wait: func(context.Context) error { return nil }, UsageStore: store}
	worker := context.WithValue(ctx, workerJobKey{}, job)
	if _, err := ocr.ProposeBooking(worker, shopbrain.BookingBill{}, shopbrain.BookingAdvice{}); err != nil {
		t.Fatal(err)
	}
	ocr.model = "limited-model"
	if _, err := ocr.Extract(worker, Media{Type: "application/pdf", Data: testPDF()}); err == nil {
		t.Fatal("expected a provider rate limit")
	}
	// A worker can stop before it receives a response or records any tokens.
	if _, err := store.beginProviderCall(ctx, job, geminiReadOperation, "limited-model"); err != nil {
		t.Fatal(err)
	}
	reopened := NewStore(store.jobs.Database())
	operations, err := reopened.providerUsage(ctx, job.Source.ShopID, job.ID)
	if err != nil || len(operations) != 2 {
		t.Fatalf("expected both operations on reopen: %+v %v", operations, err)
	}
	proposal, read := operations[0], operations[1]
	if proposal.Operation != geminiProposalOperation || proposal.Model != "test-model" || proposal.Calls != 1 ||
		proposal.CallsWithUsage != 1 || proposal.Unfinished != 0 || proposal.InputTokens != 100 ||
		proposal.CachedInputTokens != 15 || proposal.OutputTokens != 25 || proposal.TotalTokens != 140 {
		t.Fatalf("incorrect durable usage: %+v", proposal)
	}
	if read.Operation != geminiReadOperation || read.Calls != 2 || read.CallsWithUsage != 0 || read.Unfinished != 1 {
		t.Fatalf("unknown costs should remain distinguishable from measured calls: %+v", read)
	}
}

func TestGeminiBookingFallbackSendsOnlyStructuredBillAndAllowedChart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), "rate-limit-fixture") {
			http.Error(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, http.StatusTooManyRequests)
			return
		}
		for _, expected := range []string{"account_code", "amount_satang", "เครื่องใช้", "500", "200"} {
			if !strings.Contains(string(body), expected) {
				t.Errorf("missing %q in the proposal request", expected)
			}
		}
		if strings.Contains(string(body), "secret-tax-id") || strings.Contains(string(body), "journal_id") {
			t.Error("model request contained an unnecessary identifier")
		}
		w.Header().Set("Content-Type", "application/json")
		lines := `{"lines":[{"account_code":"500","side":"D","amount_satang":10700},{"account_code":"200","side":"C","amount_satang":10700}]}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"parts": []any{map[string]any{"text": lines}}}, "finishReason": "STOP",
			}},
			"usageMetadata": map[string]int{"promptTokenCount": 100, "cachedContentTokenCount": 10, "candidatesTokenCount": 40, "totalTokenCount": 152},
		})
	}))
	defer server.Close()
	client, err := genai.NewClient(context.Background(), option.WithEndpoint(server.URL), option.WithAPIKey("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx := context.WithValue(t.Context(), workerJobKey{}, Job{ID: "job-fixture", Stage: StageDraft, Attempt: 2})
	reader := sdkmetric.NewManualReader()
	metrics := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer metrics.Shutdown(ctx)
	i, err := NewInstrumentation(noop.NewTracerProvider(), metrics)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	gemini := GeminiOCR{client: client, model: "test-model", wait: func(context.Context) error { return nil },
		Instrumentation: i, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	bill := shopbrain.BookingBill{Number: "secret-tax-id", SellerTaxID: "secret-tax-id", Description: "เครื่องใช้", TotalSatang: 10700}
	advice := shopbrain.BookingAdvice{Direction: "purchase", Candidates: []shopbrain.CodeName{{Code: "500", Name: "อุปกรณ์"}, {Code: "200", Name: "เจ้าหนี้"}}}
	proposed, err := gemini.ProposeBooking(ctx, bill, advice)
	if err != nil || !applyFallback(&advice, proposed, bill) || len(advice.Lines) != 2 {
		t.Fatalf("fallback did not produce a valid draft: %+v %v", proposed, err)
	}
	var data metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &data); err != nil {
		t.Fatal(err)
	}
	tokens := map[string]int64{}
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "booking.gemini.tokens" {
				for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
					kind, _ := point.Attributes.Value(attribute.Key("booking.token.kind"))
					op, _ := point.Attributes.Value(attribute.Key("gen_ai.operation.name"))
					tokens[op.AsString()+"/"+kind.AsString()] = point.Value
				}
			}
		}
	}
	if len(tokens) != 3 || tokens["propose_booking/input"] != 100 || tokens["propose_booking/output"] != 40 || tokens["propose_booking/total"] != 152 {
		t.Fatalf("unexpected token counters: %v", tokens)
	}

	bill.Description = "rate-limit-fixture"
	if _, err := gemini.ProposeBooking(ctx, bill, advice); err == nil {
		t.Fatal("the provider rate-limit error was lost")
	}
	if strings.Contains(logs.String(), "เครื่องใช้") || strings.Contains(logs.String(), "secret-tax-id") || strings.Contains(logs.String(), bill.Description) {
		t.Fatal("proposal telemetry contained document data")
	}
	var success, failure map[string]any
	decoder := json.NewDecoder(&logs)
	if decoder.Decode(&success) != nil || decoder.Decode(&failure) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		t.Fatal("expected one usage event per provider call")
	}
	for _, event := range []map[string]any{success, failure} {
		if event["msg"] != "booking_gemini_proposal" || event["job_id"] != "job-fixture" ||
			event["stage"] != string(StageDraft) || event["attempt"] != float64(2) || event["model"] != "test-model" {
			t.Fatalf("proposal event lacks correlation: %+v", event)
		}
	}
	if success["usage_recorded"] != true || success["input_tokens"] != float64(100) || success["cached_input_tokens"] != float64(10) ||
		success["output_tokens"] != float64(40) || success["total_tokens"] != float64(152) ||
		failure["usage_recorded"] != false || failure["total_tokens"] != nil {
		t.Fatalf("unexpected usage events: %+v %+v", success, failure)
	}
}

func TestHoldoutMeasuresGeminiUsageWhenGeneratedOutputFails(t *testing.T) {
	readJSON, err := json.Marshal(struct {
		Fields map[string]Observed `json:"fields"`
	}{fixtureExtractedPage().Fields})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), "/9j/AQ==") {
			http.Error(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, http.StatusTooManyRequests)
			return
		}
		usage := map[string]int{"promptTokenCount": 150, "cachedContentTokenCount": 30, "candidatesTokenCount": 70, "totalTokenCount": 230}
		answer := string(readJSON)
		if strings.Contains(string(body), "Propose journal lines") {
			answer = `{"lines":"invalid"}`
			usage = map[string]int{"promptTokenCount": 80, "candidatesTokenCount": 20, "totalTokenCount": 125}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": answer}}}, "finishReason": "STOP"}},
			"usageMetadata": usage,
		})
	}))
	defer server.Close()
	ctx := t.Context()
	client, err := genai.NewClient(ctx, option.WithEndpoint(server.URL), option.WithAPIKey("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	gemini := GeminiOCR{client: client, model: "test-model", wait: func(context.Context) error { return nil }}
	var outcomes []HoldoutObservation
	evaluator := HoldoutEvaluator{Extract: gemini.Extract, Observe: func(outcome HoldoutObservation) { outcomes = append(outcomes, outcome) },
		Drafts: DraftService{Fallback: gemini.ProposeBooking, Advise: func(context.Context, string, shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			return shopbrain.BookingAdvice{Source: shopbrain.BookingNoHistory, Candidates: []shopbrain.CodeName{{Code: "100"}, {Code: "200"}}}, nil
		}},
	}
	report, err := evaluator.Run(ctx, []HoldoutCase{
		{ShopID: "shop", GroupID: "draft-failed", Files: [][]byte{{0xff, 0xd8, 0xff, 0xe0}}},
		{ShopID: "shop", GroupID: "rate-limited", Files: [][]byte{{0xff, 0xd8, 0xff, 1}}},
	}, HoldoutLimits{Pages: 2, Proposals: 1})
	if err != nil || len(outcomes) != 2 || outcomes[0].Failure != "draft_failed" || outcomes[1].Failure != "ocr_failed" {
		t.Fatalf("fixture failure modes were not exercised: %+v, %v", report, err)
	}
	read := HoldoutGeminiOperation{Calls: 2, CallsWithUsage: 1, InputTokens: 150, CachedInputTokens: 30, OutputTokens: 70, TotalTokens: 230}
	proposal := HoldoutGeminiOperation{Calls: 1, CallsWithUsage: 1, InputTokens: 80, OutputTokens: 20, TotalTokens: 125}
	if report.GeminiUsage == nil || report.GeminiUsage.OCR != read || report.GeminiUsage.Proposal != proposal ||
		outcomes[0].GeminiUsage == nil || outcomes[0].GeminiUsage.Proposal != proposal || outcomes[1].GeminiUsage == nil || outcomes[1].GeminiUsage.OCR.CallsWithUsage != 0 {
		t.Fatalf("wrong Gemini call or token counts: %+v", report.GeminiUsage)
	}
}
