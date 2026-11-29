package worker

import (
	"context"
	"errors"
	"sync"
)

// DefaultObjectWorkers is how many objects of a set a seal or a materialize moves at once when the Job names no number:
// each holds one part and its sealed copy (about twice the part size) in memory, so the workers bound the memory, and
// one object at a time left a step's link mostly idle between its reads and writes.
const DefaultObjectWorkers = 4

// objectWorkers is the Job's number of object workers, at least one.
func (j *Job) objectWorkers() int {
	if j.ObjectWorkers > 0 {
		return j.ObjectWorkers
	}
	return DefaultObjectWorkers
}

// eachObject runs do for 0..n-1 on at most workers goroutines. The first error cancels the rest; of the errors, the one
// of the lowest index is returned, so a failure reads as it did when the objects ran one after the other.
func eachObject(ctx context.Context, n, workers int, do func(ctx context.Context, i int) error) error {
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
	// an object that only saw the cancel is no cause: the one that failed first in index order is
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
