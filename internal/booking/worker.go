package booking

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"go.opentelemetry.io/otel/codes"
)

const (
	maxStageAttempts = 3
	stageTimeout     = 2 * time.Minute
	stageLease       = stageTimeout + 15*time.Second
)

// Processor persists the artifact for a stage before returning its reference.
// Implementations can return an existing artifact for the same version.
type Processor interface {
	Read(ctx context.Context, source Source) (evidenceID string, err error)
	Draft(ctx context.Context, job Job) (draftID string, err error)
}

type ProcessingError struct {
	Code      string
	Retryable bool
}

func (e *ProcessingError) Error() string {
	return e.Code
}

type Worker struct {
	store     *Store
	processor Processor
	now       func() time.Time
}

func NewWorker(store *Store, processor Processor) *Worker {
	return &Worker{store: store, processor: processor, now: time.Now}
}

// RunOne claims and checkpoints one stage. The next stage can be claimed
// by a different process without repeating a completed result.
func (w *Worker) RunOne(ctx context.Context, shopID string) (bool, error) {
	return w.runStage(ctx, shopID, "", anyLane)
}

func (w *Worker) runStage(ctx context.Context, shopID string, stage Stage, lane queueLane) (ran bool, runErr error) {
	lease, err := w.store.claim(ctx, shopID, stage, lane, w.now(), stageLease)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if i := w.store.Instrumentation; i != nil {
		workTrace, span := i.workerSpan(ctx, lease.Job)
		ctx = workTrace
		defer func() {
			if runErr != nil && ctx.Err() == nil {
				span.SetStatus(codes.Error, "booking worker checkpoint failed")
			}
			span.End()
		}()
	}
	defer func() {
		if errors.Is(runErr, ErrLeaseLost) {
			runErr = nil
		}
	}()
	if lease.Job.StageAttempt > maxStageAttempts {
		return true, w.store.park(ctx, lease, "attempt_limit", w.now())
	}

	workCtx, cancel := context.WithTimeout(context.WithValue(ctx, workerJobKey{}, lease.Job), stageTimeout)
	defer cancel()
	if lease.Job.Stage == StageEvidence {
		readCtx, stop := context.WithCancelCause(workCtx)
		defer stop(nil)
		go w.store.watchReadLease(readCtx, lease, stop)
		workCtx = readCtx
	}
	resultID, stageErr := w.process(workCtx, lease.Job)
	if errors.Is(context.Cause(workCtx), ErrLeaseLost) {
		return true, nil
	}
	now := w.now()
	if stageErr == nil && identifier.MatchString(resultID) {
		return true, w.store.Advance(ctx, lease, resultID, now)
	}
	if errors.Is(stageErr, ErrMorePages) {
		return true, w.store.continueStage(ctx, lease, "page_checkpoint", now)
	}
	if errors.Is(stageErr, ErrMoreDrafts) {
		return true, w.store.continueStage(ctx, lease, "document_checkpoint", now)
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	code, retry := stageFailure(workCtx, stageErr)
	if retry && lease.Job.StageAttempt < maxStageAttempts {
		delay := (time.Second * 10) << (lease.Job.StageAttempt - 1)
		delay += rand.N(delay / 2)
		return true, w.store.Defer(ctx, lease, code, now, now.Add(delay))
	}
	return true, w.store.park(ctx, lease, code, now)
}

func (w *Worker) process(ctx context.Context, job Job) (string, error) {
	switch job.Stage {
	case StageEvidence:
		return w.processor.Read(ctx, job.Source)
	case StageDraft:
		return w.processor.Draft(ctx, job)
	default:
		return "", &ProcessingError{Code: "unsupported_stage"}
	}
}

func stageFailure(ctx context.Context, err error) (code string, retry bool) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "stage_timeout", true
	}
	var failure *ProcessingError
	if errors.As(err, &failure) && identifier.MatchString(failure.Code) {
		return failure.Code, failure.Retryable
	}
	if err == nil {
		return "invalid_stage_result", false
	}
	return "processing_failed", false
}
