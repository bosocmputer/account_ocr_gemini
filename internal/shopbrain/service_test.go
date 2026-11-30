package shopbrain

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBookingWorkerCanStopWaitingForSharedBrainLoad(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	b := &Brain{GeneratedAt: time.Now()}
	service := NewService(nil)
	var signal sync.Once
	var loads atomic.Int32
	service.Load = func(ctx context.Context, _ string) (*Brain, error) {
		loads.Add(1)
		signal.Do(func() { close(entered) })
		<-release
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return b, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	waiter := make(chan error, 1)
	go func() {
		_, err := service.Brain(ctx, "shop-a", false)
		waiter <- err
	}()
	<-entered
	cancel()
	select {
	case err := <-waiter:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("worker returned %v", err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Error("the canceled worker remained blocked on the shared load")
	}
	close(release)
	if got, err := service.Brain(context.Background(), "shop-a", false); err != nil || got != b || loads.Load() != 1 {
		t.Fatalf("shared load was lost: %+v, %v", got, err)
	}
}
