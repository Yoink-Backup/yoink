package switchover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/replay"
)

// fakeEngine runs the engine tests' actions in process: each container's entrypoint names a fake program that reads
// and writes the host directories mounted into it, as the stock shell image's scripts would.
type fakeEngine struct {
	mu    sync.Mutex
	calls []string
	// exit codes of the check program by step, 0 by default
	checks map[string]int
	// signal is called when the act program of the step of that name runs, as a person's Ctrl-C or a SIGTERM
	// would arrive while it runs: the step then ends as docker run ends on the signal, with 130
	signalAt string
	signal   func()
	// onAct is called with the name of each act program that runs, as what the step does outside the run happens
	onAct func(name string)
	// failAct is the name of an act program that exits 1, as a step that fails
	failAct string
	// failing are further act programs that exit 1
	failing []string
	// failsInPart has the failing act program write its record first, as a step that acted in part before it failed
	failsInPart bool
	// mounted are the mount targets of each act program's last container, by its name
	mounted map[string][]string
}

func (f *fakeEngine) Pull(context.Context, string) error { return nil }
func (f *fakeEngine) Load(context.Context, string, string, string) (string, error) {
	return "", errors.New("no bundles here")
}
func (f *fakeEngine) CreateNetwork(context.Context, string, bool) error   { return nil }
func (f *fakeEngine) RemoveNetwork(context.Context, string) error         { return nil }
func (f *fakeEngine) Start(context.Context, replay.Container) error       { return nil }
func (f *fakeEngine) Exec(context.Context, string, []string) (int, error) { return 0, nil }
func (f *fakeEngine) Running(context.Context, string) (bool, error)       { return false, nil }
func (f *fakeEngine) Logs(context.Context, string) string                 { return "" }
func (f *fakeEngine) Remove(context.Context, string) error                { return nil }
func (f *fakeEngine) called(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeEngine) Run(_ context.Context, c replay.Container, _ io.Reader, stdout, _ io.Writer) (int, error) {
	mounts := map[string]string{}
	for _, m := range c.Mounts {
		mounts[m.Target] = m.Source
	}
	if c.Security == nil || c.Security.ReadOnlyRootFilesystem == nil || !*c.Security.ReadOnlyRootFilesystem {
		return 1, errors.New("a step runs with a read-only root")
	}
	name := c.Args[0]
	f.mu.Lock()
	f.calls = append(f.calls, filepath.Base(c.Entrypoint)+" "+name)
	if f.mounted == nil {
		f.mounted = map[string][]string{}
	}
	f.mounted[name] = slices.Sorted(maps.Keys(mounts))
	f.mu.Unlock()
	work := mounts["/work"]
	switch filepath.Base(c.Entrypoint) {
	case "act":
		if f.signalAt != "" && name == f.signalAt {
			f.signal()
			return 130, nil
		}
		if f.onAct != nil {
			f.onAct(name)
		}
		if f.failAct != "" && name == f.failAct || slices.Contains(f.failing, name) {
			if f.failsInPart {
				if err := os.WriteFile(filepath.Join(work, "record.json"), []byte(`{"did":"part of `+name+`"}`), 0o600); err != nil {
					return 1, err
				}
			}
			fmt.Fprintf(stdout, "%s failed\n", name)
			return 1, nil
		}
		if name == "absent" {
			// a gone check's evidence, as the hosting's lookup prints it
			fmt.Fprintln(stdout, "cluster c-1: not found")
		}
		fmt.Fprintf(stdout, "acting %s\n", name)
		if err := os.WriteFile(filepath.Join(work, "record.json"), []byte(`{"did":"`+name+`"}`), 0o600); err != nil {
			return 1, err
		}
		if err := os.WriteFile(filepath.Join(work, "out", "summary"), []byte("did "+name), 0o600); err != nil {
			return 1, err
		}
		if len(c.Args) > 1 && c.Args[1] == "kubeconfig" {
			api := filepath.Join(work, "out", "api")
			if err := os.MkdirAll(api, 0o700); err != nil {
				return 1, err
			}
			for k, v := range map[string]string{"server": "https://target.example.com", "token": "secret-token"} {
				if err := os.WriteFile(filepath.Join(api, k), []byte(v), 0o600); err != nil {
					return 1, err
				}
			}
		}
		if src := mounts["/bindings/api"]; src != "" {
			server, err := os.ReadFile(filepath.Join(src, "server"))
			if err != nil || string(server) != "https://target.example.com" {
				return 1, fmt.Errorf("the binding api holds no server: %v", err)
			}
		}
		return 0, nil
	case "check":
		return f.checks[name], nil
	case "undo":
		if _, err := os.Stat(filepath.Join(work, "record.json")); err != nil {
			return 1, errors.New("no record to undo from")
		}
		return 0, nil
	}
	return 127, fmt.Errorf("no program %s", c.Entrypoint)
}

const enginePlan = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupRuntime
metadata: {name: shell}
spec:
  image:
    platform: linux/amd64
    digest: sha256:0000000000000000000000000000000000000000000000000000000000000002
    sources: [{registry: docker.io/library/busybox}]
  files:
    mountPath: /procedure
    items:
      helper.sh: "true"
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBindingFormat
metadata: {name: kubernetes-api}
spec: {}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: kubeconfig}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  run: {exec: [/act, kubeconfig, kubeconfig]}
  check: {exec: [/check, kubeconfig]}
  outputs:
    - {name: api, path: /work/out/api, binding: true, secret: true}
    - {name: summary, path: /work/out/summary}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: touch}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  parameters:
    what: {type: string}
    also: {type: list, default: []}
  bindings:
    api: {formatRef: kubernetes-api}
  run: {exec: [/act, '$(parameters.what)', '$(parameters.also[*])']}
  undo: {exec: [/undo, '$(parameters.what)']}
  idempotent: true
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: once}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  bindings:
    api: {formatRef: kubernetes-api}
  run: {exec: [/act, once]}
  undo: {exec: [/undo, once]}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverPlan
metadata: {name: engine}
spec:
  mode: fresh
  source: {cluster: a}
  target: {cluster: b, apiBinding: targetApi}
  repositories: [{site: s, bucket: region-a/b}]
  bindings:
    - {name: targetApi, formatRef: kubernetes-api, from: {phase: provision, step: kubeconfig, output: api}}
  phases:
    provision:
      steps:
        - {name: kubeconfig, type: action, actionRef: kubeconfig}
        - {name: first, type: action, actionRef: touch, with: {what: first, also: [x, y]}, bind: {api: targetApi}}
    restore:
      steps:
        - {name: second, type: action, actionRef: once, bind: {api: targetApi}, confirm: before}
    precheck:
      steps:
        - {name: third, type: action, actionRef: touch, with: {what: third}, bind: {api: targetApi}}
    activate:
      steps:
        - {name: go, type: confirm, message: 'Move the traffic?', show: [kubeconfig.summary]}
    verify:
      steps:
        - {name: fourth, type: action, actionRef: touch, with: {what: fourth}, bind: {api: targetApi}}
