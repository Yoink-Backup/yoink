package archive_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type blockedListing struct {
	store.Store
	release chan struct{}
	calls   atomic.Int32
}

func (s *blockedListing) List(ctx context.Context, prefix string) ([]store.Object, error) {
	s.calls.Add(1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
		return nil, nil
	}
}

func TestOverlappingListsShareOnlyTheirNamespacesRepositoryScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &blockedListing{release: make(chan struct{})}
		points := archive.Points{Cluster: "lab", Repositories: []archive.Repository{{Bucket: "points"}}, Open: func(_, _ string) (store.Store, error) { return s, nil }}
		start := func(ctx context.Context, namespace string) <-chan error {
			result := make(chan error, 1)
			go func() {
				_, err := points.List(ctx, namespace)
				result <- err
			}()
			synctest.Wait()
			return result
		}
		owner, cancelOwner := context.WithCancel(t.Context())
		waiter, cancelWaiter := context.WithCancel(t.Context())
		first := start(owner, "shop")
		second := start(waiter, "shop")
		third := start(t.Context(), "shop")
		fourth := start(t.Context(), "shop")
		other := start(t.Context(), "catalog")
		if got := s.calls.Load(); got != 2 {
			t.Errorf("two namespaces started %d repository scans", got)
		}
		cancelWaiter()
		if err := <-second; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled waiter: %v", err)
		}
		cancelOwner()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled owner: %v", err)
		}
		synctest.Wait()
		close(s.release)
		if err := <-third; err != nil {
			t.Fatalf("remaining caller: %v", err)
		}
		if err := <-fourth; err != nil {
			t.Fatalf("other remaining caller: %v", err)
		}
		if err := <-other; err != nil {
			t.Fatalf("other namespace: %v", err)
		}
		if got := s.calls.Load(); got != 2 {
			t.Errorf("the scan goes on without the caller who started it: %d scans", got)
		}
	})
}

// A list still being read when its request has to be answered says so, and a later request gets it.
func TestAListThatOutlastsItsRequestIsAskedForAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &blockedListing{release: make(chan struct{})}
		points := archive.Points{Cluster: "lab", Repositories: []archive.Repository{{Bucket: "points"}}, Open: func(_, _ string) (store.Store, error) { return s, nil }}
		started := time.Now()
		if _, err := points.List(t.Context(), "shop"); !errors.Is(err, archive.ErrStillReading) {
			t.Fatalf("a list not read yet: %v", err)
		}
		if waited := time.Since(started); waited >= time.Minute {
			t.Errorf("answered after %v, past the request's limit", waited)
		}
		close(s.release)
		if _, err := points.List(t.Context(), "shop"); err != nil {
			t.Fatal(err)
		}
		if got := s.calls.Load(); got != 1 {
			t.Errorf("%d scans", got)
		}
	})
}
