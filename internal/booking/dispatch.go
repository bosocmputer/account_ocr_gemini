package booking

import (
	"context"
	"log/slog"
	"slices"
	"time"
)

type stageDispatcher struct {
	worker   *Worker
	stage    Stage
	lastShop string
}

func (d *stageDispatcher) run(ctx context.Context) (bool, error) {
	query, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	results, err := d.worker.store.jobs.Distinct(query, "shopid", dueJobs(d.worker.now(), d.stage))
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
		if ran, err := d.worker.runStage(ctx, shop, d.stage); ran || err != nil {
			return ran, err
		}
	}
	return false, nil
}

// Run rotates through shops with eligible evidence or draft work.
func (w *Worker) Run(ctx context.Context) {
	dispatch := stageDispatcher{worker: w}
	for ctx.Err() == nil {
		ran, err := dispatch.run(ctx)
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
