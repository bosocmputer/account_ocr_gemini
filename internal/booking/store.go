package booking

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
)

type Store struct {
	jobs            *mongo.Collection
	batches         *mongo.Collection
	providerCalls   *mongo.Collection
	Logger          *slog.Logger
	Instrumentation *Instrumentation
}

func NewStore(db *mongo.Database) *Store {
	// Lease observation and action revisions need the current queue state.
	jobs := db.Collection("booking_jobs", options.Collection().SetReadPreference(readpref.Primary()))
	return &Store{jobs: jobs, batches: db.Collection("booking_batches"),
		providerCalls: db.Collection("booking_provider_calls", options.Collection().SetReadPreference(readpref.Primary()))}
}

func (s *Store) EnsureIndexes(ctx context.Context) error {
	_, err := s.jobs.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "shopid", Value: 1}, {Key: "group_id", Value: 1}, {Key: "source_version", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
		{Keys: bson.D{{Key: "job_id", Value: 1}}, Options: options.Index().SetUnique(true)},
		{
			Keys: bson.D{{Key: "shopid", Value: 1}, {Key: "save_attempts.docno", Value: 1}},
			Options: options.Index().SetUnique(true).
				SetPartialFilterExpression(bson.M{"save_attempts.docno": bson.M{"$exists": true}}),
		},
		{Keys: bson.D{{Key: "shopid", Value: 1}, {Key: "status", Value: 1}, {Key: "next_attempt_at", Value: 1}}},
		{Keys: bson.D{{Key: "shopid", Value: 1}, {Key: "status", Value: 1}, {Key: "lease_until", Value: 1}}},
		{Keys: bson.D{{Key: "stage", Value: 1}, {Key: "status", Value: 1}, {Key: "next_attempt_at", Value: 1}}},
		{Keys: bson.D{{Key: "stage", Value: 1}, {Key: "status", Value: 1}, {Key: "lease_until", Value: 1}}},
		{Keys: bson.D{{Key: "save_attempts.state", Value: 1}, {Key: "save_attempts.reconcile_after", Value: 1}}},
	})
	if err != nil {
		return err
	}
	_, err = s.batches.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "shopid", Value: 1}, {Key: "submission_id", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "batch_id", Value: 1}}, Options: options.Index().SetUnique(true)},
	})
	if err != nil {
		return err
	}
	_, err = s.providerCalls.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "shopid", Value: 1}, {Key: "job_id", Value: 1}},
	})
	return err
}

func (s *Store) Submit(ctx context.Context, source Source, now time.Time) (Job, error) {
	return s.submit(ctx, source, now, nil, false)
}

func (s *Store) submit(ctx context.Context, source Source, now time.Time, origin *JobOrigin, interactive bool) (Job, error) {
	return s.submitWithReview(ctx, source, now, origin, interactive, nil)
}

func (s *Store) submitWithReview(ctx context.Context, source Source, now time.Time, origin *JobOrigin, interactive bool, review *SourceReview) (Job, error) {
	if !source.valid() {
		return Job{}, ErrInput
	}
	now = now.UTC()
	source.Version = strings.ToLower(source.Version)
	filter := sourceScope(source)
	queued := Job{
		ID: uuid.NewString(), Source: source, Status: StatusQueued, Stage: StageEvidence, Origin: origin,
		Revision: 1, CreatedAt: now, UpdatedAt: now, NextAttemptAt: &now,
		Events: []Event{{Sequence: 1, Stage: StageEvidence, Status: StatusQueued, At: now}},
	}
	if review != nil {
		queued.SourceReview = review
		queued.Events[0].Reason, queued.Events[0].Actor = "source_document_reviewed", review.Actor
	}
	update := bson.M{"$setOnInsert": queued}
	if interactive {
		// Promotion changes future scheduling without advancing the stage or
		// invalidating the lease of a worker already processing this source.
		update["$set"] = bson.M{"interactive": true}
	}
	var actual Job
	opts := options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)
	err := s.jobs.FindOneAndUpdate(ctx, filter, update, opts).Decode(&actual)
	if mongo.IsDuplicateKeyError(err) {
		// Another caller may have inserted the same source between the
		// upsert's search and insert. Apply any promotion to that job.
		err = s.jobs.FindOneAndUpdate(ctx, filter, update, opts.SetUpsert(false)).Decode(&actual)
	}
	if err == nil && actual.ID == queued.ID {
		s.logJobEvent(ctx, actual, queued.Events[0])
	}
	return actual, mapNotFound(err)
}