`

type person struct{ asked []string }

func (p *person) Confirm(_ context.Context, ref, message string, show []string, phrase string) (string, error) {
	p.asked = append(p.asked, ref+": "+message+" "+strings.Join(show, ","))
	return "a person", nil
}

func engineBundle(t *testing.T, plan string) *Bundle {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Load([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	if problems := Validate(b); len(problems) > 0 {
		t.Fatalf("the test plan: %v", problems)
	}
	return b
}

func open(t *testing.T, b *Bundle, dir string, f *fakeEngine, p *person, mutate func(*Options)) *Engine {
	t.Helper()
	o := Options{Bundle: b, Dir: dir, Engine: f, Confirm: p, Person: "a person", Now: func() time.Time { return time.Date(2027, 1, 14, 9, 15, 0, 0, time.UTC) }}
	if mutate != nil {
		mutate(&o)
	}
	e, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestARunTakesEveryPhaseAndRecordsItsStepsOutputsAndConfirmations(t *testing.T) {
	b, f, p, dir := engineBundle(t, enginePlan), &fakeEngine{}, &person{}, t.TempDir()
	e := open(t, b, dir, f, p, nil)
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	j, err := ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if j.Outcome != Succeeded || len(j.Phases) != 5 || j.Plan.Digest != b.Digest {
		t.Fatalf("journal: %+v", j)
	}
	if got := j.Phases[0].Steps[0].Outputs["summary"]; got != "did kubeconfig" {
		t.Fatalf("output summary %q", got)
	}
	if _, kept := j.Phases[0].Steps[0].Outputs["api"]; kept {
		t.Fatal("a secret output is in the journal")
	}
	if _, err := os.Stat(filepath.Join(e.StepDir(StepRef{"provision", "kubeconfig"}), "work", "out", "api")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a secret output stayed on the disk: %v", err)
	}
	if f.called("act first") != 1 || !slices.Contains(f.calls, "act first") {
		t.Fatalf("calls %v", f.calls)
	}
	// the confirmation before the step and the confirm step, each recorded with who and the phrase
	if len(p.asked) != 2 || !strings.Contains(p.asked[1], "Move the traffic? kubeconfig.summary: did kubeconfig") {
		t.Fatalf("asked %v", p.asked)
	}
	if c := j.Phases[1].Steps[0].Confirmation; len(c) != 1 || c[0].By != "a person" || c[0].Phrase != j.ID || c[0].Point != "before" {
		t.Fatalf("confirmation %+v", c)
	}
	// a finished run runs nothing again
	if err := open(t, b, dir, f, p, nil).Run(context.Background()); err != nil || f.called("act") != 5 {
		t.Fatalf("a second run: %v, calls %v", err, f.calls)
	}
}

// The program killed at every step boundary resumes with the same directory: a step that finished is never run
// again, an interrupted step runs again only if its action says it may (idempotent) or its check says it is not
// done, and one that can do neither waits for the person's word.
func TestARunKilledAtEveryStepBoundaryResumes(t *testing.T) {
	b := engineBundle(t, enginePlan)
	var boundaries []string
	{
		f, dir := &fakeEngine{}, t.TempDir()
		e := open(t, b, dir, f, &person{}, func(o *Options) { o.Hook = func(at string) error { boundaries = append(boundaries, at); return nil } })
		if err := e.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(boundaries) != 10 {
		t.Fatalf("boundaries %v", boundaries)
	}
	for _, at := range boundaries {
		t.Run(at, func(t *testing.T) {
			f, dir, p := &fakeEngine{checks: map[string]int{"kubeconfig": 1}}, t.TempDir(), &person{}
			e := open(t, b, dir, f, p, func(o *Options) {
				o.Hook = func(h string) error {
					if h == at {
						return errors.New("killed")
					}
					return nil
				}
			})
			if err := e.Run(context.Background()); !errors.Is(err, errInterrupted) {
				t.Fatalf("the first run: %v", err)
			}
			before := slices.Clone(f.calls)
			// the secret binding a finished step made is gone with the program: the person gives it again
			given := func(o *Options) { o.Bind = map[string]string{"targetApi": apiKeys(t)} }
			e = open(t, b, dir, f, p, given)
			err := e.Run(context.Background())
			if at == "started:restore.second" || at == "done:restore.second" {
				if err == nil || !strings.Contains(err.Error(), "--resolve restore.second=done or =redo") {
					t.Fatalf("an interrupted step that can neither check nor repeat: %v", err)
				}
				resolution := map[string]string{"started:restore.second": "redo", "done:restore.second": "done"}[at]
				e = open(t, b, dir, f, p, func(o *Options) { given(o); o.Resolve = map[string]string{"restore.second": resolution} })
				err = e.Run(context.Background())
			}
			if err != nil {
				t.Fatalf("the resumed run: %v (calls before %v, after %v)", err, before, f.calls)
			}
			j, _ := ReadJournal(dir)
			if j.Outcome != Succeeded {
				t.Fatalf("outcome %s", j.Outcome)
			}
			if n := f.called("act once"); n != 1 && !(at == "started:restore.second" && n == 2) {
				t.Fatalf("the step that may not repeat ran %d times", n)
			}
		})
	}
}

func TestARollbackUndoesNewestFirstAndEndsTheRun(t *testing.T) {
	b, f, p, dir := engineBundle(t, enginePlan), &fakeEngine{}, &person{}, t.TempDir()
	if err := open(t, b, dir, f, p, func(o *Options) { o.Until = "precheck" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	j, _ := ReadJournal(dir)
	if j.Outcome != Stopped || len(j.Phases) != 3 {
		t.Fatalf("--until precheck: %s, %d phases", j.Outcome, len(j.Phases))
	}
	f.calls = nil
	if err := open(t, b, dir, f, p, func(o *Options) { o.Bind = map[string]string{"targetApi": apiKeys(t)} }).Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"undo third", "undo once", "undo first"}; !slices.Equal(f.calls, want) {
		t.Fatalf("undo order %v, want %v", f.calls, want)
	}
	j, _ = ReadJournal(dir)
	if j.Outcome != RolledBack || !slices.Equal(j.Rolled, []string{"precheck.third", "restore.second", "provision.first"}) {
		t.Fatalf("journal %s %v", j.Outcome, j.Rolled)
	}
	if err := open(t, b, dir, f, p, nil).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("a run after the rollback: %v", err)
	}
}

func TestAChangedPlanIsRefusedUnlessOnlyUnstartedPhasesChanged(t *testing.T) {
	b, f, p, dir := engineBundle(t, enginePlan), &fakeEngine{}, &person{}, t.TempDir()
	if err := open(t, b, dir, f, p, func(o *Options) { o.Until = "restore" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	started := engineBundle(t, strings.Replace(enginePlan, "with: {what: first, also: [x, y]}", "with: {what: first}", 1))
	if _, err := Open(Options{Bundle: started, Dir: dir, Engine: f}); err == nil || !strings.Contains(err.Error(), "the step provision.first, which succeeded in the run") {
		t.Fatalf("a change in a started phase: %v", err)
	}
	later := engineBundle(t, strings.Replace(enginePlan, "with: {what: fourth}", "with: {what: fifth}", 1))
	if _, err := Open(Options{Bundle: later, Dir: dir, Engine: f}); err == nil || !strings.Contains(err.Error(), "--accept-plan-change") {
		t.Fatalf("a change in an unstarted phase: %v", err)
	}
	e, err := Open(Options{Bundle: later, Dir: dir, Engine: f, Confirm: p, AcceptPlanChange: true, Bind: map[string]string{"targetApi": apiKeys(t)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Run(context.Background()); err != nil || f.called("act fifth") != 1 {
		t.Fatalf("the run with the accepted plan: %v, %v", err, f.calls)
	}
}

// A step that failed has done nothing the run relies on: a plan that changed only in steps of a started phase that have
// not succeeded (the failed one, those after it) is taken with --accept-plan-change, so the person fixes the plan and
// resumes, or rolls back, the same run; a change of a step that succeeded is still refused.
func TestAPlanChangedOnlyInStepsThatHaveNotSucceededIsTakenOnAccept(t *testing.T) {
	// the precheck's step is a probe that a rollback does not undo, as a procedure step whose policy was wrong
	probe := strings.Replace(enginePlan, "        - {name: third, type: action, actionRef: touch, with: {what: third}, bind: {api: targetApi}}",
		"        - {name: third, type: action, actionRef: probe, with: {what: third}, bind: {api: targetApi}}", 1) +
		"---\napiVersion: backup.yoink-backup.org/v1alpha2\nkind: SwitchoverAction\nmetadata: {name: probe}\nspec:\n" +
		"  runtimeRef: {kind: ClusterBackupRuntime, name: shell}\n  parameters:\n    what: {type: string}\n" +
		"  bindings:\n    api: {formatRef: kubernetes-api}\n  run: {exec: [/act, '$(parameters.what)']}\n"
	b, f, p, dir := engineBundle(t, probe), &fakeEngine{failAct: "third"}, &person{}, t.TempDir()
	if err := open(t, b, dir, f, p, nil).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "precheck.third") {
		t.Fatalf("the failing step: %v", err)
	}
	fixed := engineBundle(t, probeFixed(probe))
	if _, err := Open(Options{Bundle: fixed, Dir: dir, Engine: f}); err == nil || !strings.Contains(err.Error(), "precheck.third, which the run") || !strings.Contains(err.Error(), "--accept-plan-change") {
		t.Fatalf("a change of the failed step without accept: %v", err)
	}
	succeeded := engineBundle(t, strings.Replace(probeFixed(probe), "with: {what: first, also: [x, y]}", "with: {what: first}", 1))
	if _, err := Open(Options{Bundle: succeeded, Dir: dir, Engine: f, AcceptPlanChange: true}); err == nil || !strings.Contains(err.Error(), "provision.first, which succeeded") {
		t.Fatalf("a change of a step that succeeded: %v", err)
	}
	// a failed action that a rollback undoes keeps its definition
	undone := t.TempDir()
	f2 := &fakeEngine{failAct: "third"}
	if err := open(t, engineBundle(t, enginePlan), undone, f2, p, nil).Run(context.Background()); err == nil {
		t.Fatal("the failing step ran")
	}
	if _, err := Open(Options{Bundle: engineBundle(t, strings.Replace(enginePlan, "with: {what: third}", "with: {what: third-fixed}", 1)), Dir: undone, Engine: f2, AcceptPlanChange: true}); err == nil || !strings.Contains(err.Error(), "a failed action with an undo") {
		t.Fatalf("a change of a failed action with an undo: %v", err)
	}
	bind := map[string]string{"targetApi": apiKeys(t)}
	// a rollback of the run with the fixed plan undoes what succeeded, as the run recorded it
	rollback := t.TempDir()
	if err := os.CopyFS(rollback, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if err := open(t, fixed, rollback, f, p, func(o *Options) { o.AcceptPlanChange, o.Bind = true, bind }).Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"undo once", "undo first"}; !slices.Equal(f.calls, want) {
		t.Fatalf("undo %v, want %v", f.calls, want)
	}
	f.calls = nil
	e := open(t, fixed, dir, f, p, func(o *Options) { o.AcceptPlanChange, o.Bind = true, bind })
	if err := e.Run(context.Background()); err != nil || f.called("act third-fixed") != 1 || f.called("act first") != 0 {
		t.Fatalf("the resumed run: %v, %v", err, f.calls)
	}
}

// probeFixed is the plan with the precheck's probe fixed.
func probeFixed(probe string) string {
	return strings.Replace(probe, "actionRef: probe, with: {what: third}", "actionRef: probe, with: {what: third-fixed}", 1)
}

func TestParametersExpandIntoTheCommand(t *testing.T) {
	got, err := expand(toExec("/x", "--a=$(parameters.a)", "$(parameters.l[*])", "$(parameters.o)"), map[string]any{
		"a": "one", "l": []any{"two", 3.0}, "o": map[string]any{"k": true},
	})
	if err != nil || !slices.Equal(got, []string{"/x", "--a=one", "two", "3", `{"k":true}`}) {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := expand(toExec("$(parameters.absent)"), map[string]any{}); err == nil {
		t.Fatal("an undeclared parameter expanded")
	}
}

func toExec(args ...string) []v1alpha2.StringUpTo8192 {
	out := make([]v1alpha2.StringUpTo8192, len(args))
	for i, a := range args {
		out[i] = v1alpha2.StringUpTo8192(a)
	}
	return out
}

// apiKeys is a directory of the target's API binding as a person gives it with --bind.
func apiKeys(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "server"), []byte("https://target.example.com"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

type records struct{ written []*v1alpha2.Switchover }

func (r *records) Write(_ context.Context, keys map[string]string, s *v1alpha2.Switchover) error {
	if keys["server"] != "https://target.example.com" {
		return errors.New("the record goes to another cluster")
	}
	r.written = append(r.written, s)
	return nil
}

const retirePhases = `
    retire:
      steps:
        - {name: remove-source, type: action, actionRef: touch, with: {what: retired}, bind: {api: targetApi}}
    discard:
      steps:
        - {name: remove-target, type: action, actionRef: touch, with: {what: discarded}, bind: {api: targetApi}}
