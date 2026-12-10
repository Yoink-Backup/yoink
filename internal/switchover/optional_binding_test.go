package switchover

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// optionalPlan is enginePlan with a discard step whose action binds the target's API binding optionally, as a check
// for leftovers that needs the target only when a step of the run provided it.
func optionalPlan(optional bool) string {
	flag := ""
	if optional {
		flag = ", optional: true"
	}
	return enginePlan + `
    discard:
      steps:
        - {name: nothing-left, type: action, actionRef: leftovers, bind: {api: targetApi}}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: leftovers}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  bindings:
    api: {formatRef: kubernetes-api` + flag + `}
  run: {exec: [/act, leftovers]}
`
}

// failedBeforeProvision is a run whose first step, the one that provides the target's API binding, failed.
func failedBeforeProvision(t *testing.T, b *Bundle) (string, *fakeEngine) {
	t.Helper()
	f, dir := &fakeEngine{failAct: "kubeconfig"}, t.TempDir()
	if err := open(t, b, dir, f, &person{}, nil).Run(context.Background()); err == nil {
		t.Fatal("the run went on past its failed first step")
	}
	return dir, f
}

// An optional binding whose source step has not succeeded is absent: the step runs without /bindings/<name>, and its
// log says so.
func TestAnOptionalBindingOfAStepThatHasNotSucceededIsAbsent(t *testing.T) {
	b := engineBundle(t, optionalPlan(true))
	dir, f := failedBeforeProvision(t, b)
	var out bytes.Buffer
	if err := open(t, b, dir, f, &person{}, func(o *Options) { o.Out = &out }).Discard(context.Background()); err != nil {
		t.Fatalf("the discard: %v", err)
	}
	if f.called("act leftovers") != 1 || slices.Contains(f.mounted["leftovers"], "/bindings/api") {
		t.Fatalf("calls %v, mounts %v", f.calls, f.mounted["leftovers"])
	}
	const line = "binding api is optional and absent: targetApi comes from output api of provision.kubeconfig, which has not succeeded in this run"
	if !strings.Contains(out.String(), "discard.nothing-left: "+line) {
		t.Fatalf("the progress: %s", out.String())
	}
	log, err := os.ReadFile(filepath.Join(dir, "logs", filepath.Base(open(t, b, dir, f, &person{}, nil).StepDir(StepRef{"discard", "nothing-left"}))+".log"))
	if err != nil || strings.Count(string(log), line) != 1 {
		t.Fatalf("the step's log: %q, %v", log, err)
	}
}

// A succeeded step's secret output that the run does not hold exists: the person gives it, optional or not.
func TestAnOptionalBindingOfASucceededSecretOutputNotHeldStillNeedsBind(t *testing.T) {
	b, f, dir := engineBundle(t, optionalPlan(true)), &fakeEngine{}, t.TempDir()
	if err := open(t, b, dir, f, &person{}, func(o *Options) { o.Until = "provision" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := open(t, b, dir, f, &person{}, nil).Discard(context.Background())
	if err == nil || !strings.Contains(err.Error(), "give it with --bind targetApi=<dir>") {
		t.Fatalf("the discard without the secret output: %v", err)
	}
	if f.called("act leftovers") != 0 {
		t.Fatalf("calls %v", f.calls)
	}
}

// A binding that is not optional fails as before when its source step has not succeeded.
func TestABindingThatIsNotOptionalStillFailsWhenItsSourceHasNotSucceeded(t *testing.T) {
	b := engineBundle(t, optionalPlan(false))
	dir, f := failedBeforeProvision(t, b)
	err := open(t, b, dir, f, &person{}, nil).Discard(context.Background())
	if err == nil || !strings.Contains(err.Error(), "binding api: targetApi comes from output api of provision.kubeconfig, which this run does not hold") {
		t.Fatalf("the discard: %v", err)
	}
	if f.called("act leftovers") != 0 {
		t.Fatalf("calls %v", f.calls)
	}
}

// A binding given with --bind reaches the step, optional or not, whatever became of its source step.
func TestAnOptionalBindingGivenWithBindIsUsed(t *testing.T) {
	b := engineBundle(t, optionalPlan(true))
	dir, f := failedBeforeProvision(t, b)
	given := func(o *Options) { o.Bind = map[string]string{"targetApi": apiKeys(t)} }
	if err := open(t, b, dir, f, &person{}, given).Discard(context.Background()); err != nil {
		t.Fatalf("the discard: %v", err)
	}
	if !slices.Contains(f.mounted["leftovers"], "/bindings/api") {
		t.Fatalf("mounts %v", f.mounted["leftovers"])
	}
}

// Validation takes an optional binding as any other: the step still binds it, to a plan binding of its format.
func TestValidationStillNeedsAStepToBindAnOptionalBinding(t *testing.T) {
	plan := strings.Replace(optionalPlan(true), "actionRef: leftovers, bind: {api: targetApi}", "actionRef: leftovers", 1)
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Load([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	if problems := Validate(b); !slices.Contains(problems, "discard.nothing-left: action leftovers needs the binding api, which the step does not bind") {
		t.Fatalf("problems %v", problems)
	}
}

// The review document names a step's optional binding and when the step runs without it.
func TestThePlanReportShowsAnOptionalBinding(t *testing.T) {
	r := Report(engineBundle(t, optionalPlan(true)))
	discard := r.Phases[len(r.Phases)-1]
	if discard.Name != "discard" || !slices.Equal(discard.Steps[0].Optional, []string{"api (targetApi): absent when provision.kubeconfig has not succeeded"}) {
		t.Fatalf("the discard phase %+v", discard)
	}
	var text bytes.Buffer
	r.WriteText(&text)
	if !strings.Contains(text.String(), "optional binding api (targetApi): absent when provision.kubeconfig has not succeeded") {
		t.Fatalf("the text:\n%s", text.String())
	}
	if steps := r.Phases[0].Steps; steps[1].Optional != nil {
		t.Fatalf("a binding that is not optional: %+v", steps[1])
	}
}