func (s *Store) FindSource(ctx context.Context, source Source) (Job, error) {
	if !source.valid() {
		return Job{}, ErrInput
	}
	var job Job
	err := s.jobs.FindOne(ctx, sourceScope(source)).Decode(&job)
	return job, mapNotFound(err)
}

func sourceScope(source Source) bson.M {
	return bson.M{"shopid": source.ShopID, "group_id": source.GroupID, "source_version": strings.ToLower(source.Version)}
}

func (s *Store) Get(ctx context.Context, shopID, jobID string) (Job, error) {
	var job Job
	err := s.jobs.FindOne(ctx, jobScope(shopID, jobID)).Decode(&job)
	return job, mapNotFound(err)
}

func (s *Store) Claim(ctx context.Context, shopID string, now time.Time, duration time.Duration) (Lease, error) {
	return s.claim(ctx, shopID, "", anyLane, now, duration)
}

func dueJobs(now time.Time, stage Stage, lane queueLane) bson.M {
	filter := bson.M{"$or": bson.A{
		bson.M{"status": bson.M{"$in": []Status{StatusQueued, StatusRetryWait}}, "next_attempt_at": bson.M{"$lte": now}},
		bson.M{"status": StatusRunning, "lease_until": bson.M{"$lte": now}},
	}}
	if stage != "" {
		filter["stage"] = stage
	} else {
		filter["stage"] = bson.M{"$in": []Stage{StageEvidence, StageDraft}}
	}
	lane.filter(filter)
	return filter
}

func (s *Store) claim(ctx context.Context, shopID string, stage Stage, lane queueLane, now time.Time, duration time.Duration) (Lease, error) {
	if !identifier.MatchString(shopID) || duration < time.Millisecond {
		return Lease{}, ErrInput
	}
	now = now.UTC()
	due := dueJobs(now, stage, lane)
	due["shopid"] = shopID
	sort := bson.D{{Key: "created_at", Value: 1}, {Key: "job_id", Value: 1}}
	// The worker only needs the selected job's full payload after the lease is claimed.
	candidate := options.FindOne().SetSort(sort).SetProjection(bson.M{
		"_id": 0, "job_id": 1, "revision": 1, "stage": 1, "status": 1, "attempt": 1, "next_attempt_at": 1,
	})
	for range 8 {
		var job Job
		if err := s.jobs.FindOne(ctx, due, candidate).Decode(&job); err != nil {
			return Lease{}, mapNotFound(err)
		}
		event := Event{
			Sequence: job.Revision + 1, Stage: job.Stage, Status: StatusRunning,
			Attempt: job.Attempt + 1, At: now,
		}
		if job.Status == StatusRunning {
			event.Reason = "lease_expired"
		}
		filter := jobScope(shopID, job.ID)
		filter["revision"] = job.Revision
		lane.filter(filter)
		update := bson.M{
			"$set":   bson.M{"status": StatusRunning, "updated_at": now, "lease_until": now.Add(duration)},
			"$unset": bson.M{"next_attempt_at": ""},
			"$inc":   bson.M{"revision": 1, "attempt": 1, "stage_attempt": 1},
			"$push":  bson.M{"events": event},
		}
		var claimed Job
		err := s.jobs.FindOneAndUpdate(ctx, filter, update,
			options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&claimed)
		if err == nil {
			var extra []slog.Attr
			if job.NextAttemptAt != nil {
				wait := max(0, now.Sub(*job.NextAttemptAt))
				extra = append(extra, slog.Int64("queue_ms", wait.Milliseconds()))
				s.Instrumentation.queueWait(jobTraceContext(ctx, claimed), claimed, wait)
			}
			s.logJobEvent(ctx, claimed, event, extra...)
		}
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return Lease{Job: claimed}, err
		}
	}
	return Lease{}, ErrContention
}

