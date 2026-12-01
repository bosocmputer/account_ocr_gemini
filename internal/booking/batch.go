package booking

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const MaxGroups = 500

var ErrSubmissionConflict = errors.New("booking submission ID already used")

type GroupRequest struct {
	GroupID string `bson:"group_id" json:"group_id"`
	Version string `bson:"source_version,omitempty" json:"source_version,omitempty"`
}

type Outcome struct {
	GroupID   string `bson:"group_id" json:"group_id"`
	JobID     string `bson:"job_id,omitempty" json:"job_id,omitempty"`
	ErrorCode string `bson:"error_code,omitempty" json:"error_code,omitempty"`
}

type Batch struct {
	ID           string         `bson:"batch_id" json:"batch_id"`
	ShopID       string         `bson:"shopid" json:"-"`
	SubmissionID string         `bson:"submission_id" json:"submission_id"`
	Groups       []GroupRequest `bson:"groups" json:"-"`
	Outcomes     []Outcome      `bson:"outcomes" json:"outcomes"`
	CreatedAt    time.Time      `bson:"created_at" json:"created_at"`
	Interactive  bool           `bson:"interactive,omitempty" json:"-"`
}

type BatchGroup struct {
	Outcome
	Status string `json:"status"`
	Stage  Stage  `json:"stage,omitempty"`
}

type BatchView struct {
	ID     string         `json:"batch_id"`
	Total  int            `json:"total"`
	Counts map[string]int `json:"counts"`
	Groups []BatchGroup   `json:"groups"`
}

func (s *Store) beginBatch(ctx context.Context, shopID, submissionID string, groups []GroupRequest, interactive bool, now time.Time) (Batch, error) {
	if !identifier.MatchString(shopID) || !identifier.MatchString(submissionID) || len(groups) == 0 || len(groups) > MaxGroups {
		return Batch{}, ErrInput
	}
	groups = slices.Clone(groups)
	seen := make(map[string]bool, len(groups))
	for i, group := range groups {
		if !identifier.MatchString(group.GroupID) || seen[group.GroupID] {
			return Batch{}, ErrInput
		}
		if group.Version != "" && !(Source{ShopID: shopID, GroupID: group.GroupID, Version: group.Version}).valid() {
			return Batch{}, ErrInput
		}
		groups[i].Version = strings.ToLower(group.Version)
		seen[group.GroupID] = true
	}

	filter := bson.M{"shopid": shopID, "submission_id": submissionID}
	proposed := Batch{
		ID: uuid.NewString(), ShopID: shopID, SubmissionID: submissionID,
		Groups: groups, Outcomes: []Outcome{}, CreatedAt: now.UTC(), Interactive: interactive,
	}
	var actual Batch
	err := s.batches.FindOneAndUpdate(ctx, filter, bson.M{"$setOnInsert": proposed},
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&actual)
	if mongo.IsDuplicateKeyError(err) {
		err = s.batches.FindOne(ctx, filter).Decode(&actual)
	}
	if err == nil && !slices.Equal(actual.Groups, groups) {
		return Batch{}, ErrSubmissionConflict
	}
	return actual, mapNotFound(err)
}

func (s *Store) GetBatch(ctx context.Context, shopID, batchID string) (Batch, error) {
	var batch Batch
	err := s.batches.FindOne(ctx, bson.M{"shopid": shopID, "batch_id": batchID}).Decode(&batch)
	return batch, mapNotFound(err)
}

func (s *Store) recordOutcome(ctx context.Context, batch Batch, outcome Outcome) error {
	result, err := s.batches.UpdateOne(ctx, bson.M{
		"shopid": batch.ShopID, "batch_id": batch.ID, "groups.group_id": outcome.GroupID,
		"outcomes.group_id": bson.M{"$ne": outcome.GroupID},
	}, bson.M{"$push": bson.M{"outcomes": outcome}})
	if err == nil && result.MatchedCount == 0 && outcome.ErrorCode != "source_not_ready" {
		_, err = s.batches.UpdateOne(ctx, bson.M{
			"shopid": batch.ShopID, "batch_id": batch.ID,
			"outcomes": bson.M{"$elemMatch": bson.M{"group_id": outcome.GroupID, "error_code": "source_not_ready"}},
		}, bson.M{"$set": bson.M{"outcomes.$": outcome}})
	}
	return err
}

func outcomeByGroup(batch Batch) map[string]Outcome {
	byGroup := make(map[string]Outcome, len(batch.Outcomes))
	for _, outcome := range batch.Outcomes {
		byGroup[outcome.GroupID] = outcome
	}
	return byGroup
}

func (s *Store) BatchStatus(ctx context.Context, shopID, batchID string, offset, limit int) (BatchView, error) {
	if offset < 0 || limit < 1 || limit > MaxGroups {
		return BatchView{}, ErrInput
	}
	batch, err := s.GetBatch(ctx, shopID, batchID)
	if err != nil {
		return BatchView{}, err
	}
	byGroup := outcomeByGroup(batch)
	ids := make([]string, 0, len(batch.Outcomes))
	for _, outcome := range batch.Outcomes {
		if outcome.JobID != "" {
			ids = append(ids, outcome.JobID)
		}
	}
	jobs := make(map[string]Job, len(ids))
	if len(ids) > 0 {
		cursor, err := s.jobs.Find(ctx, bson.M{"shopid": shopID, "job_id": bson.M{"$in": ids}},
			options.Find().SetProjection(bson.M{"job_id": 1, "status": 1, "stage": 1}))
		if err != nil {
			return BatchView{}, err
		}
		defer cursor.Close(ctx)
		for cursor.Next(ctx) {
			var job Job
			if err := cursor.Decode(&job); err != nil {
				return BatchView{}, err
			}
			jobs[job.ID] = job
		}
		if err := cursor.Err(); err != nil {
			return BatchView{}, err
		}
	}
	view := BatchView{ID: batch.ID, Total: len(batch.Groups), Counts: map[string]int{}, Groups: []BatchGroup{}}
	for i, group := range batch.Groups {
		outcome := byGroup[group.GroupID]
		outcome.GroupID = group.GroupID
		item := BatchGroup{Outcome: outcome, Status: "pending_intake"}
		if outcome.ErrorCode != "" {
			item.Status = outcome.ErrorCode
		} else if job, ok := jobs[outcome.JobID]; ok {
			item.Status, item.Stage = string(job.Status), job.Stage
		} else if outcome.JobID != "" {
			item.Status = "job_unavailable"
		}
		view.Counts[item.Status]++
		if i >= offset && i-offset < limit {
			view.Groups = append(view.Groups, item)
		}
	}
	return view, nil
}
