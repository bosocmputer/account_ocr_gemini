package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

type bookingTelemetryProviders struct {
	tracer trace.TracerProvider
	meter  metric.MeterProvider
	stops  []func(context.Context) error
}

func (p *bookingTelemetryProviders) shutdown(ctx context.Context) error {
	var errs []error
	for _, stop := range p.stops {
		errs = append(errs, stop(ctx))
	}
	return errors.Join(errs...)
}

// Let the standard HTTP/protobuf exporters resolve signal endpoints, headers,
// compression and TLS from the process environment. Without an endpoint the
// booking pipeline keeps its normal JSON event logs.
func newBookingTelemetryProviders(ctx context.Context) (*bookingTelemetryProviders, error) {
	common := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) != ""
	traces := common || strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) != ""
	metrics := common || strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")) != ""
	if !traces && !metrics {
		return nil, nil
	}
	res, err := resource.New(ctx, resource.WithAttributes(attribute.String("service.name", "billscan-booking")), resource.WithFromEnv())
	if err != nil {
		return nil, err
	}
	p := &bookingTelemetryProviders{tracer: tracenoop.NewTracerProvider(), meter: metricnoop.NewMeterProvider()}
	if traces {
		exporter, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, err
		}
		opts := []sdktrace.TracerProviderOption{
			sdktrace.WithResource(res),
			sdktrace.WithBatcher(exporter, sdktrace.WithExportTimeout(5*time.Second)),
		}
		if os.Getenv("OTEL_TRACES_SAMPLER") == "" {
			opts = append(opts, sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(0.1))))
		}
		tracer := sdktrace.NewTracerProvider(opts...)
		p.tracer = tracer
		p.stops = append(p.stops, tracer.Shutdown)
	}
	if metrics {
		exporter, err := otlpmetrichttp.New(ctx)
		if err != nil {
			_ = p.shutdown(ctx)
			return nil, err
		}
		meter := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res), sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter)))
		p.meter = meter
		p.stops = append(p.stops, meter.Shutdown)
	}
	return p, nil
}
