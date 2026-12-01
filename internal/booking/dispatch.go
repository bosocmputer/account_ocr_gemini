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

type stageDispatcher struct {
	worker   *Worker
	stage    Stage
	lane     queueLane
	lastShop string
}

func (d *stageDispatcher) run(ctx context.Context) (bool, error) {
	query, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	results, err := d.worker.store.jobs.Distinct(query, "shopid", dueJobs(d.worker.now(), d.stage, d.lane))
	if err != nil {
		return false, err
	}
	shops := make([]string, 0, len(results))
	for _, result := range results {
		if shop, ok := result.(string); ok {
			shops = append(shops, shop)
		}
	}
	if len(shops) == 0 {
		return false, nil
	}
	slices.Sort(shops)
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
