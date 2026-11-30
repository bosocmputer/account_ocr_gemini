package booking

import (
	"context"
	"log/slog"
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
	if s.Logger == nil {
		return
	}
	fields := append(bookingJobAttributes(job),
		slog.String("stage", string(event.Stage)),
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
	level := slog.LevelInfo
	if event.Status == StatusNeedsAction || event.Status == StatusRetryWait || event.Reason == "ledger_mismatch" {
		level = slog.LevelWarn
	}
	s.Logger.LogAttrs(ctx, level, "booking_job_event", append(fields, extra...)...)
}

func (s *Store) logIntake(ctx context.Context, origin JobOrigin, outcome Outcome) {
	if s.Logger == nil {
		return
	}
	fields := []slog.Attr{slog.String("batch_id", origin.BatchID), slog.String("request_id", origin.RequestID)}
	if outcome.JobID != "" {
		fields = append(fields, slog.String("job_id", outcome.JobID))
	}
	level := slog.LevelInfo
	if outcome.ErrorCode != "" {
		level = slog.LevelWarn
		fields = append(fields, slog.String("reason", outcome.ErrorCode))
	}
	s.Logger.LogAttrs(ctx, level, "booking_intake", fields...)
}

type workerJobKey struct{}

func (s *Store) logPageUsage(ctx context.Context, reused bool, read ExtractedPage) {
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
	s.Logger.LogAttrs(ctx, slog.LevelInfo, "booking_ocr_page", fields...)
}
