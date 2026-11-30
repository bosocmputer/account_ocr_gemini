package booking

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/google/generative-ai-go/genai"
	"google.golang.org/api/option"
)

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

func TestGeminiBookingFallbackSendsOnlyStructuredBillAndAllowedChart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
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
		_ = json.NewEncoder(w).Encode(map[string]any{"candidates": []any{map[string]any{
			"content": map[string]any{"parts": []any{map[string]any{"text": lines}}}, "finishReason": "STOP",
		}}})
	}))
	defer server.Close()
	client, err := genai.NewClient(context.Background(), option.WithEndpoint(server.URL), option.WithAPIKey("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	gemini := GeminiOCR{client: client, model: "test-model", wait: func(context.Context) error { return nil }}
	bill := shopbrain.BookingBill{Number: "secret-tax-id", SellerTaxID: "secret-tax-id", Description: "เครื่องใช้", TotalSatang: 10700}
	advice := shopbrain.BookingAdvice{Direction: "purchase", Candidates: []shopbrain.CodeName{{Code: "500", Name: "อุปกรณ์"}, {Code: "200", Name: "เจ้าหนี้"}}}
	proposed, err := gemini.ProposeBooking(context.Background(), bill, advice)
	if err != nil || !applyFallback(&advice, proposed, bill.TotalSatang) || len(advice.Lines) != 2 {
		t.Fatalf("fallback did not produce a valid draft: %+v %v", proposed, err)
	}
}
