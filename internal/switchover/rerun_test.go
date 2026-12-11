package switchover

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// engineBundleUnchecked loads a plan without validating it, for checks that read the plan's shape alone.
func engineBundleUnchecked(t *testing.T, plan string) *Bundle {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Load([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The engine plan with the platform's namespace in the target, which a rerun reads the drill-target declaration in.
var rerunPlan = strings.Replace(enginePlan, "  repositories: [{site: s, bucket: region-a/b}]\n",
	"  repositories: [{site: s, bucket: region-a/b}]\n  data: {namespace: platform}\n", 1)

type drillTarget struct {
	err     error
	checked []string
}

func (d *drillTarget) DrillTarget(_ context.Context, keys map[string]string, namespace, cluster string) error {
	d.checked = append(d.checked, keys["server"]+" "+namespace+" "+cluster)
	return d.err
}

func rerunning(t *testing.T, d *drillTarget) func(*Options) {
	return func(o *Options) {
		o.Bind = map[string]string{"targetApi": apiKeys(t)}
		o.DrillTarget = d
		o.Command = "rerun"
	}
}

// A rerun on a run that ran to its end takes back the actions after provision through their undo, newest first,
// closes that attempt into the journal and runs the phases after provision again, never provision: the target stays.
func TestARerunUndoesTheAttemptAfterProvisionAndRunsItAgain(t *testing.T) {
	b, f, p, dir := engineBundle(t, rerunPlan), &fakeEngine{}, &person{}, t.TempDir()
	if err := open(t, b, dir, f, p, nil).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.calls, p.asked = nil, nil
	d := &drillTarget{}
	if err := open(t, b, dir, f, p, rerunning(t, d)).Rerun(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"undo fourth", "undo third", "undo once", "act once", "act third", "act fourth"}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls %v, want %v", f.calls, want)
	}
	if !slices.Equal(d.checked, []string{"https://target.example.com platform b"}) {
		t.Fatalf("drill-target checks %v", d.checked)
	}
	if len(p.asked) == 0 || !strings.HasPrefix(p.asked[0], "rerun: Rerun ") {
		t.Fatalf("asked %v", p.asked)
	}
	j, _ := ReadJournal(dir)
	if j.Outcome != Succeeded || j.Attempt != 2 || len(j.Attempts) != 1 {
		t.Fatalf("journal: %s, attempt %d, %d attempts", j.Outcome, j.Attempt, len(j.Attempts))
	}
	a := j.Attempts[0]
	if a.Attempt != 1 || a.Outcome != Succeeded || !a.Undone || a.Confirmation == nil || a.Confirmation.By != "a person" {
		t.Fatalf("the closed attempt %+v", a)
	}
	var undone []string
	for _, ph := range a.Phases {
		if ph.Name == "provision" {
			t.Fatal("the closed attempt holds provision")
		}
		for _, s := range ph.Steps {
			if s.State == Undone {
				undone = append(undone, ph.Name+"."+s.Name)
			}
		}
	}
	if !slices.Equal(undone, []string{"restore.second", "precheck.third", "verify.fourth"}) {
		t.Fatalf("undone %v", undone)
	}
	if j.findPhase("provision").State != Succeeded || j.findPhase("reset") == nil {
		t.Fatalf("phases %+v", j.Phases)
	}
	if _, err := os.Stat(filepath.Join(dir, "attempts", "1", "steps", "restore-01-second", "work", "record.json")); err != nil {
		t.Fatalf("the closed attempt's step directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "steps", "provision-02-first")); err != nil {
		t.Fatalf("provision's step directory moved: %v", err)
	}
	// a second rerun closes the second attempt as well
	f.calls = nil
	if err := open(t, b, dir, f, p, rerunning(t, d)).Rerun(context.Background()); err != nil {
		t.Fatal(err)
	}
	if j, _ := ReadJournal(dir); j.Attempt != 3 || len(j.Attempts) != 2 || !slices.Equal(f.calls, want) {
		t.Fatalf("the third attempt: %d, %d attempts, calls %v", j.Attempt, len(j.Attempts), f.calls)
	}
}

// An undo that fails stops the rerun after the attempt closed; the next run takes the undo up again before any step.
func TestAFailedUndoOfARerunIsTakenUpByTheNextRun(t *testing.T) {
	b, f, p, dir := engineBundle(t, rerunPlan), &fakeEngine{}, &person{}, t.TempDir()
	if err := open(t, b, dir, f, p, func(o *Options) { o.Until = "precheck" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// the undo finds no record of third and fails
	if err := os.Remove(filepath.Join(dir, "steps", "precheck-01-third", "work", "record.json")); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	err := open(t, b, dir, f, p, rerunning(t, &drillTarget{})).Rerun(context.Background())
	if err == nil || !strings.Contains(err.Error(), "attempt 1, precheck.third: its undo") {
		t.Fatalf("the rerun: %v", err)
	}
	j, _ := ReadJournal(dir)
	if j.Attempt != 2 || j.Attempts[0].Undone {
		t.Fatalf("journal: attempt %d, undone %v", j.Attempt, j.Attempts[0].Undone)
	}
	if err := os.WriteFile(filepath.Join(dir, "attempts", "1", "steps", "precheck-01-third", "work", "record.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if err := open(t, b, dir, f, p, func(o *Options) { o.Bind = map[string]string{"targetApi": apiKeys(t)} }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"undo third", "undo once", "act once", "act third", "act fourth"}; !slices.Equal(f.calls, want) {
		t.Fatalf("calls %v, want %v", f.calls, want)
	}
}

// A rerun resets only a target that declares itself the plan's drill target, in another cluster than the source's,
// and asks the person before anything changes.
func TestARerunNeedsADeclaredDrillTargetAndTheConfirmation(t *testing.T) {
	b, f, p, dir := engineBundle(t, rerunPlan), &fakeEngine{}, &person{}, t.TempDir()
	if err := open(t, b, dir, f, p, nil).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	refused := &drillTarget{err: errors.New("the target declares itself no drill target")}
	if err := open(t, b, dir, f, p, rerunning(t, refused)).Rerun(context.Background()); err == nil || !strings.Contains(err.Error(), "no drill target") {
		t.Fatalf("an undeclared target: %v", err)
	}
	if err := open(t, b, dir, f, p, func(o *Options) { rerunning(t, nil)(o); o.DrillTarget = nil }).Rerun(context.Background()); err == nil || !strings.Contains(err.Error(), "checks no drill target") {
		t.Fatalf("no drill-target check: %v", err)
	}
	same := strings.Replace(rerunPlan, "  source: {cluster: a}", "  source: {cluster: a, apiBinding: sourceApi}", 1)
	same = strings.Replace(same, "  bindings:\n    - {name: targetApi", "  bindings:\n    - {name: sourceApi, formatRef: kubernetes-api}\n    - {name: targetApi", 1)
	bs := engineBundle(t, same)
	dirSame := t.TempDir()
	given := func(o *Options) { o.Bind = map[string]string{"sourceApi": apiKeys(t)} }
	if err := open(t, bs, dirSame, f, p, given).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := open(t, bs, dirSame, f, p, func(o *Options) {
		rerunning(t, &drillTarget{})(o)
		o.Bind["sourceApi"] = apiKeys(t)
	}).Rerun(context.Background())
	if err == nil || !strings.Contains(err.Error(), "signs in to the source's API server") {
		t.Fatalf("a target binding of the source's server: %v", err)
	}
	f.calls = nil
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	unconfirmed := &signalled{cancel: cancel}
	if err := open(t, b, dir, f, nil, func(o *Options) { rerunning(t, &drillTarget{})(o); o.Confirm = unconfirmed }).Rerun(ctx); err == nil {
		t.Fatal("a rerun nobody confirmed")
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused rerun acted: %v", f.calls)
	}
	if j, _ := ReadJournal(dir); j.Attempt != 0 || len(j.Attempts) != 0 {
		t.Fatalf("a refused rerun closed the attempt: %d", j.Attempt)
	}
}

// Only a fresh run that provisioned its target, that no command ended and that moved nothing into service reruns,
// with a plan that resets every pair its data steps restore.
func TestARerunIsRefusedUnlessTheRunMayRepeatOnItsTarget(t *testing.T) {
	b := engineBundle(t, rerunPlan)
	succeeded := func() *Journal {
		return &Journal{ID: "sw-1", Mode: "fresh", Outcome: Succeeded, Phases: []PhaseRecord{
			{Name: "provision", State: Succeeded}, {Name: "activate", State: Succeeded, Steps: []StepRecord{{Name: "go", Type: "confirm", State: Succeeded}}}}}
	}
	if err := rerunRefusal(b, succeeded()); err != nil {
		t.Fatalf("a run that may rerun: %v", err)
	}
	for name, c := range map[string]struct {
		change func(*Journal)
		want   string
	}{
		"adopt":           {func(j *Journal) { j.Mode = "adopt" }, "only a fresh run"},
		"abandoned":       {func(j *Journal) { j.Abandonment = &Abandonment{By: "a person"} }, "abandoned"},
		"retired":         {func(j *Journal) { j.Retired = true }, "retired its source"},
		"rolled back":     {func(j *Journal) { j.Outcome = RolledBack }, "rolled back"},
		"discarding":      {func(j *Journal) { j.Phases = append(j.Phases, PhaseRecord{Name: "discard", State: Failed}) }, "discards its target"},
		"not provisioned": {func(j *Journal) { j.Phases[0].State = Failed }, "has not provisioned its target"},
		"in service": {func(j *Journal) {
			j.Phases[1].Steps = append(j.Phases[1].Steps, StepRecord{Name: "dns", Type: "action", State: Failed})
		}, "moved its target into service (activate.dns ran)"},
	} {
		t.Run(name, func(t *testing.T) {
			j := succeeded()
			c.change(j)
			if err := rerunRefusal(b, j); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
	if err := rerunRefusal(engineBundle(t, enginePlan), succeeded()); err == nil || !strings.Contains(err.Error(), "spec.data.namespace") {
		t.Fatalf("a plan without the platform's namespace: %v", err)
	}
	pairs := strings.Replace(enginePlan, "  repositories: [{site: s, bucket: region-a/b}]\n", `  repositories: [{site: s, bucket: region-a/b}]
  data:
    namespace: platform
    map:
      - {from: app/db, to: app/db}
      - {from: app/files, to: app/files}
`, 1)
	withData := strings.Replace(pairs, "    restore:\n      steps:\n", "    restore:\n      steps:\n        - {name: data, type: data, bind: {reader: targetApi, master: targetApi}}\n", 1)
	if err := rerunRefusal(engineBundleUnchecked(t, withData), succeeded()); err == nil || !strings.Contains(err.Error(), "resets no app/db, app/files") {
		t.Fatalf("a plan that resets no pair: %v", err)
	}
	withReset := strings.Replace(withData, "    restore:\n", "    reset:\n      steps:\n        - {name: stores, type: reset, select: [app/db]}\n    restore:\n", 1)
	if err := rerunRefusal(engineBundleUnchecked(t, withReset), succeeded()); err == nil || !strings.Contains(err.Error(), "resets no app/files") {
		t.Fatalf("a plan that resets one pair of two: %v", err)
	}
	all := strings.Replace(withReset, "select: [app/db]", "select: [app/db, app/files]", 1)
	if err := rerunRefusal(engineBundleUnchecked(t, all), succeeded()); err != nil {
		t.Fatalf("a plan that resets every pair: %v", err)
	}
}

// A rerun takes a plan that changed in the phases it repeats only on the person's acceptance, refuses one that changed
// a step whose undo it runs, and refuses a change of provision, which it does not repeat.
func TestARerunTakesAPlanChangedInTheRepeatedPhasesOnAccept(t *testing.T) {
	b, f, p, dir := engineBundle(t, rerunPlan), &fakeEngine{}, &person{}, t.TempDir()
	if err := open(t, b, dir, f, p, nil).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	reopen := func(plan string, accept bool) error {
		o := Options{Bundle: engineBundle(t, plan), Dir: dir, Engine: f, Confirm: p, Now: time.Now, AcceptPlanChange: accept}
		rerunning(t, &drillTarget{})(&o)
		e, err := Open(o)
		if err != nil {
			return err
		}
		return e.Rerun(context.Background())
	}
	confirmChanged := strings.Replace(rerunPlan, "message: 'Move the traffic?'", "message: 'Move the traffic now?'", 1)
	if err := reopen(confirmChanged, false); err == nil || !strings.Contains(err.Error(), "--accept-plan-change") {
		t.Fatalf("a changed plan without acceptance: %v", err)
	}
	undoChanged := strings.Replace(rerunPlan, "with: {what: third}", "with: {what: third-changed}", 1)
	if err := reopen(undoChanged, true); err == nil || !strings.Contains(err.Error(), "precheck.third") {
		t.Fatalf("a changed step whose undo the rerun runs: %v", err)
	}
	provisionChanged := strings.Replace(rerunPlan, "with: {what: first, also: [x, y]}", "with: {what: first, also: [x]}", 1)
	if err := reopen(provisionChanged, true); err == nil || !strings.Contains(err.Error(), "provision.first") {
		t.Fatalf("a changed provision: %v", err)
	}
	if err := reopen(confirmChanged, true); err != nil {
		t.Fatalf("an accepted change: %v", err)
	}
	if j, _ := ReadJournal(dir); j.Plan.Digest != engineBundle(t, confirmChanged).Digest || j.Attempt != 2 {
		t.Fatalf("the journal's plan after the accepted change: %s", j.Plan.Digest)
	}
}

// A reset step belongs to the phase reset, which takes action, confirm and reset steps, and only a fresh plan has one.
func TestThePhaseResetTakesOnlyItsStepsAndOnlyInAFreshPlan(t *testing.T) {
	plan := strings.Replace(enginePlan, "  repositories: [{site: s, bucket: region-a/b}]\n", `  repositories: [{site: s, bucket: region-a/b}]
  data:
    namespace: platform
    map: [{from: app/db, to: app/db}]
`, 1)
	reset := strings.Replace(plan, "    restore:\n", `    reset:
      steps:
        - {name: stores, type: reset}
        - {name: again, type: data, bind: {reader: targetApi, master: targetApi}}
        - {name: other, type: reset, select: [app/none]}
    restore:
`, 1)
	reset = strings.Replace(reset, "        - {name: third, type: action", "        - {name: early, type: reset}\n        - {name: third, type: action", 1)
	problems := strings.Join(Validate(engineBundleUnchecked(t, reset)), "\n")
	for _, want := range []string{
		"reset.again: the phase reset takes action, confirm and reset steps, not a data step",
		"precheck.early: a reset step belongs to the phase reset",
		"reset.other: selects app/none, which spec.data.map does not map",
	} {
		if !strings.Contains(problems, want) {
			t.Errorf("problems lack %q:\n%s", want, problems)
		}
	}
	if strings.Contains(problems, "reset.stores") {
		t.Errorf("a valid reset step is a problem:\n%s", problems)
	}
	adopt := strings.Replace(strings.Replace(reset, "mode: fresh", "mode: adopt", 1), "target: {cluster: b,", "target: {cluster: a,", 1)
	if problems := strings.Join(Validate(engineBundleUnchecked(t, adopt)), "\n"); !strings.Contains(problems, "only a fresh switchover resets its target") {
		t.Errorf("an adopt plan with a phase reset:\n%s", problems)
	}
}

// The drill-target declaration counts only for the cluster it names.
func TestADrillTargetDeclarationNamesItsCluster(t *testing.T) {
	cm := map[string]any{"data": map[string]any{"cluster": "b"}}
	if err := drillTargetNames(cm, "platform", "b"); err != nil {
		t.Fatalf("the declaration of b: %v", err)
	}
	if err := drillTargetNames(cm, "platform", "a"); err == nil || !strings.Contains(err.Error(), `declares the cluster "b" a drill target, not the plan's target "a"`) {
		t.Fatalf("the declaration of another cluster: %v", err)
	}
	if err := drillTargetNames(map[string]any{}, "platform", "b"); err == nil {
		t.Fatal("a declaration that names no cluster")
	}
}
