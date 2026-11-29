package copier

import (
	"sync"
	"time"
)

// DefaultObjectWorkers is how many objects the copier seals at once (an archive's batches, a snapshot repository's
// files) when it names no number: each holds at most one part and its sealed copy (about twice repository.PartSize) in
// memory, so these workers bound the memory.
const DefaultObjectWorkers = 4

// DefaultCopyWorkers is how many stored objects the copier copies at once when it names no number. A copy streams its
// object (streamObject), holding a transfer buffer only, and a single stream between regions moves a few MB/s,
// bound by its round trips rather than by the link: many at once fill the link.
const DefaultCopyWorkers = 32

func (c *Copier) objectWorkers() int {
	if c.ObjectWorkers > 0 {
		return c.ObjectWorkers
	}
	return DefaultObjectWorkers
}

func (c *Copier) copyWorkers() int {
	if c.CopyWorkers > 0 {
		return c.CopyWorkers
	}
	return DefaultCopyWorkers
}

// share gives the next part of the pass, of the parts still to run, an equal share of the time left before the
// pass's deadline; a part that needs less leaves the rest to the parts after it.
func (c *Copier) share(parts int) {
	c.over.Store(false)
	if c.Deadline.IsZero() {
		c.until = time.Time{}
		return
	}
	now := c.now()
	left := c.Deadline.Sub(now)
	if left <= 0 || parts < 1 {
		c.until = now
		return
	}
	c.until = now.Add(left / time.Duration(parts))
}

// spent reports whether the current part of the pass has used its share: it starts no more work, which the next
// pass takes. Once spent, it stays so until the next part's share, without reading the clock again.
func (c *Copier) spent() bool {
	if c.over.Load() {
		return true
	}
	if !c.until.IsZero() && !c.now().Before(c.until) {
		c.over.Store(true)
		return true
	}
	return false
}

// each runs do for 0..n-1 on at most workers goroutines and waits for all of them.
func each(n, workers int, do func(i int)) {
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(max(workers, 1), max(n, 1)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				do(i)
			}
		}()
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}
