package switchover

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// keepGoingPlan has checks before a change and checks after it: the read-only actions probe, probe-api (whose output
// is the binding probedApi) and probe-with (which binds it), and the action change, which has an undo.
const keepGoingPlan = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupRuntime
metadata: {name: shell}
spec:
  image:
    platform: linux/amd64
    digest: sha256:0000000000000000000000000000000000000000000000000000000000000002
    sources: [{registry: docker.io/library/busybox}]
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBindingFormat
metadata: {name: kubernetes-api}
spec: {}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: probe}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  parameters:
    what: {type: string}
  run: {exec: [/act, '$(parameters.what)']}
  readOnly: true
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: probe-api}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  parameters:
    what: {type: string}
  run: {exec: [/act, '$(parameters.what)', kubeconfig]}
  outputs:
    - {name: api, path: /work/out/api, binding: true}
  readOnly: true
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: probe-with}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  parameters:
    what: {type: string}
  bindings:
    api: {formatRef: kubernetes-api}
  run: {exec: [/act, '$(parameters.what)']}
  readOnly: true
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: change}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  parameters:
    what: {type: string}
  run: {exec: [/act, '$(parameters.what)']}
  undo: {exec: [/undo, '$(parameters.what)']}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverPlan
metadata: {name: keep-going}
spec:
  mode: fresh
  source: {cluster: a}
  target: {cluster: b}
  repositories: [{site: s, bucket: region-a/b}]
  bindings:
    - {name: probedApi, formatRef: kubernetes-api, from: {phase: precheck, step: api-probed, output: api}}
  phases:
    precheck:
      steps:
        - {name: first-probe, type: action, actionRef: probe, with: {what: p1}}
        - {name: api-probed, type: action, actionRef: probe-api, with: {what: p2}}
        - {name: api-used, type: action, actionRef: probe-with, with: {what: p3}, bind: {api: probedApi}}
        - {name: last-probe, type: action, actionRef: probe, with: {what: p4}}
    activate:
      steps:
        - {name: switched, type: action, actionRef: change, with: {what: switched}}
    verify:
      steps:
        - {name: serves, type: action, actionRef: probe, with: {what: v1}}
        - {name: answers, type: action, actionRef: probe, with: {what: v2}}
        - {name: requested, type: action, actionRef: change, with: {what: requested}}
        - {name: done, type: action, actionRef: probe, with: {what: v3}}
