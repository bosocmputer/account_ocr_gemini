package booking

import (
	"context"
	"log/slog"

	"github.com/google/generative-ai-go/genai"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func bookingJobAttributes(job Job) []slog.Attr {
	attrs := []slog.Attr{slog.String("job_id", job.ID)}
	if job.Origin != nil {
		attrs = append(attrs,
			slog.String("batch_id", job.Origin.BatchID),
			slog.String("request_id", job.Origin.RequestID),
		)
	}
	return attrs
}

func (s *Store) logJobEvent(ctx context.Context, job Job, event Event, extra ...slog.Attr) {
	span := trace.SpanFromContext(ctx)
	if span.IsRecording() {
		span.AddEvent("booking.job_event", trace.WithTimestamp(event.At), trace.WithAttributes(
			attribute.String("booking.job_id", job.ID), attribute.String("booking.stage", string(event.Stage)),
			attribute.String("booking.status", string(event.Status)), attribute.String("booking.reason", event.Reason),
			attribute.Int64("booking.sequence", event.Sequence),
		))
		if event.Status == StatusNeedsAction || event.Status == StatusRetryWait || event.Reason == "ledger_mismatch" {
			span.SetStatus(codes.Error, event.Reason)
		}
	}
	if s.Logger == nil {
		return
	}
	fields := append(bookingJobAttributes(job),
		slog.String("stage", string(event.Stage)),
		slog.Bool("interactive", job.Interactive),
		slog.Int64("sequence", event.Sequence),
		slog.Int64("attempt", event.Attempt),
		slog.String("status", string(event.Status)),
		slog.Time("event_at", event.At.UTC()),
	)
	if event.Reason != "" {
		fields = append(fields, slog.String("reason", event.Reason))
	}
	if event.DocumentID != "" {
		fields = append(fields, slog.String("document_id", event.DocumentID))
	}
	if event.DraftVersion > 0 {
		fields = append(fields, slog.Int64("draft_version", event.DraftVersion))
	}
	fields = appendTraceLogFields(fields, ctx, job)
	level := slog.LevelInfo
	if event.Status == StatusNeedsAction || event.Status == StatusRetryWait || event.Reason == "ledger_mismatch" {
		level = slog.LevelWarn
	}
	s.Logger.LogAttrs(ctx, level, "booking_job_event", append(fields, extra...)...)
}

func (s *Store) logIntake(ctx context.Context, origin JobOrigin, outcome Outcome, interactive bool) {
	if s.Logger == nil {
		return
	}
	fields := []slog.Attr{slog.String("batch_id", origin.BatchID), slog.String("request_id", origin.RequestID), slog.Bool("interactive", interactive)}
	if outcome.JobID != "" {
		fields = append(fields, slog.String("job_id", outcome.JobID))
	}
	level := slog.LevelInfo
	if outcome.ErrorCode != "" {
		level = slog.LevelWarn
		fields = append(fields, slog.String("reason", outcome.ErrorCode))
	}
	fields = appendTraceLogFields(fields, ctx, Job{})
	s.Logger.LogAttrs(ctx, level, "booking_intake", fields...)
}

type workerJobKey struct{}

func (ocr *GeminiOCR) logProposalUsage(ctx context.Context, usage *genai.UsageMetadata) {
	if ocr.Logger == nil {
		return
	}
	job, ok := ctx.Value(workerJobKey{}).(Job)
	if !ok {
		return
	}
	fields := append(bookingJobAttributes(job),
		slog.String("stage", string(job.Stage)),
		slog.Int64("attempt", job.Attempt),
		slog.String("model", ocr.model),
		slog.Bool("usage_recorded", usage != nil),
	)
	if usage != nil {
		fields = append(fields,
			slog.Int("input_tokens", int(usage.PromptTokenCount)),
			slog.Int("cached_input_tokens", int(usage.CachedContentTokenCount)),
			slog.Int("output_tokens", int(usage.CandidatesTokenCount)),
			slog.Int("total_tokens", int(usage.TotalTokenCount)),
		)
	}
	ocr.Logger.LogAttrs(ctx, slog.LevelInfo, "booking_gemini_proposal", appendTraceLogFields(fields, ctx, job)...)
}

func (s *Store) logPageUsage(ctx context.Context, reused bool, read ExtractedPage) {
	s.Instrumentation.pageObserved(ctx, reused)
	if s.Logger == nil {
		return
	}
	job, ok := ctx.Value(workerJobKey{}).(Job)
	if !ok {
		return
	}
	fields := append(bookingJobAttributes(job),
		slog.String("stage", string(job.Stage)),
		slog.Int64("attempt", job.Attempt),
		slog.Bool("reused", reused),
		slog.Int("input_tokens", int(read.InputTokens)),
		slog.Int("output_tokens", int(read.OutputTokens)),
		slog.Int("total_tokens", int(read.TotalTokens)),
	)
	fields = appendTraceLogFields(fields, ctx, job)
	s.Logger.LogAttrs(ctx, slog.LevelInfo, "booking_ocr_page", fields...)
}

func appendTraceLogFields(fields []slog.Attr, ctx context.Context, job Job) []slog.Attr {
	span := trace.SpanContextFromContext(ctx)
	if span.IsValid() {
		return append(fields, slog.String("trace_id", span.TraceID().String()), slog.String("span_id", span.SpanID().String()))
	}
	if parent := trace.SpanContextFromContext(jobTraceContext(ctx, job)); parent.IsValid() {
		return append(fields, slog.String("trace_id", parent.TraceID().String()))
	}
	return fields
}
