// rate_limiter.go - Rate limiting to prevent hitting Gemini API limits

package ratelimit

import (
	"context"
	"sync"
	"time"
)

// RateLimiter implements a simple token bucket rate limiter
type RateLimiter struct {
	tokens         int
	maxTokens      int
	refillRate     time.Duration
	lastRefillTime time.Time
	mu             sync.Mutex
}

// NewRateLimiter creates a new rate limiter
// maxTokens: maximum number of concurrent requests
// refillRate: time between token refills
func NewRateLimiter(maxTokens int, refillRate time.Duration) *RateLimiter {
	return &RateLimiter{
		tokens:         maxTokens,
		maxTokens:      maxTokens,
		refillRate:     refillRate,
		lastRefillTime: time.Now(),
	}
}

// Wait blocks until a token is available
func (rl *RateLimiter) Wait() {
	_ = rl.WaitContext(context.Background())
}

// WaitContext reserves one token or returns when the caller is canceled.
func (rl *RateLimiter) WaitContext(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rl.mu.Lock()
		now := time.Now()
		if tokensToAdd := int(now.Sub(rl.lastRefillTime) / rl.refillRate); tokensToAdd > 0 {
			rl.tokens = min(rl.tokens+tokensToAdd, rl.maxTokens)
			rl.lastRefillTime = now
		}
		if rl.tokens > 0 {
			rl.tokens--
			rl.mu.Unlock()
			return nil
		}
		delay := rl.lastRefillTime.Add(rl.refillRate).Sub(now)
		rl.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Global rate limiter for Gemini API
// gemini-2.0-flash-lite: 15 RPM = 1 request per 4 seconds
// Changed to safer settings to prevent 429 errors:
// - Reduced tokens from 15 to 12 (80% capacity for safety buffer)
// - Increased refill interval from 4s to 5s (25% slower but safer)
// This gives ~20% safety margin to handle network latency and burst traffic
var globalRateLimiter = NewRateLimiter(12, 5*time.Second)

// WaitForRateLimit waits if we're hitting rate limits
func WaitForRateLimit() {
	globalRateLimiter.Wait()
}

func WaitForRateLimitContext(ctx context.Context) error {
	return globalRateLimiter.WaitContext(ctx)
}
