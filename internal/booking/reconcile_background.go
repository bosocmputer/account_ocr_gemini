package booking

import (
	"context"
	"log/slog"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	saveReconcileInterval = 15 * time.Second
	saveReconcileWindow   = 15 * time.Minute
	saveReconcileLimit    = 20
)

// RunSaveReconciliation reads canonical journals for recent pending saves.
// It never sends an accounting write or retries the original journal POST.
func (h Handlers) RunSaveReconciliation(ctx context.Context) {
	if h.Ledger == nil {
		return
	}
	ticker := time.NewTicker(saveReconcileInterval)
	defer ticker.Stop()
	for {
		if err := h.reconcileDueSaves(ctx, time.Now().UTC()); err != nil && ctx.Err() == nil {
			slog.Warn("booking_background_reconciliation_scan_failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h Handlers) reconcileDueSaves(ctx context.Context, now time.Time) error {
	due := bson.M{"state": SaveAwaiting, "reconcile_after": bson.M{"$lte": now}, "started_at": bson.M{"$gte": now.Add(-saveReconcileWindow)}}
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := h.Store.jobs.Find(lookup, bson.M{"save_attempts": bson.M{"$elemMatch": due}}, options.Find().SetLimit(saveReconcileLimit).
		SetProjection(bson.M{"shopid": 1, "group_id": 1, "source_version": 1, "job_id": 1, "stage": 1, "status": 1, "attempt": 1, "revision": 1, "save_attempts": 1}))
	if err != nil {
		return err
	}
	var jobs []Job
	if err := rows.All(lookup, &jobs); err != nil {
		return err
	}
	cancel()
	remaining := saveReconcileLimit
	for _, job := range jobs {
		for _, attempt := range job.SaveAttempts {
			if remaining == 0 || ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt.State != SaveAwaiting || attempt.ReconcileAfter == nil || attempt.ReconcileAfter.After(now) || attempt.StartedAt.Before(now.Add(-saveReconcileWindow)) {
				continue
			}
			remaining--
			h.reconcileScheduledSave(ctx, job, attempt, now)
		}
	}
	return nil
}

func (h Handlers) reconcileScheduledSave(ctx context.Context, job Job, attempt SaveAttempt, now time.Time) {
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Advance the next check atomically so overlapping workers do not both
	// inspect this attempt. A crash can delay the next check but cannot lose it.
	filter := jobScope(job.Source.ShopID, job.ID)
	filter["save_attempts"] = bson.M{"$elemMatch": bson.M{"save_attempt_id": attempt.ID, "state": SaveAwaiting, "reconcile_after": bson.M{"$lte": now}}}
	checkStart := time.Now().UTC()
	if checkStart.Before(now) {
		checkStart = now
	}
	if !checkStart.Before(attempt.StartedAt.Add(saveReconcileWindow)) {
		return
	}
	result, err := h.Store.jobs.UpdateOne(check, filter, bson.M{"$set": bson.M{"save_attempts.$.reconcile_after": checkStart.Add(saveReconcileInterval)}})
	if err == nil && result.MatchedCount == 1 {
		// Canonical writes may still be settling. Automatically confirm exact
		// matches only; an accountant can request a full mismatch check.
		_, _, err = h.checkLedgerSave(check, job, attempt, "", false, func() (string, error) { return "ระบบ", nil })
	}
	if err != nil && ctx.Err() == nil {
		slog.Warn("booking_background_reconciliation_failed", "job_id", job.ID, "save_attempt_id", attempt.ID)
	}
}