`

func acted(f *fakeEngine) []string {
	var names []string
	for _, c := range f.calls {
		if name, ok := strings.CutPrefix(c, "act "); ok {
			names = append(names, name)
		}
	}
	return names
}

func stepState(j *Journal, phase, step string) string {
	p := j.findPhase(phase)
	if p == nil {
		return Pending
	}
	if rec := p.findStep(step); rec != nil {
		return rec.State
	}
	return Pending
}

// Without --keep-going the first failed check ends the run, as before.
func TestAFailedCheckEndsARunThatDoesNotKeepGoing(t *testing.T) {
	b, f, dir := engineBundle(t, keepGoingPlan), &fakeEngine{failing: []string{"p1", "p2"}}, t.TempDir()
	err := open(t, b, dir, f, &person{}, nil).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "precheck.first-probe") {
		t.Fatalf("the run: %v", err)
	}
	if got := acted(f); !slices.Equal(got, []string{"p1"}) {
		t.Fatalf("acted %v", got)
	}
}

// With --keep-going a failed check does not end the run: it goes on with the later checks, leaves out a check that takes
// a binding from a failed step, and stops before the first step that changes something. Every failure is in the
// journal and in the error, and a resumed run runs the failed and left-out steps again and none that succeeded.
func TestAKeepGoingRunGoesOnPastFailedChecksAndStopsBeforeAChange(t *testing.T) {
	b, f, dir := engineBundle(t, keepGoingPlan), &fakeEngine{failing: []string{"p1", "p2"}}, t.TempDir()
	e := open(t, b, dir, f, &person{}, func(o *Options) { o.KeepGoing = true })
	err := e.Run(context.Background())
	if err == nil {
		t.Fatal("a run with failed checks succeeded")
	}
	for _, want := range []string{"precheck.first-probe", "precheck.api-probed", "precheck.api-used", "activate.switched"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the error does not name %s: %v", want, err)
		}
	}
	if got := acted(f); !slices.Equal(got, []string{"p1", "p2", "p4"}) {
		t.Fatalf("acted %v", got)
	}
	j, _ := ReadJournal(dir)
	if j.Outcome != Failed || j.findPhase("precheck").State != Failed {
		t.Fatalf("outcome %s, precheck %+v", j.Outcome, j.findPhase("precheck"))
	}
	for step, want := range map[string]string{"first-probe": Failed, "api-probed": Failed, "api-used": Pending, "last-probe": Succeeded} {
		if got := stepState(j, "precheck", step); got != want {
			t.Fatalf("precheck.%s is %s, not %s", step, got, want)
		}
	}
	if p := j.findPhase("activate"); p != nil && p.State != Pending {
		t.Fatalf("the phase of the change the run stopped before: %+v", p)
	}
	failures := e.Failures()
	if len(failures) != 2 || failures[0].Step != "precheck.first-probe" || failures[1].Step != "precheck.api-probed" {
		t.Fatalf("failures %+v", failures)
	}
	if want := filepath.Join(dir, "logs", "precheck-01-first-probe.log"); failures[0].Log != want || !strings.Contains(failures[0].Error, "exit") {
		t.Fatalf("the first failure %+v, want its log %s", failures[0], want)
	}

	f2 := &fakeEngine{}
	if err := open(t, b, dir, f2, &person{}, nil).Run(context.Background()); err != nil {
		t.Fatalf("the resumed run: %v", err)
	}
	if got := acted(f2); !slices.Equal(got, []string{"p1", "p2", "p3", "switched", "v1", "v2", "requested", "v3"}) {
		t.Fatalf("the resumed run acted %v", got)
	}
}

// A failed check in the run's last phase lets the later checks of that phase run; the run stops before the change
// between them and ends Failed.
func TestAKeepGoingRunRunsTheChecksOfItsLastPhase(t *testing.T) {
	b, f, dir := engineBundle(t, keepGoingPlan), &fakeEngine{failing: []string{"v1"}}, t.TempDir()
	err := open(t, b, dir, f, &person{}, func(o *Options) { o.KeepGoing = true }).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "verify.serves") || !strings.Contains(err.Error(), "verify.requested") {
		t.Fatalf("the run: %v", err)
	}
	if got := acted(f); !slices.Equal(got, []string{"p1", "p2", "p3", "p4", "switched", "v1", "v2"}) {
		t.Fatalf("acted %v", got)
	}
	if j, _ := ReadJournal(dir); j.Outcome != Failed || stepState(j, "verify", "answers") != Succeeded || stepState(j, "verify", "requested") != Pending {
		t.Fatalf("journal %+v", j.Phases)
	}
}

// A step that changes something and fails ends the run even with --keep-going.
func TestAFailedChangeEndsAKeepGoingRun(t *testing.T) {
	b, f, dir := engineBundle(t, keepGoingPlan), &fakeEngine{failing: []string{"switched"}}, t.TempDir()
	err := open(t, b, dir, f, &person{}, func(o *Options) { o.KeepGoing = true }).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "activate.switched") {
		t.Fatalf("the run: %v", err)
	}
	if got := acted(f); !slices.Equal(got, []string{"p1", "p2", "p3", "p4", "switched"}) {
		t.Fatalf("acted %v", got)
	}
}

// A step's kind is its kind field, or derived from its type: an action that declares readOnly and a procedure step of
// the action verify are checks; every other step changes something.
func TestAStepsKindIsDerivedFromItsType(t *testing.T) {
	b := engineBundle(t, keepGoingPlan)
	for _, tc := range []struct {
		step v1alpha2.SwitchoverPlanStep
		want string
	}{
		{v1alpha2.SwitchoverPlanStep{Type: "action", ActionRef: "probe"}, KindCheck},
		{v1alpha2.SwitchoverPlanStep{Type: "action", ActionRef: "change"}, KindChange},
		{v1alpha2.SwitchoverPlanStep{Type: "action", ActionRef: "change", Kind: KindChange}, KindChange},
		{v1alpha2.SwitchoverPlanStep{Type: "action", ActionRef: "probe", Kind: KindChange}, KindChange},
		{v1alpha2.SwitchoverPlanStep{Type: "procedure", Action: "verify"}, KindCheck},
		{v1alpha2.SwitchoverPlanStep{Type: "procedure", Action: "restore"}, KindChange},
		{v1alpha2.SwitchoverPlanStep{Type: "procedure", Action: "compare"}, KindChange},
		{v1alpha2.SwitchoverPlanStep{Type: "procedure", Action: "compare", Kind: KindCheck}, KindCheck},
		{v1alpha2.SwitchoverPlanStep{Type: "data"}, KindChange},
		{v1alpha2.SwitchoverPlanStep{Type: "backup"}, KindChange},
		{v1alpha2.SwitchoverPlanStep{Type: "confirm"}, KindChange},
	} {
		if got := StepKind(b, tc.step); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.step, got, tc.want)
		}
	}
}

// A step marked as a check must change nothing: the plan refuses kind check on an action with an undo, a data, backup
// or confirm step and a procedure step of the action restore; an action declared readOnly has no undo.
func TestThePlanRefusesACheckThatChangesSomething(t *testing.T) {
	for _, tc := range []struct{ step, want string }{
		{"{name: x, type: action, actionRef: change, with: {what: x}, kind: check}", "precheck.x: kind check: action change has an undo"},
		{"{name: x, type: procedure, dataSet: a/b, point: latest, action: restore, kind: check}", "precheck.x: kind check: a procedure step of the action restore changes the target"},
		{"{name: x, type: backup, dataSets: [a/b], kind: check}", "precheck.x: kind check: a backup step changes something"},
		{"{name: x, type: confirm, message: go, kind: check}", "precheck.x: kind check: a confirm step changes something"},
	} {
		plan := strings.Replace(keepGoingPlan, "        - {name: first-probe, type: action, actionRef: probe, with: {what: p1}}", "        - "+tc.step, 1)
		b := loadBundle(t, plan)
		if problems := Validate(b); !slices.Contains(problems, tc.want) {
			t.Errorf("%s: problems %v", tc.step, problems)
		}
	}
	undone := strings.Replace(keepGoingPlan, "  run: {exec: [/act, '$(parameters.what)']}\n  readOnly: true\n---\napiVersion: backup.yoink-backup.org/v1alpha2\nkind: SwitchoverAction\nmetadata: {name: probe-api}",
		"  run: {exec: [/act, '$(parameters.what)']}\n  undo: {exec: [/undo, x]}\n  readOnly: true\n---\napiVersion: backup.yoink-backup.org/v1alpha2\nkind: SwitchoverAction\nmetadata: {name: probe-api}", 1)
	if problems := Validate(loadBundle(t, undone)); !slices.ContainsFunc(problems, func(p string) bool { return strings.HasSuffix(p, "action probe: a readOnly action has no undo") }) {
		t.Errorf("a read-only action with an undo: %v", problems)
	}
}

// loadBundle loads a plan the test expects problems in.
func loadBundle(t *testing.T, plan string) *Bundle {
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
