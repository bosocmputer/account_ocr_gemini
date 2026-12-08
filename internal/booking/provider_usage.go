package booking

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/generative-ai-go/genai"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type providerTokens struct {
	Input  int32 `bson:"input"`
	Cached int32 `bson:"cached"`
	Output int32 `bson:"output"`
	Total  int32 `bson:"total"`
}

func observedProviderTokens(usage *genai.UsageMetadata) *providerTokens {
	if usage == nil {
		return nil
	}
	in, cached, out, total := usage.PromptTokenCount, usage.CachedContentTokenCount, usage.CandidatesTokenCount, usage.TotalTokenCount
	if in < 0 || cached < 0 || cached > in || out < 0 || total <= 0 || total < in || total-in < out {
		return nil
	}
	return &providerTokens{Input: in, Cached: cached, Output: out, Total: total}
}

func (s *Store) beginProviderCall(ctx context.Context, job Job, operation, model string) (string, error) {
	id := uuid.NewString()
	_, err := s.providerCalls.InsertOne(ctx, bson.M{
		"_id": id, "shopid": job.Source.ShopID, "job_id": job.ID, "attempt": job.Attempt,
		"operation": operation, "model": model, "started_at": time.Now().UTC(),
	})
	return id, err
}

func (s *Store) finishProviderCall(ctx context.Context, id string, usage *genai.UsageMetadata) error {
	// The same call ID can be written again without counting another call.
	_, err := s.providerCalls.UpdateOne(ctx, bson.M{"_id": id, "finished_at": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"finished_at": time.Now().UTC(), "tokens": observedProviderTokens(usage)}})
	return err
}

type providerOperationUsage struct {
	Operation  string `json:"operation"`
	Model      string `json:"model"`
	Unfinished int    `json:"unfinished_calls"`
	HoldoutGeminiOperation
}

func (s *Store) providerUsage(ctx context.Context, shopID, jobID string) ([]providerOperationUsage, error) {
	cursor, err := s.providerCalls.Find(ctx, bson.M{"shopid": shopID, "job_id": jobID}, options.Find().SetProjection(bson.M{
		"operation": 1, "model": 1, "finished_at": 1, "tokens": 1,
	}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	byOperation := map[[2]string]*providerOperationUsage{}
	for cursor.Next(ctx) {
		var call struct {
			Operation  string          `bson:"operation"`
			Model      string          `bson:"model"`
			FinishedAt time.Time       `bson:"finished_at"`
			Tokens     *providerTokens `bson:"tokens"`
		}
		if err := cursor.Decode(&call); err != nil {
			return nil, err
		}
		key := [2]string{call.Operation, call.Model}
		summary := byOperation[key]
		if summary == nil {
			summary = &providerOperationUsage{Operation: call.Operation, Model: call.Model}
			byOperation[key] = summary
		}
		summary.Calls++
		if call.FinishedAt.IsZero() {
			summary.Unfinished++
		}
		if tokens := call.Tokens; tokens != nil {
			summary.CallsWithUsage++
			summary.InputTokens += int64(tokens.Input)
			summary.CachedInputTokens += int64(tokens.Cached)
			summary.OutputTokens += int64(tokens.Output)
			summary.TotalTokens += int64(tokens.Total)
		}
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	result := make([]providerOperationUsage, 0, len(byOperation))
	for _, summary := range byOperation {
		result = append(result, *summary)
	}
	slices.SortFunc(result, func(a, b providerOperationUsage) int {
		if a.Operation != b.Operation {
			return strings.Compare(a.Operation, b.Operation)
		}
		return strings.Compare(a.Model, b.Model)
	})
	return result, nil
}
