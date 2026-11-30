package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestBookingTelemetryExportsOTLPHTTP(t *testing.T) {
	var mu sync.Mutex
	paths := map[string]bool{}
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/traces":
			var msg tracepb.ExportTraceServiceRequest
			paths[r.URL.Path] = proto.Unmarshal(body, &msg) == nil && len(msg.ResourceSpans) != 0
		case "/v1/metrics":
			var msg metricspb.ExportMetricsServiceRequest
			paths[r.URL.Path] = proto.Unmarshal(body, &msg) == nil && len(msg.ResourceMetrics) != 0
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	providers, err := newBookingTelemetryProviders(ctx)
	if err != nil || providers == nil {
		t.Fatalf("configure telemetry: %v", err)
	}
	ctx, span := providers.tracer.Tracer("booking-fixture").Start(ctx, "fixture-span")
	count, err := providers.meter.Meter("booking-fixture").Int64Counter("fixture.counter")
	if err != nil {
		t.Fatal(err)
	}
	count.Add(ctx, 1)
	span.End()
	if err := providers.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !paths["/v1/traces"] || !paths["/v1/metrics"] {
		t.Fatalf("telemetry not received: %v", paths)
	}
}