`

// A run that ended writes its record into the target; retire and discard are commands of their own, each behind a
// built-in confirmation, retire only after the run succeeded and discard never after the source was retired.
func TestRetireAndDiscardEndARunAndTheTargetGetsItsRecord(t *testing.T) {
	plan := enginePlan + retirePhases
	b, f, p, dir := engineBundle(t, plan), &fakeEngine{}, &person{}, t.TempDir()
	rec := &records{}
	given := func(o *Options) { o.Records = rec; o.Bind = map[string]string{"targetApi": apiKeys(t)} }
	if err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Until = "precheck" }).Retire(context.Background()); err == nil || !strings.Contains(err.Error(), "has not succeeded") {
		t.Fatalf("a retire before the run ended: %v", err)
	}
	if err := open(t, b, dir, f, p, given).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rec.written) != 1 || rec.written[0].Spec.Outcome != Succeeded || len(rec.written[0].Spec.Phases) != 5 || rec.written[0].Spec.RunBy != "a person" {
		t.Fatalf("records %+v", rec.written)
	}
	if c := rec.written[0].Spec.Phases[1].Steps[0].Confirmations; len(c) != 1 || c[0].By != "a person" {
		t.Fatalf("the record's confirmation %+v", c)
	}
	asked := len(p.asked)
	if err := open(t, b, dir, f, p, given).Retire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(p.asked) != asked+1 || f.called("act retired") != 1 || rec.written[1].Spec.Outcome != "Retired" {
		t.Fatalf("retire: asked %v, calls %v", p.asked, f.calls)
	}
	if err := open(t, b, dir, f, p, given).Discard(context.Background()); err == nil || !strings.Contains(err.Error(), "retired its source") {
		t.Fatalf("a discard after the retire: %v", err)
	}
	if err := open(t, b, dir, f, p, given).Rollback(context.Background()); err == nil {
		t.Fatal("a rollback after the retire")
	}
	// a fresh run discards its target instead
	dir = t.TempDir()
	if err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Until = "precheck" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := open(t, b, dir, f, p, given).Discard(context.Background()); err != nil {
		t.Fatal(err)
	}
	if j, _ := ReadJournal(dir); j.Outcome != Discarded || f.called("act discarded") != 1 {
		t.Fatalf("discard: %s", j.Outcome)
	}
}

// A run that a signal (Ctrl-C, SIGTERM) stops is Interrupted, not Failed: the step it stopped in, its phase and the
// run say so, and the same directory resumes it as a killed program's, the step running again by its action's rules.
func TestASignalledRunIsInterruptedAndResumes(t *testing.T) {
	b, p, dir := engineBundle(t, enginePlan), &person{}, t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakeEngine{signalAt: "third", signal: cancel}
	err := open(t, b, dir, f, p, nil).Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("the signalled run: %v", err)
	}
	j, err := ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	step := j.Phases[2].Steps[0]
	if j.Outcome != Interrupted || j.Phases[2].State != Interrupted || step.State != Interrupted || step.Attempts[0].Ended == nil {
		t.Fatalf("journal: outcome %s, precheck %s, its step %+v", j.Outcome, j.Phases[2].State, step)
	}
	f.signalAt = ""
	given := func(o *Options) { o.Bind = map[string]string{"targetApi": apiKeys(t)} }
	if err := open(t, b, dir, f, p, given).Run(context.Background()); err != nil {
		t.Fatalf("the resumed run: %v", err)
	}
	if j, _ = ReadJournal(dir); j.Outcome != Succeeded || f.called("act third") != 2 {
		t.Fatalf("the resumed run: %s, calls %v", j.Outcome, f.calls)
	}
}

// A signal while the run waits for a person's confirmation interrupts the run there; the confirmation is asked again
// when it resumes.
func TestASignalAtAConfirmationInterruptsTheRun(t *testing.T) {
	b, f, dir := engineBundle(t, enginePlan), &fakeEngine{}, t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := &signalled{cancel: cancel}
	err := open(t, b, dir, f, &person{}, func(o *Options) { o.Confirm = waiting }).Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("the signalled run: %v", err)
	}
	j, _ := ReadJournal(dir)
	if j.Outcome != Interrupted || j.Phases[1].State != Interrupted || j.Phases[1].Steps[0].State != Pending {
		t.Fatalf("journal: %s, restore %s, its step %s", j.Outcome, j.Phases[1].State, j.Phases[1].Steps[0].State)
	}
	p := &person{}
	if err := open(t, b, dir, f, p, func(o *Options) { o.Bind = map[string]string{"targetApi": apiKeys(t)} }).Run(context.Background()); err != nil {
		t.Fatalf("the resumed run: %v", err)
	}
	if len(p.asked) == 0 || !strings.HasPrefix(p.asked[0], "restore.second") {
		t.Fatalf("asked %v", p.asked)
	}
}

// signalled is a person at the terminal who presses Ctrl-C at the first confirmation: the confirmation ends with the
// context's error.
type signalled struct{ cancel func() }

func (s *signalled) Confirm(ctx context.Context, _, _ string, _ []string, _ string) (string, error) {
	s.cancel()
	<-ctx.Done()
	return "", ctx.Err()
}

// A run interrupted while it waits for the confirmation after a step asks for it again when it resumes, instead of
// taking the finished step as confirmed.
func TestASignalAtTheConfirmationAfterAStepAsksItAgain(t *testing.T) {
	b, f, dir := engineBundle(t, strings.Replace(enginePlan, "confirm: before", "confirm: after", 1)), &fakeEngine{}, t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := open(t, b, dir, f, &person{}, func(o *Options) { o.Confirm = &signalled{cancel: cancel} }).Run(ctx); err == nil {
		t.Fatal("the signalled run ended")
	}
	p := &person{}
	if err := open(t, b, dir, f, p, func(o *Options) { o.Bind = map[string]string{"targetApi": apiKeys(t)} }).Run(context.Background()); err != nil {
		t.Fatalf("the resumed run: %v", err)
	}
	if len(p.asked) == 0 || !strings.HasPrefix(p.asked[0], "restore.second: restore.second ran. Go on?") {
		t.Fatalf("asked %v", p.asked)
	}
	if j, _ := ReadJournal(dir); len(j.Phases[1].Steps[0].Confirmation) != 1 || f.called("act once") != 1 {
		t.Fatalf("confirmations %+v, calls %v", j.Phases[1].Steps[0].Confirmation, f.calls)
	}
}

// compat is a CompatChecker that answers in order (whether the platform is there, the error), and then that it is
// there and compatible.
type compat struct {
	answers []compatAnswer
	needs   []bool
}

type compatAnswer struct {
	ok  bool
	err error
}

func (c *compat) Check(_ context.Context, _ map[string]string, need bool) (bool, error) {
	c.needs = append(c.needs, need)
	if len(c.answers) == 0 {
		return true, nil
	}
	a := c.answers[0]
	c.answers = c.answers[1:]
	return a.ok, a.err
}

// The run checks the platform of the target as soon as it has the target's binding, before each step until the
// platform is there and found compatible; an incompatible one stops the run before the step that would act on it.
func TestARunStopsAtATargetOfAnIncompatibleRelease(t *testing.T) {
	b, f, p, dir := engineBundle(t, enginePlan), &fakeEngine{}, &person{}, t.TempDir()
	incompatible := errors.New("the cluster runs Yoink! 0.24.0, whose CRDs do not take what this yoink 0.26.0 writes")
	// the target's binding comes from provision.kubeconfig: before provision.first it has no platform yet, before
	// restore.second it is incompatible
	c := &compat{answers: []compatAnswer{{false, nil}, {false, incompatible}}}
	err := open(t, b, dir, f, p, func(o *Options) { o.Compat = c }).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "restore.second: the cluster of targetApi: the cluster runs Yoink! 0.24.0") {
		t.Fatalf("the run: %v", err)
	}
	if f.called("act once") != 0 || f.called("act first") != 1 || !slices.Equal(c.needs, []bool{false, false}) {
		t.Fatalf("calls %v, checks %v", f.calls, c.needs)
	}
	// once compatible, checked never again
	c.needs = nil
	if err := open(t, b, dir, f, p, func(o *Options) {
		o.Compat = c
		o.Bind = map[string]string{"targetApi": apiKeys(t)}
	}).Run(context.Background()); err != nil {
		t.Fatalf("the resumed run: %v", err)
	}
	if len(c.needs) != 1 {
		t.Fatalf("checks %v", c.needs)
	}
}

// leaseLog is a LeaseKeeper that records what it takes and releases, by binding directory; a directory in gone is
// a cluster that no longer exists, whose API answers with an error.
type leaseLog struct {
	taken, released []string
	gone            map[string]bool
	// refusing: every cluster resets the connection, as a target whose API admits the workstation only once a step routed it
	refusing bool
}

func (l *leaseLog) Take(_ context.Context, binding, _, _ string) error {
	if l.refusing {
		return errors.New("read: connection reset by peer")
	}
	if l.gone[binding] {
		return errors.New("tls: failed to verify certificate")
	}
	l.taken = append(l.taken, binding)
	return nil
}

func (l *leaseLog) Release(_ context.Context, binding, _ string) error {
	if l.gone[binding] {
		return errors.New("tls: failed to verify certificate")
	}
	l.released = append(l.released, binding)
	return nil
}

// A discard step that declares removesTarget takes the target cluster, and the run's lease in it, away: once it is
// done, the discard neither releases that lease nor takes it again when resumed, and says nothing about a lease that
// stays. A discard without such a step still releases the target's lease.
func TestADiscardStepThatRemovesTheTargetTakesItsLeaseWithIt(t *testing.T) {
	removing := strings.Replace(retirePhases, "{what: discarded}, bind: {api: targetApi}}", "{what: discarded}, bind: {api: targetApi}, removesTarget: true}", 1)
	for _, tc := range []struct {
		name, phases string
		released     int
	}{{"removes the target", removing, 0}, {"keeps the target", retirePhases, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			b, f, p, dir := engineBundle(t, enginePlan+tc.phases), &fakeEngine{}, &person{}, t.TempDir()
			keys := apiKeys(t)
			leases := &leaseLog{gone: map[string]bool{}}
			var errOut strings.Builder
			given := func(o *Options) {
				o.Bind = map[string]string{"targetApi": keys}
				o.Leases = leases
				o.Err = &errOut
			}
			if err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Until = "precheck" }).Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			released := len(leases.released)
			f.onAct = func(what string) {
				if what == "discarded" && tc.released == 0 {
					leases.gone[keys] = true
				}
			}
			if err := open(t, b, dir, f, p, given).Discard(context.Background()); err != nil {
				t.Fatal(err)
			}
			if j, _ := ReadJournal(dir); j.Outcome != Discarded {
				t.Fatalf("discard: %s", j.Outcome)
			}
			if got := len(leases.released) - released; got != tc.released || strings.Contains(errOut.String(), "stays") {
				t.Fatalf("released %d (want %d), said %q", got, tc.released, errOut.String())
			}
		})
	}
}

// A discard interrupted after its step removed the target resumes without the target: it takes no lease there again.
func TestADiscardResumedAfterTheTargetWentTakesNoLeaseThere(t *testing.T) {
	phases := strings.Replace(retirePhases, "{what: discarded}, bind: {api: targetApi}}",
		"{what: discarded}, bind: {api: targetApi}, removesTarget: true}\n        - {name: tidy, type: action, actionRef: touch, with: {what: tidied}, bind: {api: targetApi}}", 1)
	b, p, dir := engineBundle(t, enginePlan+phases), &person{}, t.TempDir()
	keys := apiKeys(t)
	leases := &leaseLog{gone: map[string]bool{}}
	given := func(o *Options) { o.Bind = map[string]string{"targetApi": keys}; o.Leases = leases }
	f := &fakeEngine{}
	if err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Until = "precheck" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.signalAt, f.signal = "tidied", cancel
	f.onAct = func(what string) {
		if what == "discarded" {
			leases.gone[keys] = true
		}
	}
	if err := open(t, b, dir, f, p, given).Discard(ctx); err == nil {
		t.Fatal("the interrupted discard ended")
	}
	f.signalAt = ""
	if err := open(t, b, dir, f, p, given).Discard(context.Background()); err != nil {
		t.Fatalf("the resumed discard: %v", err)
	}
	if j, _ := ReadJournal(dir); j.Outcome != Discarded || f.called("act discarded") != 1 {
		t.Fatalf("discard: %s, calls %v", j.Outcome, f.calls)
	}
}

type checkingSteps struct {
	err     error
	checked int
}

func (c *checkingSteps) RunStep(context.Context, *Engine, StepRef, v1alpha2.SwitchoverPlanStep, *StepRecord) error {
	return errors.New("no procedure steps here")
}

func (c *checkingSteps) CheckObjects(context.Context, *Engine) error {
	c.checked++
	return c.err
}

// A new run checks the point of its object restore before it provisions anything: a point the restore would refuse
// stops the run before its first step, and a resumed run, which built its target already, is not checked again.
func TestANewRunChecksItsObjectsBeforeItProvisions(t *testing.T) {
	b, f, p, dir := engineBundle(t, enginePlan), &fakeEngine{}, &person{}, t.TempDir()
	refused := &checkingSteps{err: errors.New("3 objects of the point no class takes")}
	if err := open(t, b, dir, f, p, func(o *Options) { o.Procedures = refused }).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "before provision: 3 objects") {
		t.Fatalf("a point the restore refuses: %v", err)
	}
	if len(f.calls) != 0 || refused.checked != 1 {
		t.Fatalf("the run acted before the check: %v", f.calls)
	}
	fixed := &checkingSteps{}
	if err := open(t, b, dir, f, p, func(o *Options) { o.Procedures, o.Until = fixed, "provision" }).Run(context.Background()); err != nil || fixed.checked != 1 {
		t.Fatalf("the run after the fix: %v, checked %d", err, fixed.checked)
	}
	if err := open(t, b, dir, f, p, func(o *Options) { o.Procedures = fixed; o.Bind = map[string]string{"targetApi": apiKeys(t)} }).Run(context.Background()); err != nil || fixed.checked != 1 {
		t.Fatalf("a resumed run is not checked again: %v, checked %d", err, fixed.checked)
	}
}

// goneAction is a SwitchoverAction that proves the target is gone, as a hosting's lookup of the cluster by its ID that
// exits 0 only on a positive not-found; it binds nothing of the target.
const goneAction = `
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: lookup}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  run: {exec: [/act, absent]}
`

// refused is a CompatChecker of a target whose API refuses every connection.
type refused struct{ checks int }

func (r *refused) Check(context.Context, map[string]string, bool) (bool, error) {
	r.checks++
	return false, errors.New("dial tcp 192.0.2.10:6443: connect: connection refused")
}

// A discard whose removesTarget step declares goneWhen, against a target that no longer answers: the check proves the
// target gone, so the discard skips the target's platform check and lease, records the evidence and runs the step.
// Without goneWhen, or when the check does not prove it gone, an unreachable target fails the discard as before: being
// unreachable is no evidence.
func TestADiscardSkipsATargetOnlyWhenItsGoneCheckProvesItGone(t *testing.T) {
	gone := strings.Replace(retirePhases, "{what: discarded}, bind: {api: targetApi}}",
		"{what: discarded}, bind: {api: targetApi}, removesTarget: true, goneWhen: {actionRef: lookup}}", 1)
	plain := strings.Replace(retirePhases, "{what: discarded}, bind: {api: targetApi}}",
		"{what: discarded}, bind: {api: targetApi}, removesTarget: true}", 1)
	for _, tc := range []struct {
		name, phases, failAct string
		discarded             bool
	}{
		{"proved gone", gone, "", true},
		{"no gone check", plain, "", false},
		{"not proved gone", gone, "absent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, f, p, dir := engineBundle(t, enginePlan+tc.phases+goneAction), &fakeEngine{}, &person{}, t.TempDir()
			keys := apiKeys(t)
			leases := &leaseLog{gone: map[string]bool{}}
			given := func(o *Options) { o.Bind = map[string]string{"targetApi": keys}; o.Leases = leases }
			if err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Until = "precheck" }).Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			// the target is deleted: its API refuses every connection
			leases.gone[keys] = true
			r := &refused{}
			f.failAct = tc.failAct
			err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Compat = r }).Discard(context.Background())
			j, _ := ReadJournal(dir)
			if !tc.discarded {
				if err == nil || !strings.Contains(err.Error(), "connection refused") || j.Outcome == Discarded || f.called("act discarded") != 0 {
					t.Fatalf("an unreachable target without proof: %v, %s, calls %v", err, j.Outcome, f.calls)
				}
				if tc.failAct == "" {
					return
				}
				// Retry the same discard after the hosting lookup recovers.
				f.failAct = ""
				r = &refused{}
				err = open(t, b, dir, f, p, func(o *Options) { given(o); o.Compat = r }).Discard(context.Background())
				j, _ = ReadJournal(dir)
				log, readErr := os.ReadFile(filepath.Join(dir, "logs", "discard-00-remove-target-gone.log"))
				if readErr != nil || string(log) != "absent failed\ncluster c-1: not found\nacting absent\n" {
					t.Fatalf("check log after retry: %q, %v", log, readErr)
				}
			}
			if err != nil || j.Outcome != Discarded || f.called("act discarded") != 1 || r.checks != 0 {
				t.Fatalf("a target proved gone: %v, %s, calls %v, checks %d", err, j.Outcome, f.calls, r.checks)
			}
			if j.TargetGone == nil || j.TargetGone.Action != "lookup" || j.TargetGone.Evidence != "cluster c-1: not found\nacting absent\n" {
				t.Fatalf("the journal keeps the evidence: %+v", j.TargetGone)
			}
		})
	}
}

// A reachable target is checked and leased as before, even when the discard declares a gone check, which never runs.
func TestADiscardOfAReachableTargetChecksItAndNeverRunsTheGoneCheck(t *testing.T) {
	gone := strings.Replace(retirePhases, "{what: discarded}, bind: {api: targetApi}}",
		"{what: discarded}, bind: {api: targetApi}, removesTarget: true, goneWhen: {actionRef: lookup}}", 1)
	b, f, p, dir := engineBundle(t, enginePlan+gone+goneAction), &fakeEngine{}, &person{}, t.TempDir()
	keys := apiKeys(t)
	leases := &leaseLog{gone: map[string]bool{}}
	c := &compat{}
	given := func(o *Options) {
		o.Bind = map[string]string{"targetApi": keys}
		o.Leases = leases
		o.Reachable = func(context.Context, string) bool { return true }
	}
	if err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Until = "precheck" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := open(t, b, dir, f, p, func(o *Options) { given(o); o.Compat = c }).Discard(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.called("act absent") != 0 || len(c.needs) == 0 {
		t.Fatalf("a reachable target: calls %v, checks %v", f.calls, c.needs)
	}
	if j, _ := ReadJournal(dir); j.TargetGone != nil {
		t.Fatalf("a reachable target was taken for gone: %+v", j.TargetGone)
	}
}

// The journal records the Yoink! build of the run's commands, once for each build from when it first ran, so a hosting
// can keep the target's platform on the run's build while the run lasts; a resume by another build says so (exercise 3:
// the run's build moved with every refetch of the bindings, and nothing recorded which build ran which part).
func TestTheJournalRecordsEachBuildOfTheRunsCommands(t *testing.T) {
	b, f, p, dir := engineBundle(t, enginePlan), &fakeEngine{}, &person{}, t.TempDir()
	build := func(v string) func(*Options) { return func(o *Options) { o.Build = v } }
	open(t, b, dir, f, p, build("0.0.0-main.gaaaaaaa"))
	open(t, b, dir, f, p, build("0.0.0-main.gaaaaaaa"))
	var errs strings.Builder
	e := open(t, b, dir, f, p, func(o *Options) { o.Build, o.Err = "0.0.0-main.gbbbbbbb", &errs })
	j, err := ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	var builds []string
	for _, r := range j.Builds {
		builds = append(builds, r.Build)
	}
	if strings.Join(builds, ",") != "0.0.0-main.gaaaaaaa,0.0.0-main.gbbbbbbb" || e.Journal.lastBuild() != "0.0.0-main.gbbbbbbb" {
		t.Fatalf("builds %v", builds)
	}
	if !strings.Contains(errs.String(), "this program is Yoink! 0.0.0-main.gbbbbbbb; the run's earlier commands ran 0.0.0-main.gaaaaaaa") {
		t.Fatalf("the resume said %q", errs.String())
	}
}

// A binding a step of the run provided on the disk reaches the commands after the run as it reaches a resumed run: the
// discard, the rollback and the retire find it, so their steps and the target's lease need no --bind of it.
func TestABindingTheRunProvidedReachesTheCommandsAfterIt(t *testing.T) {
	plan := strings.Replace(enginePlan, "binding: true, secret: true", "binding: true", 1)
	for _, command := range []string{"discard", "rollback", "retire"} {
		t.Run(command, func(t *testing.T) {
			b, f, p, dir := engineBundle(t, plan+retirePhases), &fakeEngine{}, &person{}, t.TempDir()
			leases := &leaseLog{gone: map[string]bool{}}
			until := "precheck"
			if command == "retire" {
				until = "verify"
			}
			if err := open(t, b, dir, f, p, func(o *Options) { o.Leases = leases; o.Until = until }).Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			taken := len(leases.taken)
			e := open(t, b, dir, f, p, func(o *Options) { o.Leases = leases })
			var err error
			switch command {
			case "discard":
				err = e.Discard(context.Background())
			case "rollback":
				err = e.Rollback(context.Background())
			default:
				err = e.Retire(context.Background())
			}
			if err != nil {
				t.Fatalf("%s without --bind of the provided binding: %v", command, err)
			}
			if len(leases.taken) == taken {
				t.Fatalf("%s took no lease in the target", command)
			}
		})
	}
}

// A target that a step provides is leased and checked before the first step that reaches it, not before every action
// once the binding exists: a step between, which never reaches the target, may be what makes it reachable (exercise
// four's run 3: the VPN promotion that routes the new cluster's API failed on the target's lease it never needed).
func TestATargetIsLeasedOnlyBeforeAStepThatReachesIt(t *testing.T) {
	plan := strings.Replace(enginePlan, "binding: true, secret: true", "binding: true", 1)
	plan = strings.Replace(plan,
		"        - {name: kubeconfig, type: action, actionRef: kubeconfig}\n",
		"        - {name: kubeconfig, type: action, actionRef: kubeconfig}\n        - {name: route, type: action, actionRef: route}\n", 1)
	plan = strings.Replace(plan, "kind: SwitchoverPlan\n", `kind: SwitchoverAction
