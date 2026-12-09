package shopbrain

import (
	"context"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const ledgerCheckInterval = 30 * time.Second

type shopCache struct {
	brain      *Brain
	revision   string
	checkedAt  time.Time
	generation uint64
}

// Service builds brains on request and keeps each shop's brain for TTL, so
// repeated page views do not re-read Mongo. Nothing is persisted.
type Service struct {
	Verifier interface {
		Verify(ctx context.Context, token, shopID string) error
	}
	// Load builds a fresh brain; LoadFromMongo in production, a fixture in tests.
	Load func(ctx context.Context, shopID string) (*Brain, error)
	TTL  time.Duration
	// LedgerRevision reads the canonical journal versions when booking is enabled.
	LedgerRevision func(context.Context, string) (string, error)

	mu    sync.Mutex
	cache map[string]shopCache
	sf    singleflight.Group
	now   func() time.Time
}

func NewService(v *OwnerVerifier) *Service {
	return &Service{Verifier: v, Load: LoadFromMongo, TTL: 10 * time.Minute}
}

// LoadFromMongo is the production loader: master data + journals → Build.
func LoadFromMongo(ctx context.Context, shopID string) (*Brain, error) {
	return LoadFromMongoWithApprovals(ctx, shopID, nil)
}

func LoadFromMongoWithApprovals(ctx context.Context, shopID string, approvals JournalApprovals) (*Brain, error) {
	master, errsM, err := LoadMaster(ctx, shopID)
	if err != nil {
		return nil, err
	}
	journals, groups, errsJ, err := loadJournals(ctx, shopID, approvals)
	if err != nil {
		return nil, err
	}
	return Build(master, journals, groups, errsM+errsJ, DefaultOptions(time.Now())), nil
}

// Brain returns the shop's brain, from cache unless refresh is set.
// Concurrent requests for the same shop share one build.
func (s *Service) Brain(ctx context.Context, shopID string, refresh bool) (*Brain, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refresh {
		s.InvalidateShop(shopID)
	}
	for {
		entry := s.cacheEntry(shopID)
		if s.canUse(entry, s.clock()) {
			return entry.brain, nil
		}
		key := shopID + "/" + strconv.FormatUint(entry.generation, 10)
		result := s.sf.DoChan(key, func() (interface{}, error) {
			// A canceled page load must not cancel a build other callers share.
			bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Minute)
			defer cancel()
			return s.refreshShop(bctx, shopID, entry.generation)
		})
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case load := <-result:
			if s.cacheEntry(shopID).generation != entry.generation {
				continue
			}
			if load.Err != nil {
				return nil, load.Err
			}
			return load.Val.(*Brain), nil
		}
	}
}

// InvalidateShop makes the next read rebuild from the ledger. Older builds
// cannot replace the new snapshot even if their I/O finishes later.
func (s *Service) InvalidateShop(shopID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		s.cache = map[string]shopCache{}
	}
	s.cache[shopID] = shopCache{generation: s.cache[shopID].generation + 1}
}

// RecheckLedger bypasses the short revision cache without discarding the
// current graph. Brain rebuilds only if the posted ledger actually changed.
func (s *Service) RecheckLedger(shopID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.cache[shopID]; ok {
		entry.checkedAt = time.Time{}
		s.cache[shopID] = entry
	}
}

func (s *Service) refreshShop(ctx context.Context, shopID string, generation uint64) (*Brain, error) {
	entry := s.cacheEntry(shopID)
	now := s.clock()
	if entry.generation != generation || s.canUse(entry, now) {
		return entry.brain, nil
	}
	revision := ""
	if s.LedgerRevision != nil {
		var err error
		revision, err = s.LedgerRevision(ctx, shopID)
		if err != nil {
			return nil, err
		}
	}
	b := entry.brain
	if b == nil || now.Sub(b.GeneratedAt) >= s.TTL || entry.revision != revision {
		var err error
		b, err = s.Load(ctx, shopID)
		if err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	if s.cache[shopID].generation == generation {
		if s.cache == nil {
			s.cache = map[string]shopCache{}
		}
		s.cache[shopID] = shopCache{brain: b, revision: revision, checkedAt: now, generation: generation}
	}
	s.mu.Unlock()
	return b, nil
}

func (s *Service) cacheEntry(shopID string) shopCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cache[shopID]
}

func (s *Service) canUse(entry shopCache, now time.Time) bool {
	return entry.brain != nil && now.Sub(entry.brain.GeneratedAt) < s.TTL &&
		(s.LedgerRevision == nil || now.Sub(entry.checkedAt) < ledgerCheckInterval)
}

func (s *Service) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}
