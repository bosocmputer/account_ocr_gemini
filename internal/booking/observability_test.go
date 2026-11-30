package booking

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestBookingTraceAndMetricsSurviveWorkerRestart(t *testing.T) {
	store, ctx := testStore(t)
	spans := tracetest.NewSpanRecorder()
	traceProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	reader := sdkmetric.NewManualReader()
	metricProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	instrumentation, err := NewInstrumentation(traceProvider, metricProvider)
	if err != nil {
		t.Fatal(err)
	}
	store.Instrumentation = instrumentation
	router := gin.New()
	Handlers{
		Store: store, Authorize: func(context.Context, string, string) error { return nil },
		Resolve: func(_ context.Context, shop string, groups []string) (map[string]Source, error) {
			return map[string]Source{groups[0]: {ShopID: shop, GroupID: groups[0], Version: fixtureVersion}}, nil
		},
	}.Register(router.Group("/billscan/api/v1/booking"))
	const externalTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	const reqBody = `{"shopid":"shop-a","submission_id":"trace-fixture","groups":[{"group_id":"group-a"}]}`
	req := httptest.NewRequest(http.MethodPost, "/billscan/api/v1/booking/jobs?secret=must-not-export", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer private-fixture-token")
	req.Header.Set("Traceparent", "00-"+externalTrace+"-00f067aa0ba902b7-01")
	req.Header.Set("Tracestate", "private=unneeded")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", response.Code, response.Body)
	}
	var batch Batch
	if err := json.Unmarshal(response.Body.Bytes(), &batch); err != nil || len(batch.Outcomes) != 1 {
		t.Fatalf("batch: %v", err)
	}
	job, err := store.Get(ctx, "shop-a", batch.Outcomes[0].JobID)
	if err != nil || job.Origin == nil || !strings.Contains(job.Origin.TraceParent, externalTrace) {
		t.Fatalf("trace context not saved: %+v %v", job.Origin, err)
	}
	reopened := NewStore(store.jobs.Database())
	reopened.Instrumentation = instrumentation
	failed := false
	w := NewWorker(reopened, testProcessor{
		read: func(context.Context, Source) (string, error) {
			if !failed {
				failed = true
				return "", &ProcessingError{Code: "provider_rate_limited", Retryable: true}
			}
			return "evidence-a", nil
		},
		draft: func(context.Context, Job) (string, error) { return "draft-a", nil },
	})
	run := func() {
		t.Helper()
		if ran, err := w.RunOne(ctx, "shop-a"); !ran || err != nil {
			t.Fatalf("worker: %t %v", ran, err)
		}
	}
	run()
	next, err := reopened.Get(ctx, "shop-a", job.ID)
	if err != nil || next.NextAttemptAt == nil {
		t.Fatalf("retry not scheduled: %+v %v", next, err)
	}
	w.now = func() time.Time { return next.NextAttemptAt.Add(time.Second) }
	run()
	run()
	ended := spans.Ended()
	var server trace.SpanContext
	for _, span := range ended {
		if span.SpanKind() == trace.SpanKindServer {
			server = span.SpanContext()
		}
		values, _ := json.Marshal(span.Attributes())
		if strings.Contains(string(values), "private-fixture-token") || strings.Contains(string(values), "must-not-export") {
			t.Fatalf("span leaked request data: %s", values)
		}
	}
	consumers := 0
	for _, span := range ended {
		if span.SpanKind() == trace.SpanKindConsumer {
			consumers++
			if !server.IsValid() || span.Parent().SpanID() != server.SpanID() || span.SpanContext().TraceID().String() != externalTrace {
				t.Fatalf("worker span is detached: %s %+v", span.Name(), span.Parent())
			}
		}
	}
	if consumers != 3 {
		t.Fatalf("wrong number of worker spans: %d, all spans %d", consumers, len(ended))
	}
	var data metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &data); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			seen[m.Name] = true
		}
	}
	for _, name := range []string{"booking.queue.wait", "booking.stage.duration", "booking.draft.duration", "booking.stage.failures"} {
		if !seen[name] {
			t.Fatalf("missing %s: %v", name, seen)
		}
	}
}
