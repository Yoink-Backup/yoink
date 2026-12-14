package switchover

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// renewingLeases is a LeaseKeeper that counts renewals; after lostAfter renewals (when above zero), each renewal finds
// the lease held by another run.
type renewingLeases struct {
	mu        sync.Mutex
	renewed   int
	lostAfter int
}

func (l *renewingLeases) Take(context.Context, string, string, string) (string, error) {
	return "", nil
}
func (l *renewingLeases) Release(context.Context, string, string) error { return nil }
func (l *renewingLeases) Renew(context.Context, string, string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lostAfter > 0 && l.renewed >= l.lostAfter {
		return fmt.Errorf("%w: the Lease kube-system/yoink-switchover is held by sw-2 another person", ErrLeaseLost)
	}
	l.renewed++
	return nil
}

func (l *renewingLeases) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.renewed
}

// waitFor polls until done or a few seconds passed.
func waitFor(done func() bool) {
	for end := time.Now().Add(5 * time.Second); !done() && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
}

// A command renews the leases it holds while its steps run, however long one takes, and stops renewing once it ends:
// only a run whose commands all ended lets its leases expire.
func TestACommandRenewsItsLeasesWhileItsStepsRun(t *testing.T) {
	b, f, p, dir := engineBundle(t, enginePlan), &fakeEngine{}, &person{}, t.TempDir()
	leases := &renewingLeases{}
	f.onAct = func(what string) {
		if what == "first" {
			// a step that runs for longer than several renewal intervals
			waitFor(func() bool { return leases.count() >= 3 })
		}
	}
	e := open(t, b, dir, f, p, func(o *Options) {
		o.Bind, o.Leases, o.LeaseRenewEvery = map[string]string{"targetApi": apiKeys(t)}, leases, 2*time.Millisecond
	})
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.Close(time.Second)
	ended := leases.count()
	if ended < 3 {
		t.Fatalf("renewed %d times while the step ran", ended)
	}
	time.Sleep(20 * time.Millisecond)
	if got := leases.count(); got != ended {
		t.Fatalf("renewed %d times after the command ended", got-ended)
	}
}

// A renewal that finds the lease another run's stops the command before its next step: the run never acts on a
// cluster that another run took over. The command's error names the lost lease and who holds it now.
func TestACommandThatLostItsLeaseStopsBeforeItsNextStep(t *testing.T) {
	b, f, p, dir := engineBundle(t, enginePlan), &fakeEngine{}, &person{}, t.TempDir()
	leases := &renewingLeases{lostAfter: 1}
	var errOut syncBuilder
	f.onAct = func(what string) {
		if what == "first" {
			waitFor(func() bool { return strings.Contains(errOut.String(), "the command stops") })
		}
	}
	e := open(t, b, dir, f, p, func(o *Options) {
		o.Bind, o.Leases, o.LeaseRenewEvery, o.Err = map[string]string{"targetApi": apiKeys(t)}, leases, 2*time.Millisecond, &errOut
	})
	err := e.Run(context.Background())
	e.Close(time.Second)
	if !errors.Is(err, ErrLeaseLost) || !strings.Contains(err.Error(), "the cluster of targetApi") || !strings.Contains(err.Error(), "sw-2 another person") {
		t.Fatalf("the run: %v", err)
	}
	if f.called("act once") != 0 {
		t.Fatalf("the step after the lost lease ran: %v", f.calls)
	}
	if j, _ := ReadJournal(dir); j.Outcome == Succeeded {
		t.Fatalf("the run ended %s", j.Outcome)
	}
}

// syncBuilder is a strings.Builder that the lease's renewals write to while the test reads it.
type syncBuilder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuilder) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuilder) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// release-lease gives back a run's leases and leaves the run open: another run may take the clusters meanwhile, and a
// later command of the run takes its leases again where they are free.
func TestReleaseLeasesLeavesTheRunOpen(t *testing.T) {
	b, f, p := engineBundle(t, enginePlan), &fakeEngine{}, &person{}
	target, leases := apiKeys(t), &heldLeases{holder: map[string]string{}}
	given := func(o *Options) { o.Bind, o.Leases = map[string]string{"targetApi": target}, leases }
	dir := t.TempDir()
	if err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Until = "restore" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	run, _ := ReadJournal(dir)
	if leases.holder[target] != run.ID {
		t.Fatalf("the run holds no lease: %v", leases.holder)
	}
	var out strings.Builder
	if err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Command, o.Out = ReleaseLeaseCommand, &out }).ReleaseLeases(context.Background()); err != nil {
		t.Fatal(err)
	}
	j, _ := ReadJournal(dir)
	if leases.holder[target] != "" || len(j.Leases) != 0 || j.Outcome != Stopped || !strings.Contains(out.String(), "release-lease: gave back the lease in the cluster of targetApi") {
		t.Fatalf("after release-lease: holder %v, journal %s %v, said %q", leases.holder, j.Outcome, j.Leases, out.String())
	}
	if err := open(t, b, dir, f, p, given).Run(context.Background()); err != nil {
		t.Fatalf("the run resumed: %v", err)
	}
	if j, _ := ReadJournal(dir); j.Outcome != Succeeded {
		t.Fatalf("the resumed run: %s", j.Outcome)
	}
}
