package copier

import (
	"testing"
	"time"
)

// A part's result over its rounds: what it copied and failed in every round, what it found present in its first and
// what it left in its last; a part that left nothing, or failed, runs no further round, and a round that moved
// nothing ends the pass.
func TestRoundsAddUpEachPartsWork(t *testing.T) {
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	c := &Copier{Now: func() time.Time { now = now.Add(time.Second); return now }}
	c.Deadline = now.Add(time.Hour)
	backlog, calls := 5, map[string]int{}
	parts := []func() (Result, error){
		func() (Result, error) { // a backlog of five, two per round
			calls["backlog"]++
			n := min(2, backlog)
			backlog -= n
			present := 0
			if calls["backlog"] == 1 {
				present = 7
			}
			return Result{Copied: n, Present: present, Deferred: backlog}, nil
		},
		func() (Result, error) { calls["done"]++; return Result{Copied: 1}, nil },
	}
	var errs []error
	got := c.rounds(parts, &errs)
	if want := (Result{Copied: 5, Present: 7}); got[0] != want || calls["backlog"] != 3 {
		t.Fatalf("backlog %+v after %d rounds, want %+v after 3", got[0], calls["backlog"], want)
	}
	if got[1] != (Result{Copied: 1}) || calls["done"] != 1 {
		t.Fatalf("a finished part ran again: %+v, %d", got[1], calls["done"])
	}
	stuck := []func() (Result, error){func() (Result, error) { calls["stuck"]++; return Result{Deferred: 3}, nil }}
	if c.rounds(stuck, &errs); calls["stuck"] != 1 {
		t.Fatalf("a round that moved nothing ran again: %d", calls["stuck"])
	}
}
