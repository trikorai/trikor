package cli

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

func TestForEachLimit(t *testing.T) {
	t.Run("all items run, concurrency bounded", func(t *testing.T) {
		var running, peak, done atomic.Int32
		err := forEachLimit(context.Background(), 50, 4, func(context.Context, int) error {
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			running.Add(-1)
			done.Add(1)
			return nil
		})
		if err != nil || done.Load() != 50 || peak.Load() > 4 {
			t.Errorf("err=%v done=%d peak=%d", err, done.Load(), peak.Load())
		}
	})

	t.Run("first error returned and rest skipped", func(t *testing.T) {
		boom := errors.New("boom")
		var calls atomic.Int32
		err := forEachLimit(context.Background(), 1000, 1, func(_ context.Context, i int) error {
			calls.Add(1)
			if i == 2 {
				return boom
			}
			return nil
		})
		if !errors.Is(err, boom) || calls.Load() != 3 {
			t.Errorf("err=%v calls=%d, want boom after 3 calls", err, calls.Load())
		}
	})

	t.Run("parent cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := forEachLimit(ctx, 5, 2, func(context.Context, int) error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("zero items", func(t *testing.T) {
		if err := forEachLimit(context.Background(), 0, 4, nil); err != nil {
			t.Error(err)
		}
	})
}
