package switchover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// leaseBeat renews the run's Leases while a command runs, so that they expire only once no command of the run renews
// them (KubernetesLease). A renewal that fails is tried again at the next interval; one that finds a Lease lost
// (ErrLeaseLost) stops the command through lost, as a killed program would stop, so that a run never acts on a cluster
// another run took over.
type leaseBeat struct {
	keeper LeaseKeeper
	run    string
	every  time.Duration
	err    io.Writer
	lost   func(error)

	mu      sync.Mutex
	held    map[string]string // binding name -> its directory
	failing map[string]bool
	stop    chan struct{}
	done    sync.WaitGroup
	stopped bool
}

// renewTimeout bounds one renewal, so that a cluster that does not answer delays the next renewal of the others by
// no more than that.
const renewTimeout = 30 * time.Second

func newLeaseBeat(keeper LeaseKeeper, run string, every time.Duration, err io.Writer, lost func(error)) *leaseBeat {
	if every <= 0 {
		every = DefaultLeaseRenewEvery
	}
	b := &leaseBeat{keeper: keeper, run: run, every: every, err: err, lost: lost, held: map[string]string{}, failing: map[string]bool{},
		stop: make(chan struct{})}
	b.done.Go(b.beat)
	return b
}

// hold renews the Lease in the cluster of a binding from now on.
func (b *leaseBeat) hold(name, dir string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held[name] = dir
}

// drop stops renewing the Lease of a binding, before the run gives it back: a renewal under way ends first, so that
// none finds the Lease gone that the run itself gave back.
func (b *leaseBeat) drop(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.held, name)
}

func (b *leaseBeat) beat() {
	tick := time.NewTicker(b.every)
	defer tick.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-tick.C:
		}
		b.renewAll()
	}
}

func (b *leaseBeat) renewAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for name, dir := range b.held {
		ctx, cancel := context.WithTimeout(context.Background(), renewTimeout)
		err := b.keeper.Renew(ctx, dir, b.run)
		cancel()
		switch {
		case errors.Is(err, ErrLeaseLost):
			delete(b.held, name)
			lost := fmt.Errorf("the lease in the cluster of %s: %w", name, err)
			fmt.Fprintf(b.err, "%v: the command stops\n", lost)
			b.lost(lost)
		case err != nil:
			if !b.failing[name] {
				fmt.Fprintf(b.err, "the lease in the cluster of %s: not renewed, tried again every %s: %v\n", name, b.every, err)
			}
			b.failing[name] = true
		case b.failing[name]:
			fmt.Fprintf(b.err, "the lease in the cluster of %s: renewed again\n", name)
			delete(b.failing, name)
		}
	}
}

// close stops renewing; the Leases still held expire after their duration unless a later command takes them again.
func (b *leaseBeat) close() {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return
	}
	b.stopped = true
	close(b.stop)
	b.mu.Unlock()
	b.done.Wait()
}
