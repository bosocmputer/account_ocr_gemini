package ratelimit

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWaitContextStopsWhenWorkerDeadlineExpires(t *testing.T) {
	limiter := NewRateLimiter(1, time.Hour)
	limiter.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if err := limiter.WaitContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked token wait ignored context: %v", err)
	}
}
