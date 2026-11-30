package worker

import (
	"context"
	"sync"
	"time"
)

// batcher gathers the requests the object workers make at about the same time into one broker request of at most max:
// a request waits up to wait for others to join it, so concurrent workers share one check of the seal's run.
type batcher[K comparable, R any] struct {
	max   int
	wait  time.Duration
	flush func(context.Context, []K) (map[K]R, error)

	mu      sync.Mutex
	pending []*batchCall[K, R]
}

type batchCall[K comparable, R any] struct {
	key  K
	done chan struct{}
	res  R
	err  error
}

// do asks for k with the requests that join it within the batcher's wait, and answers what the broker answered for k.
func (b *batcher[K, R]) do(ctx context.Context, k K) (R, error) {
	c := &batchCall[K, R]{key: k, done: make(chan struct{})}
	b.mu.Lock()
	b.pending = append(b.pending, c)
	var full []*batchCall[K, R]
	switch {
	case len(b.pending) >= b.max:
		full, b.pending = b.pending, nil
	case len(b.pending) == 1:
		time.AfterFunc(b.wait, func() {
			b.mu.Lock()
			batch := b.pending
			b.pending = nil
			b.mu.Unlock()
			b.send(ctx, batch)
		})
	}
	b.mu.Unlock()
	if full != nil {
		b.send(ctx, full)
	}
	select {
	case <-c.done:
		return c.res, c.err
	case <-ctx.Done():
		var zero R
		return zero, ctx.Err()
	}
}

// send makes one broker request of the batch and hands each call its answer.
func (b *batcher[K, R]) send(ctx context.Context, batch []*batchCall[K, R]) {
	if len(batch) == 0 {
		return
	}
	keys := make([]K, len(batch))
	for i, c := range batch {
		keys[i] = c.key
	}
	answers, err := b.flush(ctx, keys)
	for _, c := range batch {
		c.res, c.err = answers[c.key], err
		close(c.done)
	}
}
