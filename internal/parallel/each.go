// Package parallel runs bounded, cancellable work.
package parallel

import (
	"context"
	"errors"
	"sync"
)

// Each runs do for indices 0 through n-1 with at most workers concurrent calls (at least one worker).
// A failure cancels outstanding work. Each waits for all calls and returns the lowest-index
// failure, preferring the underlying error to a cancellation.
func Each(ctx context.Context, n, workers int, do func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make([]error, n)
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(max(workers, 1), max(n, 1)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if errs[i] = do(ctx, i); errs[i] != nil {
					cancel()
				}
			}
		}()
	}
feed:
	for i := range n {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	// Prefer the underlying failure to cancellation observed by another call.
	var canceled error
	for _, err := range errs {
		switch {
		case err == nil:
		case errors.Is(err, context.Canceled):
			if canceled == nil {
				canceled = err
			}
		default:
			return err
		}
	}
	if canceled != nil {
		return canceled
	}
	return ctx.Err()
}