// Advance attaches a persisted result before changing the stage. Callers
// persist the evidence or draft first and hand in its reference.
func (s *Store) Advance(ctx context.Context, lease Lease, resultID string, now time.Time) error {
	if !identifier.MatchString(resultID) {
		return ErrInput
	}
	switch lease.Job.Stage {
	case StageEvidence:
		return s.transition(ctx, lease, now, StatusCompleted, "", resultID, bson.M{
			"stage": StageDraft, "evidence_id": resultID, "status": StatusQueued,
			"stage_attempt": 0, "next_attempt_at": now.UTC(),
		}, bson.M{"lease_until": ""})
	case StageDraft:
		if recalc := lease.Job.Recalculation; recalc != nil {
			if recalc.HistoryOnly && resultID == recalc.PreviousID {
				return s.transition(ctx, lease, now, StatusCompleted, "booking_history_unchanged", resultID,
					bson.M{"status": StatusCompleted}, bson.M{"lease_until": "", "recalculation": ""})
			}
			if resultID != recalc.DraftID {
				return ErrInput
			}
			draft, err := s.GetDraft(ctx, lease.Job.Source.ShopID, resultID)
			if err != nil {
				return err
			}
			return s.transition(ctx, lease, now, StatusCompleted, "draft_recalculated", resultID, bson.M{
				"draft_heads." + recalc.RootID: resultID, "status": StatusCompleted, "evidence_id": draft.EvidenceID,
			}, bson.M{"lease_until": "", "recalculation": ""})
		}
		return s.transition(ctx, lease, now, StatusCompleted, "", resultID, bson.M{
			"draft_id": resultID, "status": StatusCompleted,
		}, bson.M{"lease_until": ""})
	default:
		return ErrInput
	}
}

func (s *Store) park(ctx context.Context, lease Lease, reason string, now time.Time) error {
	if lease.Job.Recalculation != nil {
		return s.transition(ctx, lease, now, StatusNeedsAction, reason, "", bson.M{
			"status": StatusCompleted,
		}, bson.M{"lease_until": "", "recalculation": ""})
	}
	return s.transition(ctx, lease, now, StatusNeedsAction, reason, "", bson.M{
		"status": StatusNeedsAction,
	}, bson.M{"lease_until": ""})
}

func (s *Store) continueStage(ctx context.Context, lease Lease, reason string, now time.Time) error {
	return s.transition(ctx, lease, now, StatusQueued, reason, "", bson.M{
		"status": StatusQueued, "stage_attempt": 0, "next_attempt_at": now.UTC(),
	}, bson.M{"lease_until": ""})
}

func (s *Store) Defer(ctx context.Context, lease Lease, reason string, now, retryAt time.Time) error {
	if !identifier.MatchString(reason) || retryAt.Sub(now) < time.Millisecond {
		return ErrInput
	}
	return s.transition(ctx, lease, now, StatusRetryWait, reason, "", bson.M{
		"status": StatusRetryWait, "next_attempt_at": retryAt.UTC(),
	}, bson.M{"lease_until": ""})
}

func (s *Store) transition(ctx context.Context, lease Lease, now time.Time, status Status, reason, resultID string, set, unset bson.M) error {
	now = now.UTC()
	job := lease.Job
	filter := leaseScope(lease)
	filter["lease_until"] = bson.M{"$gt": now}
	set["updated_at"] = now
	event := Event{
		Sequence: job.Revision + 1, Stage: job.Stage, Status: status,
		Attempt: job.Attempt, At: now, Reason: reason, ResultID: resultID,
	}
	if recalc := job.Recalculation; recalc != nil {
		event.Actor, event.DocumentID = recalc.Actor, recalc.DocumentID
		event.DraftVersion = recalc.ExpectedVersion
		if status == StatusCompleted && resultID == recalc.DraftID {
			event.DraftVersion++
		}
	}
	update := bson.M{
		"$set":  set,
		"$inc":  bson.M{"revision": 1},
		"$push": bson.M{"events": event},
	}
	if len(unset) != 0 {
		update["$unset"] = unset
	}
	result, err := s.jobs.UpdateOne(ctx, filter, update)
	if err == nil && result.MatchedCount == 0 {
		return ErrLeaseLost
	}
	if err == nil {
		extra := []slog.Attr{slog.Int64("stage_ms", max(0, now.Sub(job.UpdatedAt).Milliseconds()))}
		if job.Stage == StageDraft && status == StatusCompleted && job.Recalculation == nil {
			extra = append(extra, slog.Int64("time_to_draft_ms", max(0, now.Sub(job.CreatedAt).Milliseconds())))
		}
		s.logJobEvent(ctx, job, event, extra...)
		s.Instrumentation.stageFinished(ctx, job, event)
	}
	return err
}

func leaseScope(lease Lease) bson.M {
	job := lease.Job
	filter := jobScope(job.Source.ShopID, job.ID)
	filter["status"] = StatusRunning
	filter["stage"] = job.Stage
	filter["attempt"] = job.Attempt
	filter["revision"] = job.Revision
	return filter
}

func jobScope(shopID, jobID string) bson.M {
	return bson.M{"shopid": shopID, "job_id": jobID}
}

func mapNotFound(err error) error {
	if errors.Is(err, mongo.ErrNoDocuments) {
		return ErrNotFound
	}
	return err
}
