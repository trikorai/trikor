package cli

import (
	"context"
	"sync"
)

// forEachLimit calls fn(ctx, i) for i in [0,n) using at most limit goroutines.
// It returns the first error; after an error, ctx is cancelled and remaining items are skipped.
func forEachLimit(ctx context.Context, n, limit int, fn func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int)
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
	)
	for range min(limit, n) {
		wg.Go(func() {
			for i := range jobs {
				if ctx.Err() != nil {
					continue // drain without working
				}
				if err := fn(ctx, i); err != nil {
					once.Do(func() { firstErr = err; cancel() })
				}
			}
		})
	}
	for i := range n {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if firstErr == nil && ctx.Err() != nil {
		return context.Cause(ctx) // parent context was cancelled
	}
	return firstErr
}
