package booking

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const instrumentationName = "billscan/booking"

type Instrumentation struct {
	tracer      trace.Tracer
	httpTime    metric.Float64Histogram
	queueTime   metric.Float64Histogram
	stageTime   metric.Float64Histogram
	draftTime   metric.Float64Histogram
	failures    metric.Int64Counter
	pages       metric.Int64Counter
	geminiToken metric.Int64Counter
}

func NewInstrumentation(traces trace.TracerProvider, metrics metric.MeterProvider) (*Instrumentation, error) {
	i := &Instrumentation{tracer: traces.Tracer(instrumentationName)}
	meter := metrics.Meter(instrumentationName)
	for _, measure := range []struct {
		name, description string
		instrument        *metric.Float64Histogram
	}{
		{"booking.http.duration", "Duration of a booking API request", &i.httpTime},
		{"booking.queue.wait", "Time a runnable booking stage spent in the queue", &i.queueTime},
		{"booking.stage.duration", "Duration of a booking worker stage attempt", &i.stageTime},
		{"booking.draft.duration", "Time from intake to a completed draft job, including queue and retries", &i.draftTime},
	} {
		h, err := meter.Float64Histogram(measure.name, metric.WithDescription(measure.description), metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(0.025, 0.1, 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600, 1800))
		if err != nil {
			return nil, err
		}
		*measure.instrument = h
	}
	for _, measure := range []struct {
		name, description string
		instrument        *metric.Int64Counter
	}{
		{"booking.stage.failures", "Failed booking stage attempts, including scheduled retries", &i.failures},
		{"booking.ocr.pages", "New page reads or reused page evidence", &i.pages},
		{"booking.gemini.tokens", "Token counts reported by Gemini, separated by token kind", &i.geminiToken},
	} {
		c, err := meter.Int64Counter(measure.name, metric.WithDescription(measure.description))
		if err != nil {
			return nil, err
		}
		*measure.instrument = c
	}
	return i, nil
}

func (i *Instrumentation) traceHTTP(c *gin.Context) {
	route, method := c.FullPath(), c.Request.Method
	ctx := propagation.TraceContext{}.Extract(c.Request.Context(), propagation.HeaderCarrier(c.Request.Header))
	ctx, span := i.tracer.Start(ctx, method+" "+route, trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("http.route", route), attribute.String("http.request.method", method)))
	defer span.End()
	c.Request = c.Request.WithContext(ctx)
	started := time.Now()
	c.Next()
	status := c.Writer.Status()
	code := attribute.Int("http.response.status_code", status)
	span.SetAttributes(code)
	if status >= http.StatusInternalServerError {
		span.SetStatus(codes.Error, "booking service unavailable")
	}
	i.httpTime.Record(ctx, time.Since(started).Seconds(), metric.WithAttributes(attribute.String("http.route", route), code))
}

func traceParent(ctx context.Context) string {
	headers := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, headers)
	return headers.Get("traceparent")
}

func jobTraceContext(ctx context.Context, job Job) context.Context {
	if job.Origin == nil || job.Origin.TraceParent == "" {
		return ctx
	}
	return propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{"traceparent": job.Origin.TraceParent})
}

func (i *Instrumentation) workerSpan(ctx context.Context, job Job) (context.Context, trace.Span) {
	labels := []attribute.KeyValue{
		attribute.String("booking.job_id", job.ID), attribute.String("booking.stage", string(job.Stage)),
		attribute.Int64("booking.attempt", job.Attempt), attribute.Bool("booking.interactive", job.Interactive),
	}
	if job.Origin != nil {
		labels = append(labels, attribute.String("booking.batch_id", job.Origin.BatchID), attribute.String("booking.request_id", job.Origin.RequestID))
	}
	return i.tracer.Start(jobTraceContext(ctx, job), "booking."+string(job.Stage), trace.WithSpanKind(trace.SpanKindConsumer), trace.WithAttributes(labels...))
}

func (i *Instrumentation) queueWait(ctx context.Context, job Job, wait time.Duration) {
	if i != nil {
		i.queueTime.Record(ctx, wait.Seconds(), metric.WithAttributes(attribute.String("booking.stage", string(job.Stage)),
			attribute.Bool("booking.interactive", job.Interactive)))
	}
}

func (i *Instrumentation) stageFinished(ctx context.Context, job Job, event Event) {
	if i == nil {
		return
	}
	labels := metric.WithAttributes(attribute.String("booking.stage", string(event.Stage)), attribute.String("booking.status", string(event.Status)),
		attribute.Bool("booking.interactive", job.Interactive))
	i.stageTime.Record(ctx, max(0, event.At.Sub(job.UpdatedAt)).Seconds(), labels)
	if event.Status == StatusNeedsAction || event.Status == StatusRetryWait {
		i.failures.Add(ctx, 1, labels)
	}
	if event.Stage == StageDraft && event.Status == StatusCompleted && job.Recalculation == nil {
		i.draftTime.Record(ctx, max(0, event.At.Sub(job.CreatedAt)).Seconds(), metric.WithAttributes(attribute.Bool("booking.interactive", job.Interactive)))
	}
}

func (i *Instrumentation) pageObserved(ctx context.Context, reused bool) {
	if i == nil {
		return
	}
	result := "read"
	if reused {
		result = "reused"
	}
	i.pages.Add(ctx, 1, metric.WithAttributes(attribute.String("booking.ocr.result", result)))
}

func (i *Instrumentation) providerUsage(ctx context.Context, operation string, input, output, total int32) {
	if i == nil {
		return
	}
	for _, count := range []struct {
		kind  string
		value int32
	}{{"input", input}, {"output", output}, {"total", total}} {
		if count.value > 0 {
			i.geminiToken.Add(ctx, int64(count.value), metric.WithAttributes(attribute.String("gen_ai.operation.name", operation), attribute.String("booking.token.kind", count.kind)))
		}
	}
}
