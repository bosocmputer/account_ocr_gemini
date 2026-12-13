package booking

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type draftVersion struct {
	Version  int64     `json:"version"`
	Kind     string    `json:"kind"`
	Actor    string    `json:"actor,omitempty"`
	At       time.Time `json:"at,omitzero"`
	draftID  string
	reviewID string
}

func sameDraftPage(source Source, a, b Evidence) bool {
	if a.Source != source || b.Source != source || len(a.Pages) != 1 || len(b.Pages) != 1 {
		return false
	}
	x, y := a.Pages[0], b.Pages[0]
	return x.FileID != "" && x.FileID == y.FileID && x.FileNumber == y.FileNumber && x.PageNumber == y.PageNumber
}

func (s *Store) draftVersions(ctx context.Context, job Job, current Draft) ([]draftVersion, error) {
	var versions []draftVersion
	var bases, reviewIDs []string
	audit := make(map[string]Event)
	for _, event := range job.Events {
		if event.DocumentID == current.DocumentID && event.ResultID != "" {
			audit[event.ResultID] = event
			if event.Reason == "draft_reviewed" {
				reviewIDs = append(reviewIDs, event.ResultID)
			}
		}
	}
	upper := current.Version + 1
	evidenceID := job.EvidenceID
	for id := current.ID; id != ""; {
		base, err := s.GetDraft(ctx, job.Source.ShopID, id)
		if err != nil {
			return nil, err
		}
		if base.Source != job.Source || base.DocumentID != current.DocumentID || base.Version < 1 || base.Version >= upper {
			return nil, ErrNotFound
		}
		// A legacy single-page read can be refreshed during recalculation.
		// Only a predecessor may point at an earlier read of the exact same page.
		if base.EvidenceID != evidenceID {
			if id == current.ID || job.Grouping != nil {
				return nil, ErrNotFound
			}
			newer, err := s.GetEvidence(ctx, job.Source.ShopID, evidenceID)
			if err != nil {
				return nil, err
			}
			older, err := s.GetEvidence(ctx, job.Source.ShopID, base.EvidenceID)
			if err != nil {
				return nil, err
			}
			if !sameDraftPage(job.Source, newer, older) {
				return nil, ErrNotFound
			}
			evidenceID = base.EvidenceID
		}
		kind := "original"
		if base.PreviousID != "" {
			kind = "recalculated"
		}
		event := audit[id]
		versions = append(versions, draftVersion{Version: base.Version, Kind: kind, Actor: event.Actor, At: event.At, draftID: id})
		bases = append(bases, id)
		id, upper = base.PreviousID, base.Version
	}
	if len(reviewIDs) > 0 {
		cursor, err := s.reviewCollection().Find(ctx, bson.M{
			"shopid": job.Source.ShopID, "_id": bson.M{"$in": reviewIDs}, "draft_id": bson.M{"$in": bases},
		}, options.Find().SetProjection(bson.M{"_id": 1, "draft_id": 1, "version": 1, "actor": 1, "at": 1}))
		if err != nil {
			return nil, err
		}
		var reviews []DraftReview
		if err := cursor.All(ctx, &reviews); err != nil {
			return nil, err
		}
		for _, review := range reviews {
			if audit[review.ID].DraftVersion == review.Version {
				versions = append(versions, draftVersion{Version: review.Version, Kind: "reviewed", Actor: review.Actor, At: review.At,
					draftID: review.DraftID, reviewID: review.ID})
			}
		}
	}
	slices.SortFunc(versions, func(a, b draftVersion) int { return cmp.Compare(b.Version, a.Version) })
	return versions, nil
}

func (s *Store) historicDraft(ctx context.Context, job Job, current Draft, version int64) (Draft, error) {
	versions, err := s.draftVersions(ctx, job, current)
	if err != nil {
		return Draft{}, err
	}
	for _, selected := range versions {
		if selected.Version != version {
			continue
		}
		draft, err := s.GetDraft(ctx, job.Source.ShopID, selected.draftID)
		if err != nil || selected.reviewID == "" {
			return draft, err
		}
		review, err := s.draftReview(ctx, draft, selected.reviewID)
		if err != nil {
			return Draft{}, err
		}
		draft.Review, draft.Version = &review, review.Version
		return draft, nil
	}
	return Draft{}, ErrNotFound
}

func (h Handlers) draftHistory(c *gin.Context) {
	shopID := c.Query("shopid")
	if !h.allowed(c, shopID) {
		return
	}
	ctx := c.Request.Context()
	job, err := h.Store.Get(ctx, shopID, c.Param("id"))
	if err != nil {
		writeError(c, err)
		return
	}
	current, err := h.Store.documentDraft(ctx, job, c.Param("document_id"))
	if err != nil {
		writeError(c, err)
		return
	}
	versions, err := h.Store.draftVersions(ctx, job, current)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, versions)
}