metadata: {name: route}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  run: {exec: [/act, route]}
  idempotent: true
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverPlan
`, 1)
	b, f, p, dir := engineBundle(t, plan), &fakeEngine{}, &person{}, t.TempDir()
	leases := &leaseLog{gone: map[string]bool{}, refusing: true}
	f.onAct = func(name string) {
		if name == "route" {
			leases.refusing = false
		}
	}
	if err := open(t, b, dir, f, p, func(o *Options) { o.Leases = leases; o.Until = "provision" }).Run(context.Background()); err != nil {
		t.Fatalf("a step that never reaches the target failed on its lease: %v", err)
	}
	if len(leases.taken) != 1 {
		t.Fatalf("the target's lease: taken %v, want once, before provision.first", leases.taken)
	}

	// resumed after the routing step failed: the run's start takes no lease of the target either, as its next step
	// never reaches it (exercise four's run 3 resumed into the same reset connection)
	b, f, dir = engineBundle(t, plan), &fakeEngine{failAct: "route"}, t.TempDir()
	leases = &leaseLog{gone: map[string]bool{}, refusing: true}
	if err := open(t, b, dir, f, p, func(o *Options) { o.Leases = leases; o.Until = "provision" }).Run(context.Background()); err == nil {
		t.Fatal("the routing step's failure did not fail the run")
	}
	f.failAct = ""
	f.onAct = func(name string) {
		if name == "route" {
			leases.refusing = false
		}
	}
	if err := open(t, b, dir, f, p, func(o *Options) { o.Leases = leases; o.Until = "provision" }).Run(context.Background()); err != nil {
		t.Fatalf("the resumed run failed on the target's lease before the routing step: %v", err)
	}
}

// A discard or a rollback runs no step of the run again: with --accept-plan-change it takes a plan that changed in steps
// that completed (an action's code fixed after its step succeeded), and the journal records each as completed under an
// earlier plan. A forward run still refuses such a change, and a rollback refuses one in a step that succeeded whose undo it
// would run with the changed definition. A failed action with an undo keeps its definition for a forward run; a discard
// and a rollback take its changed definition, record it as failed under an earlier plan, and a rollback says that it
// undoes it as the plan now defines it.
func TestADiscardOrRollbackTakesAChangedPlanInStepsThatCompleted(t *testing.T) {
	plan := enginePlan + retirePhases
	// the code of the kubeconfig action, which has no undo, and the parameters of provision.first, which has one
	codeFixed := strings.Replace(plan, "run: {exec: [/act, kubeconfig, kubeconfig]}", "run: {exec: [/act, kubeconfig, kubeconfig, fixed]}", 1)
	bothFixed := strings.Replace(codeFixed, "with: {what: first, also: [x, y]}", "with: {what: first}", 1)
	bind := map[string]string{"targetApi": apiKeys(t)}
	p := &person{}
	ran := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := open(t, engineBundle(t, plan), dir, &fakeEngine{}, p, func(o *Options) { o.Until = "restore"; o.Bind = bind }).Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("discard", func(t *testing.T) {
		dir, f := ran(t), &fakeEngine{}
		changed := engineBundle(t, bothFixed)
		if _, err := Open(Options{Bundle: changed, Dir: dir, Engine: f, Command: "discard"}); err == nil ||
			!strings.Contains(err.Error(), "provision.kubeconfig") || !strings.Contains(err.Error(), "--accept-plan-change") {
			t.Fatalf("a discard of a changed completed step without accept: %v", err)
		}
		e := open(t, changed, dir, f, p, func(o *Options) { o.Command, o.AcceptPlanChange, o.Bind = "discard", true, bind })
		if err := e.Discard(context.Background()); err != nil {
			t.Fatalf("the discard with the accepted plan: %v", err)
		}
		j, _ := ReadJournal(dir)
		if j.Outcome != Discarded || f.called("act discarded") != 1 || f.called("act kubeconfig") != 0 {
			t.Fatalf("discard: %s, calls %v", j.Outcome, f.calls)
		}
		earlier := map[string]bool{}
		for _, ph := range j.Phases {
			for _, s := range ph.Steps {
				if s.EarlierPlan != "" {
					earlier[ph.Name+"."+s.Name] = true
				}
			}
		}
		if len(earlier) != 2 || !earlier["provision.kubeconfig"] || !earlier["provision.first"] {
			t.Fatalf("steps completed under an earlier plan: %v", earlier)
		}
		if err := open(t, changed, dir, f, p, func(o *Options) { o.Bind = bind }).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "earlier plan") {
			t.Fatalf("a run after the discard took steps of an earlier plan: %v", err)
		}
	})

	t.Run("forward run", func(t *testing.T) {
		dir := ran(t)
		if _, err := Open(Options{Bundle: engineBundle(t, codeFixed), Dir: dir, Engine: &fakeEngine{}, AcceptPlanChange: true}); err == nil ||
			!strings.Contains(err.Error(), "the step provision.kubeconfig, which succeeded in the run") {
			t.Fatalf("a forward run of a changed completed step: %v", err)
		}
	})

	t.Run("rollback", func(t *testing.T) {
		dir, f := ran(t), &fakeEngine{}
		if _, err := Open(Options{Bundle: engineBundle(t, bothFixed), Dir: dir, Engine: f, Command: "rollback", AcceptPlanChange: true}); err == nil ||
			!strings.Contains(err.Error(), "provision.first") || !strings.Contains(err.Error(), "undo") {
			t.Fatalf("a rollback that would undo a changed step: %v", err)
		}
		e := open(t, engineBundle(t, codeFixed), dir, f, p, func(o *Options) { o.Command, o.AcceptPlanChange, o.Bind = "rollback", true, bind })
		if err := e.Rollback(context.Background()); err != nil {
			t.Fatalf("the rollback with the accepted plan: %v", err)
		}
		if want := []string{"undo once", "undo first"}; !slices.Equal(f.calls, want) {
			t.Fatalf("undo %v, want %v", f.calls, want)
		}
	})

	t.Run("failed action with an undo", func(t *testing.T) {
		failed := t.TempDir()
		if err := open(t, engineBundle(t, plan), failed, &fakeEngine{failAct: "third", failsInPart: true}, p, func(o *Options) { o.Bind = bind }).Run(context.Background()); err == nil {
			t.Fatal("the failing step ran")
		}
		changed := engineBundle(t, strings.Replace(plan, "with: {what: third}", "with: {what: third-fixed}", 1))
		copied := func(t *testing.T) string {
			t.Helper()
			dir := t.TempDir()
			if err := os.CopyFS(dir, os.DirFS(failed)); err != nil {
				t.Fatal(err)
			}
			return dir
		}
		if _, err := Open(Options{Bundle: changed, Dir: copied(t), Engine: &fakeEngine{}, AcceptPlanChange: true}); err == nil ||
			!strings.Contains(err.Error(), "precheck.third, a failed action with an undo") || !strings.Contains(err.Error(), "start a new run instead") {
			t.Fatalf("a forward run of a changed failed action with an undo: %v", err)
		}
		for _, command := range []string{"discard", "rollback"} {
			t.Run(command, func(t *testing.T) {
				dir, f, out := copied(t), &fakeEngine{}, &strings.Builder{}
				if _, err := Open(Options{Bundle: changed, Dir: dir, Engine: f, Command: command}); err == nil ||
					!strings.Contains(err.Error(), "precheck.third") || !strings.Contains(err.Error(), "--accept-plan-change") {
					t.Fatalf("a %s of a changed failed action with an undo without accept: %v", command, err)
				}
				e := open(t, changed, dir, f, p, func(o *Options) { o.Command, o.AcceptPlanChange, o.Bind, o.Out = command, true, bind, out })
				var err error
				if command == "discard" {
					err = e.Discard(context.Background())
				} else {
					err = e.Rollback(context.Background())
				}
				if err != nil {
					t.Fatalf("the %s with the accepted plan: %v", command, err)
				}
				j, _ := ReadJournal(dir)
				third := j.findPhase("precheck").findStep("third")
				if third.EarlierPlan == "" {
					t.Fatalf("the failed step keeps no earlier plan: %+v", third)
				}
				switch command {
				case "discard":
					if j.Outcome != Discarded || f.called("act discarded") != 1 || f.called("undo") != 0 {
						t.Fatalf("discard: %s, calls %v", j.Outcome, f.calls)
					}
				case "rollback":
					// the undo of the failed step is the plan's as it is now
					if want := []string{"undo third-fixed", "undo once", "undo first"}; j.Outcome != RolledBack || !slices.Equal(f.calls, want) {
						t.Fatalf("rollback: %s, undo %v, want %v", j.Outcome, f.calls, want)
					}
					if !strings.Contains(out.String(), "precheck.third: undo, as the plan now defines it: the step failed under the earlier plan") {
						t.Fatalf("the rollback did not say the undo changed:\n%s", out)
					}
				}
			})
		}
	})
}

// withoutUndo is the engine plan whose actions have no undo: a run of it leaves no effect a rollback would take back.
func withoutUndo(plan string) string {
	plan = strings.Replace(plan, "  undo: {exec: [/undo, '$(parameters.what)']}\n", "", 1)
	return strings.Replace(plan, "  undo: {exec: [/undo, once]}\n", "", 1)
}

// abandoning opens the run in dir for switchover abandon.
func abandoning(t *testing.T, b *Bundle, dir string, leases LeaseKeeper, bind map[string]string) *Engine {
	t.Helper()
	return open(t, b, dir, &fakeEngine{}, &person{}, func(o *Options) { o.Command, o.Leases, o.Bind = "abandon", leases, bind })
}

// A run given up with abandon gives back the leases it holds, is recorded as abandoned and is closed: no command takes
// it again.
func TestAnAbandonedRunGivesBackItsLeasesAndIsClosed(t *testing.T) {
	b, f, p, dir := engineBundle(t, withoutUndo(enginePlan)+retirePhases), &fakeEngine{failAct: "third"}, &person{}, t.TempDir()
	keys := apiKeys(t)
	bind := map[string]string{"targetApi": keys}
	leases := &leaseLog{gone: map[string]bool{}}
	if err := open(t, b, dir, f, p, func(o *Options) { o.Leases, o.Bind = leases, bind }).Run(context.Background()); err == nil {
		t.Fatal("the failing step ran")
	}
	if len(leases.taken) == 0 || len(leases.released) != 0 {
		t.Fatalf("the failed run's leases: taken %v, released %v", leases.taken, leases.released)
	}
	if err := abandoning(t, b, dir, leases, bind).Abandon(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(leases.released, []string{keys}) {
		t.Fatalf("released %v, want the target's", leases.released)
	}
	j, _ := ReadJournal(dir)
	if j.Outcome != Abandoned || j.Abandonment == nil || j.Abandonment.By != "a person" || len(j.Abandonment.LeftEffects) != 0 || j.Ended == nil || len(j.Leases) != 0 {
		t.Fatalf("journal %s %+v, leases %v", j.Outcome, j.Abandonment, j.Leases)
	}
	e := open(t, b, dir, f, p, func(o *Options) { o.Leases, o.Bind = leases, bind })
	for name, command := range map[string]func(context.Context) error{"run": e.Run, "rollback": e.Rollback, "retire": e.Retire, "discard": e.Discard} {
		if err := command(context.Background()); err == nil || !strings.Contains(err.Error(), "abandoned") {
			t.Fatalf("%s of an abandoned run: %v", name, err)
		}
	}
	if err := abandoning(t, b, dir, leases, bind).Abandon(context.Background(), false); err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Fatalf("a second abandon: %v", err)
	}
}

// abandon refuses a run with effects an undo has not taken back, naming them and the commands that take them back;
// --leave-effects abandons it all the same and the journal records the effects it left. A plan that changed since the
// run does not keep it from being abandoned.
func TestAbandonRefusesEffectsAnUndoHasNotTakenBackUnlessTheyAreLeft(t *testing.T) {
	b, p, dir := engineBundle(t, enginePlan+retirePhases), &person{}, t.TempDir()
	keys := apiKeys(t)
	bind := map[string]string{"targetApi": keys}
	leases := &leaseLog{gone: map[string]bool{}}
	if err := open(t, b, dir, &fakeEngine{failAct: "third"}, p, func(o *Options) { o.Leases, o.Bind = leases, bind }).Run(context.Background()); err == nil {
		t.Fatal("the failing step ran")
	}
	// the plan changed in the failed action with an undo: no run, rollback or discard takes it
	changed := engineBundle(t, strings.Replace(enginePlan+retirePhases, "with: {what: third}", "with: {what: third-fixed}", 1))
	err := abandoning(t, changed, dir, leases, bind).Abandon(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "provision.first, restore.second, precheck.third") ||
		!strings.Contains(err.Error(), "rollback") || !strings.Contains(err.Error(), "discard") || !strings.Contains(err.Error(), "--leave-effects") {
		t.Fatalf("abandon of a run with effects: %v", err)
	}
	if j, _ := ReadJournal(dir); j.Abandonment != nil || len(leases.released) != 0 {
		t.Fatalf("the refused abandon closed the run or gave back %v", leases.released)
	}
	if err := abandoning(t, changed, dir, leases, bind).Abandon(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	j, _ := ReadJournal(dir)
	if j.Outcome != Abandoned || j.Abandonment == nil || !slices.Equal(j.Abandonment.LeftEffects, []string{"provision.first", "restore.second", "precheck.third"}) {
		t.Fatalf("journal %s %+v", j.Outcome, j.Abandonment)
	}
	if !slices.Equal(leases.released, []string{keys}) {
		t.Fatalf("released %v", leases.released)
	}
}

// A lease abandon cannot give back keeps the run open, so that abandon can be run again: a lease it holds in a cluster
// without keys here, or one whose cluster refuses. A lease it gave back is no longer the run's.
func TestAbandonKeepsTheRunOpenWhileALeaseStays(t *testing.T) {
	b, p, dir := engineBundle(t, withoutUndo(enginePlan)), &person{}, t.TempDir()
	keys := apiKeys(t)
	bind := map[string]string{"targetApi": keys}
	leases := &leaseLog{gone: map[string]bool{}}
	if err := open(t, b, dir, &fakeEngine{}, p, func(o *Options) { o.Leases, o.Bind, o.Until = leases, bind, "restore" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// the binding came from the secret kubeconfig output, gone with the program
	if err := abandoning(t, b, dir, leases, nil).Abandon(context.Background(), false); err == nil || !strings.Contains(err.Error(), "--bind targetApi=") {
		t.Fatalf("abandon without the target's keys: %v", err)
	}
	leases.gone[keys] = true
	if err := abandoning(t, b, dir, leases, bind).Abandon(context.Background(), false); err == nil || !strings.Contains(err.Error(), "targetApi") {
		t.Fatalf("abandon with a refusing target: %v", err)
	}
	if j, _ := ReadJournal(dir); j.Abandonment != nil || !slices.Equal(j.Leases, []string{"targetApi"}) {
		t.Fatalf("the run closed with a lease that stays: %+v %v", j.Abandonment, j.Leases)
	}
	leases.gone[keys] = false
	if err := abandoning(t, b, dir, leases, bind).Abandon(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

// abandon needs a run: a directory without a journal gets none started.
func TestAbandonNeedsARun(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(Options{Bundle: engineBundle(t, enginePlan), Dir: dir, Command: "abandon"}); err == nil || !strings.Contains(err.Error(), "no run") {
		t.Fatalf("abandon of an empty directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, JournalFile)); err == nil {
		t.Fatal("abandon started a run")
	}
}

// A failed step of the discard, rollback or retire phase is never undone (rollbackActions skips those phases), so a
// failed action with an undo there keeps no definition to protect: with --accept-plan-change the command that runs the
// phase takes the step's fixed definition and runs it again. A failed action with an undo in a phase of the run still
// keeps its definition.
func TestAFailedStepOfTheDiscardTakesAFixedPlan(t *testing.T) {
	plan := enginePlan + retirePhases
	bind := map[string]string{"targetApi": apiKeys(t)}
	p, dir := &person{}, t.TempDir()
	if err := open(t, engineBundle(t, plan), dir, &fakeEngine{}, p, func(o *Options) { o.Until = "restore"; o.Bind = bind }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := open(t, engineBundle(t, plan), dir, &fakeEngine{failAct: "discarded"}, p, func(o *Options) { o.Command, o.Bind = "discard", bind }).Discard(context.Background()); err == nil {
		t.Fatal("the failing discard step ran")
	}
	fixed := engineBundle(t, strings.Replace(plan, "with: {what: discarded}", "with: {what: discarded-fixed}", 1))
	if _, err := Open(Options{Bundle: fixed, Dir: dir, Engine: &fakeEngine{}, Command: "discard"}); err == nil ||
		!strings.Contains(err.Error(), "discard.remove-target") || !strings.Contains(err.Error(), "--accept-plan-change") {
		t.Fatalf("a fixed discard step without accept: %v", err)
	}
	f := &fakeEngine{}
	if err := open(t, fixed, dir, f, p, func(o *Options) { o.Command, o.AcceptPlanChange, o.Bind = "discard", true, bind }).Discard(context.Background()); err != nil {
		t.Fatalf("the discard with the fixed step: %v", err)
	}
	if j, _ := ReadJournal(dir); j.Outcome != Discarded || f.called("act discarded-fixed") != 1 {
		t.Fatalf("discard: %s, calls %v", j.Outcome, f.calls)
	}
}

// An interrupted step may have acted in part, as a failed one may: a changed definition is taken on the same terms. An
// interrupted step of the discard (which no rollback undoes) takes its fixed definition with --accept-plan-change and
// runs again; an interrupted action with an undo in a phase of the run keeps its definition.
func TestAnInterruptedStepTakesAFixedPlanAsAFailedOneDoes(t *testing.T) {
	plan := enginePlan + retirePhases
	bind := map[string]string{"targetApi": apiKeys(t)}
	p, dir := &person{}, t.TempDir()
	if err := open(t, engineBundle(t, plan), dir, &fakeEngine{}, p, func(o *Options) { o.Until = "restore"; o.Bind = bind }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := open(t, engineBundle(t, plan), dir, &fakeEngine{signalAt: "discarded", signal: cancel}, p, func(o *Options) { o.Command, o.Bind = "discard", bind }).Discard(ctx); err == nil {
		t.Fatal("the interrupted discard ended")
	}
	fixed := engineBundle(t, strings.Replace(plan, "with: {what: discarded}", "with: {what: discarded-fixed}", 1))
	f := &fakeEngine{}
	if err := open(t, fixed, dir, f, p, func(o *Options) { o.Command, o.AcceptPlanChange, o.Bind = "discard", true, bind }).Discard(context.Background()); err != nil {
		t.Fatalf("the discard with the fixed step: %v", err)
	}
	if j, _ := ReadJournal(dir); j.Outcome != Discarded || f.called("act discarded-fixed") != 1 {
		t.Fatalf("discard: %s, calls %v", j.Outcome, f.calls)
	}

	interrupted := t.TempDir()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	if err := open(t, engineBundle(t, plan), interrupted, &fakeEngine{signalAt: "third", signal: cancel2}, p, func(o *Options) { o.Bind = bind }).Run(ctx2); err == nil {
		t.Fatal("the interrupted step ran")
	}
	changed := engineBundle(t, strings.Replace(plan, "with: {what: third}", "with: {what: third-fixed}", 1))
	if _, err := Open(Options{Bundle: changed, Dir: interrupted, Engine: &fakeEngine{}, AcceptPlanChange: true}); err == nil || !strings.Contains(err.Error(), "an interrupted action with an undo") {
		t.Fatalf("a change of an interrupted action with an undo: %v", err)
	}
}
