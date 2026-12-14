package switchover

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// serverCompat answers by the cluster's name (its keys' name): an error for the incompatible ones; it records whom it
// checked.
type serverCompat struct {
	incompatible map[string]bool
	checked      []string
}

func (c *serverCompat) Check(_ context.Context, keys map[string]string, _ bool) (bool, error) {
	c.checked = append(c.checked, keys["name"])
	if c.incompatible[keys["name"]] {
		return false, errors.New("the cluster runs Yoink! 0.24.0, whose CRDs do not take what this yoink writes")
	}
	return true, nil
}

const sourceServer = "source"

// sourceKeys are the source's API binding: the test engine's one server (fakeEngine), named source.
func sourceKeys(t *testing.T) string {
	t.Helper()
	dir := apiKeys(t)
	if err := os.WriteFile(filepath.Join(dir, "name"), []byte(sourceServer), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// reachableAll answers that every cluster answers, as the test's clusters have no address that does.
func reachableAll(o *Options) { o.Reachable = func(context.Context, string) bool { return true } }

// the engine plan with a source API binding, and these phases after verify
func reachPlan(extra string) string {
	plan := strings.Replace(enginePlan, "source: {cluster: a}", "source: {cluster: a, apiBinding: sourceApi}", 1)
	plan = strings.Replace(plan, "  bindings:\n    - {name: targetApi,", "  bindings:\n    - {name: sourceApi, formatRef: kubernetes-api}\n    - {name: targetApi,", 1)
	return plan + extra
}

// A command checks and leases the source only when a step it has left reaches the source: a backup step there, or a
// step that binds the source's API binding. A discard whose steps reach only the target goes on against a source whose
// platform this yoink does not fit, and its journal says why it skipped the source; a remaining step that binds the
// source still stops at the source's check.
func TestACommandChecksTheSourceOnlyWhenAStepLeftReachesIt(t *testing.T) {
	discardTarget := `
    discard:
      steps:
        - {name: switched-off, type: confirm, message: 'Delete the target.'}
`
	discardSource := `
    discard:
      steps:
        - {name: unfence, type: action, actionRef: touch, with: {what: unfenced}, bind: {api: sourceApi}}
`
	for _, tc := range []struct {
		name, phases string
		fails        bool
	}{
		{"a discard that reaches only the target", discardTarget, false},
		{"a discard with a step that binds the source", discardSource, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, f, p, dir := engineBundle(t, reachPlan(tc.phases)), &fakeEngine{}, &person{}, t.TempDir()
			bind := func(o *Options) {
				o.Bind = map[string]string{"targetApi": apiKeys(t), "sourceApi": sourceKeys(t)}
				reachableAll(o)
			}
			if err := open(t, b, dir, f, p, bind).Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			c, leases := &serverCompat{incompatible: map[string]bool{sourceServer: true}}, &leaseLog{gone: map[string]bool{}}
			err := open(t, b, dir, f, p, func(o *Options) { bind(o); o.Compat = c; o.Leases = leases }).Discard(context.Background())
			if tc.fails {
				if err == nil || !strings.Contains(err.Error(), "the cluster of sourceApi: the cluster runs Yoink! 0.24.0") {
					t.Fatalf("the discard: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the discard: %v", err)
			}
			if slices.Contains(c.checked, sourceServer) {
				t.Fatalf("the source was checked: %v", c.checked)
			}
			j, err := ReadJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			var skipped *ClusterCheck
			for i, check := range j.Checks {
				if check.Command == "discard" && check.Binding == "sourceApi" {
					skipped = &j.Checks[i]
				}
			}
			if skipped == nil || skipped.Outcome != "skipped" || skipped.Reason != "no remaining step reaches it" {
				t.Fatalf("the journal's checks: %+v", j.Checks)
			}
		})
	}
}

// A run whose backup step is still ahead checks the source before it, and an incompatible source stops the run.
func TestARemainingBackupStepStillChecksTheSource(t *testing.T) {
	plan := reachPlan("")
	plan = strings.Replace(plan, "        - {name: fourth, type: action, actionRef: touch, with: {what: fourth}, bind: {api: targetApi}}",
		"        - {name: fourth, type: action, actionRef: touch, with: {what: fourth}, bind: {api: targetApi}}\n        - {name: last-backup, type: backup, dataSets: [app/db]}", 1)
	b, f, p, dir := engineBundle(t, plan), &fakeEngine{}, &person{}, t.TempDir()
	c := &serverCompat{incompatible: map[string]bool{sourceServer: true}}
	err := open(t, b, dir, f, p, func(o *Options) {
		o.Bind = map[string]string{"targetApi": apiKeys(t), "sourceApi": sourceKeys(t)}
		o.Compat = c
		reachableAll(o)
	}).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "the cluster of sourceApi") {
		t.Fatalf("the run: %v", err)
	}
}

// A rollback whose undo binds the source checks the source and takes its lease.
func TestARollbackWhoseUndoBindsTheSourceChecksIt(t *testing.T) {
	plan := reachPlan("")
	plan = strings.Replace(plan, "{name: third, type: action, actionRef: touch, with: {what: third}, bind: {api: targetApi}}",
		"{name: third, type: action, actionRef: touch, with: {what: third}, bind: {api: sourceApi}}", 1)
	b, f, p, dir := engineBundle(t, plan), &fakeEngine{}, &person{}, t.TempDir()
	source := sourceKeys(t)
	bind := func(o *Options) {
		o.Bind = map[string]string{"targetApi": apiKeys(t), "sourceApi": source}
		reachableAll(o)
	}
	if err := open(t, b, dir, f, p, func(o *Options) { bind(o); o.Until = "precheck" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	c, leases := &serverCompat{}, &leaseLog{gone: map[string]bool{}}
	if err := open(t, b, dir, f, p, func(o *Options) { bind(o); o.Compat = c; o.Leases = leases }).Rollback(context.Background()); err != nil {
		t.Fatalf("the rollback: %v", err)
	}
	if !slices.Contains(c.checked, sourceServer) || !slices.Contains(leases.taken, source) {
		t.Fatalf("checked %v, leased %v", c.checked, leases.taken)
	}
}

func TestRollbackLeavesTheSourceAloneWhenItsActionHasNoUndo(t *testing.T) {
	plan := strings.Replace(reachPlan(""), "actionRef: once, bind: {api: targetApi}", "actionRef: once, bind: {api: sourceApi}", 1)
	plan = strings.Replace(plan, "  undo: {exec: [/undo, once]}", "  idempotent: true", 1)
	b, f, p, dir := engineBundle(t, plan), &fakeEngine{}, &person{}, t.TempDir()
	keys := map[string]string{"targetApi": apiKeys(t), "sourceApi": sourceKeys(t)}
	bind := func(o *Options) { o.Bind = keys; reachableAll(o) }
	if err := open(t, b, dir, f, p, func(o *Options) { bind(o); o.Until = "precheck" }).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := &serverCompat{incompatible: map[string]bool{sourceServer: true}}
	if err := open(t, b, dir, f, p, func(o *Options) { bind(o); o.Compat = c }).Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(c.checked, sourceServer) || f.called("undo third") != 1 || f.called("undo once") != 0 {
		t.Fatalf("checked %v, calls %v", c.checked, f.calls)
	}
}

// heldLeases holds one Lease per cluster (its binding's directory) for one run at a time, as a cluster's Lease does.
type heldLeases struct{ holder map[string]string }

func (l *heldLeases) Take(_ context.Context, binding, run, _ string) (string, error) {
	if held := l.holder[binding]; held != "" && held != run {
		return "", errors.New("the run " + held + " holds the switchover Lease")
	}
	l.holder[binding] = run
	return "", nil
}

func (l *heldLeases) Renew(context.Context, string, string) error { return nil }

func (l *heldLeases) Release(_ context.Context, binding, run string) error {
	if l.holder[binding] == run {
		delete(l.holder, binding)
	}
	return nil
}

// A run holds the source's Lease even when no step it has left reaches the source: it is the mutex of one switchover
// per source, since activate reaches nothing. A second fresh run from that source is refused by the Lease, and the
// journal says that the source's platform was not checked but its Lease is held.
func TestARunHoldsTheSourcesLeaseThoughNoStepReachesIt(t *testing.T) {
	b, f, p := engineBundle(t, reachPlan("")), &fakeEngine{}, &person{}
	source, leases := sourceKeys(t), &heldLeases{holder: map[string]string{}}
	c := &serverCompat{incompatible: map[string]bool{sourceServer: true}}
	sourceProbes := 0
	given := func(o *Options) {
		o.Bind = map[string]string{"targetApi": apiKeys(t), "sourceApi": source}
		o.Compat, o.Leases, o.Until = c, leases, "precheck"
		o.Reachable = func(_ context.Context, binding string) bool {
			if binding == "sourceApi" {
				sourceProbes++
			}
			return true
		}
	}
	first := t.TempDir()
	if err := open(t, b, first, f, p, given).Run(context.Background()); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	if sourceProbes != 1 {
		t.Fatalf("probed the source %d times for one lease", sourceProbes)
	}
	if slices.Contains(c.checked, sourceServer) {
		t.Fatalf("the source's platform was checked: %v", c.checked)
	}
	j, err := ReadJournal(first)
	if err != nil {
		t.Fatal(err)
	}
	if leases.holder[source] != j.ID {
		t.Fatalf("the source's Lease: %v", leases.holder)
	}
	var check *ClusterCheck
	for i := range j.Checks {
		if j.Checks[i].Command == "run" && j.Checks[i].Binding == "sourceApi" {
			check = &j.Checks[i]
		}
	}
	if check == nil || check.Outcome != "leased" || check.Reason != "platform not checked: no remaining step reaches it" {
		t.Fatalf("the journal's checks: %+v", j.Checks)
	}
	if err := open(t, b, t.TempDir(), f, p, given).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "holds the switchover Lease") {
		t.Fatalf("the second run from the same source: %v", err)
	}
}
