package booking

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type GroupDocument struct {
	ID      string `bson:"document_id" json:"document_id"`
	Pages   []int  `bson:"pages" json:"pages"` // 1-based ordinals in the job evidence
	DraftID string `bson:"draft_id" json:"-"`
}

type Grouping struct {
	Version   int64           `bson:"version" json:"version"`
	Documents []GroupDocument `bson:"documents" json:"documents"`
}

func (s *Store) SetGrouping(ctx context.Context, shopID, jobID string, expected int64, groups [][]int, now time.Time) (Job, error) {
	job, err := s.Get(ctx, shopID, jobID)
	if err != nil {
		return Job{}, err
	}
	return s.setGrouping(ctx, job, expected, groups, now)
}

func (s *Store) setGrouping(ctx context.Context, job Job, expected int64, groups [][]int, now time.Time) (Job, error) {
	if job.EvidenceID == "" {
		return Job{}, ErrVersionConflict
	}
	evidence, err := s.GetEvidence(ctx, job.Source.ShopID, job.EvidenceID)
	if err != nil {
		return Job{}, err
	}
	if evidence.Source != job.Source {
		return Job{}, ErrNotFound
	}
	documents, err := groupedDocuments(evidence, groups)
	if err != nil {
		return Job{}, err
	}
	var version int64
	if job.Grouping != nil {
		version = job.Grouping.Version
		if sameDocuments(job.Grouping.Documents, documents) {
			return job, nil
		}
	}
	if len(job.SaveAttempts) != 0 {
		return Job{}, ErrSaveLocked
	}
	if expected != version || job.Stage != StageDraft || (job.Status != StatusCompleted && job.Status != StatusNeedsAction) {
		return Job{}, ErrVersionConflict
	}
	filter := jobScope(job.Source.ShopID, job.ID)
	filter["revision"] = job.Revision
	now = now.UTC()
	update := bson.M{
		"$set": bson.M{
			"grouping": Grouping{Version: version + 1, Documents: documents}, "status": StatusQueued,
			"next_attempt_at": now, "updated_at": now, "stage_attempt": 0,
		},
		"$unset": bson.M{"draft_id": ""},
		"$inc":   bson.M{"revision": 1},
		"$push": bson.M{"events": Event{
			Sequence: job.Revision + 1, Stage: StageDraft, Status: StatusQueued,
			Attempt: job.Attempt, At: now, Reason: "grouping_confirmed",
		}},
	}
	var current Job
	err = s.jobs.FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&current)
	if err == nil {
		s.logJobEvent(ctx, current, current.Events[len(current.Events)-1])
	}
	if errors.Is(err, mongo.ErrNoDocuments) {
		current, err = s.Get(ctx, job.Source.ShopID, job.ID)
		if err == nil && current.Grouping != nil && sameDocuments(current.Grouping.Documents, documents) {
			return current, nil
		}
		if err == nil {
			err = ErrVersionConflict
		}
	}
	return current, err
}

func groupedDocuments(evidence Evidence, groups [][]int) ([]GroupDocument, error) {
	total := len(evidence.Pages)
	if len(groups) == 0 || len(groups) > total {
		return nil, ErrInput
	}
	seen := make([]bool, total)
	count := 0
	docs := make([]GroupDocument, 0, len(groups))
	for _, group := range groups {
		if len(group) == 0 {
			return nil, ErrInput
		}
		pages := slices.Clone(group)
		slices.Sort(pages)
		for _, ordinal := range pages {
			if ordinal < 1 || ordinal > total || seen[ordinal-1] {
				return nil, ErrInput
			}
			seen[ordinal-1] = true
			count++
		}
		span, _ := json.Marshal(pages)
		id := evidenceKey(evidence.Source.ShopID, evidence.Source.GroupID, evidence.Source.Version, "pages", string(span))
		docs = append(docs, GroupDocument{ID: id, Pages: pages, DraftID: evidenceKey(evidence.ID, id, draftSchema)})
	}
	if count != total {
		return nil, ErrInput
	}
	slices.SortFunc(docs, func(a, b GroupDocument) int { return a.Pages[0] - b.Pages[0] })
	return docs, nil
}

func sameDocuments(a, b []GroupDocument) bool {
	return slices.EqualFunc(a, b, func(x, y GroupDocument) bool { return x.ID == y.ID })
}
