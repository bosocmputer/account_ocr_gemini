package booking

import (
	"context"
	"log/slog"
	"slices"
	"time"
)

type evidenceDispatcher struct {
	worker   *Worker
	lastShop string
}

func (d *evidenceDispatcher) run(ctx context.Context) (bool, error) {
	query, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	results, err := d.worker.store.jobs.Distinct(query, "shopid", dueJobs(d.worker.now(), StageEvidence))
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
		if ran, err := d.worker.runStage(ctx, shop, StageEvidence); ran || err != nil {
			return ran, err
		}
	}
	return false, nil
}

// RunEvidence rotates through shops with pending OCR work until shutdown.
// Jobs with completed evidence remain queued for the draft processor.
func (w *Worker) RunEvidence(ctx context.Context) {
	dispatch := evidenceDispatcher{worker: w}
	for ctx.Err() == nil {
		ran, err := dispatch.run(ctx)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			slog.Warn("booking_ocr_dispatch_failed")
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
