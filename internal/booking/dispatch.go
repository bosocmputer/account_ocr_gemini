package booking

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
)

type queueLane uint8

const (
	anyLane queueLane = iota
	interactiveLane
	backgroundLane
)

func (lane queueLane) filter(query bson.M) {
	switch lane {
	case interactiveLane:
		query["interactive"] = true
	case backgroundLane:
		// Existing jobs without the field are also background work.
		query["interactive"] = bson.M{"$ne": true}
	}
}

// Refresh frequently during a busy queue without scanning all due jobs for each page.
const dueShopRefreshInterval = 500 * time.Millisecond

type stageDispatcher struct {
	worker    *Worker
	stage     Stage
	lane      queueLane
	lastShop  string
	shops     []string
	refreshAt time.Time
}

func (d *stageDispatcher) run(ctx context.Context) (bool, error) {
	if len(d.shops) > 0 && d.worker.now().Before(d.refreshAt) {
		if ran, err := d.runInShops(ctx, d.shops); ran || err != nil {
			return ran, err
		}
		// A drained snapshot must not put a newly active shop through the idle wait.
	}
	now := d.worker.now()
	query, cancel := context.WithTimeout(ctx, 5*time.Second)
	results, err := d.worker.store.jobs.Distinct(query, "shopid", dueJobs(now, d.stage, d.lane))
	cancel()
	if err != nil {
		return false, err
	}
	d.shops = d.shops[:0]
	for _, result := range results {
		if shop, ok := result.(string); ok {
			d.shops = append(d.shops, shop)
		}
	}
	slices.Sort(d.shops)
	d.refreshAt = now.Add(dueShopRefreshInterval)
	return d.runInShops(ctx, d.shops)
}

func (d *stageDispatcher) runInShops(ctx context.Context, shops []string) (bool, error) {
	start, found := slices.BinarySearch(shops, d.lastShop)
	if found {
		start++
	}
	for offset := range shops {
		shop := shops[(start+offset)%len(shops)]
		d.lastShop = shop
		if ran, err := d.worker.runStage(ctx, shop, d.stage, d.lane); ran || err != nil {
			return ran, err
		}
	}
	return false, nil
}

// Run reserves one stage slot for an open review and one for background work.
// Each rotates independently through shops and both use the same Gemini limiter.
func (w *Worker) Run(ctx context.Context) {
	var workers sync.WaitGroup
	for _, lane := range []queueLane{interactiveLane, backgroundLane} {
		workers.Go(func() {
			dispatch := stageDispatcher{worker: w, lane: lane}
			dispatch.loop(ctx)
		})
	}
	workers.Wait()
}

func (d *stageDispatcher) loop(ctx context.Context) {
	for ctx.Err() == nil {
		ran, err := d.run(ctx)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			slog.Warn("booking_dispatch_failed")
		} else if ran {
			continue
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}
