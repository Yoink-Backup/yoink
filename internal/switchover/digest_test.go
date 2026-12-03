package switchover

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The digest a run's journal pins covers what the run executes, not only the plan: the actions its steps name and the
// runtimes they run in (their image and inline scripts), the binding formats of its bindings, and the content of the
// policy documents beside the plan. Changing any of them changes the digest, so a plan that was reviewed cannot
// run different code under the same digest; changing what the plan does not use leaves it as it is.
func TestThePlanDigestCoversTheActionsRuntimesAndPolicies(t *testing.T) {
	base := engineBundle(t, enginePlan)
	for name, change := range map[string][2]string{
		"an action's command":         {"run: {exec: [/act, once]}", "run: {exec: [/act, twice]}"},
		"an action's undo":            {"undo: {exec: [/undo, once]}", "undo: {exec: [/undo, all]}"},
		"a runtime's inline script":   {`helper.sh: "true"`, `helper.sh: "rm -rf /work"`},
		"a runtime's image":           {"0000000000000000000000000000000000000000000000000000000000000002", "0000000000000000000000000000000000000000000000000000000000000003"},
		"a binding format's variable": {"metadata: {name: kubernetes-api}\nspec: {}", "metadata: {name: kubernetes-api}\nspec: {env: {KUBE_TOKEN: token}}"},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(enginePlan, change[0]) {
				t.Fatalf("the test plan has no %q", change[0])
			}
			changed := engineBundle(t, strings.Replace(enginePlan, change[0], change[1], 1))
			if changed.Digest == base.Digest {
				t.Fatalf("the digest stayed %s", base.Digest)
			}
		})
	}
	t.Run("an action no step names", func(t *testing.T) {
		extra := enginePlan + "---\napiVersion: backup.yoink-backup.org/v1alpha2\nkind: SwitchoverAction\nmetadata: {name: unused}\n" +
			"spec:\n  runtimeRef: {kind: ClusterBackupRuntime, name: shell}\n  run: {exec: [/act, unused]}\n"
		if got := engineBundle(t, extra).Digest; got != base.Digest {
			t.Fatalf("the digest changed to %s", got)
		}
	})
}

// A phase's digest covers the actions and runtimes of its own steps: a changed action is a change in every phase that
// runs it, so a run that started such a phase refuses it, and one that has not started it asks for
// --accept-plan-change.
func TestAChangedActionIsAChangeInThePhasesThatRunIt(t *testing.T) {
	b, f, p, dir := engineBundle(t, enginePlan), &fakeEngine{}, &person{}, t.TempDir()
	if err := open(t, b, dir, f, p, func(o *Options) { o.Until = "provision" }).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	once := engineBundle(t, strings.Replace(enginePlan, "run: {exec: [/act, once]}", "run: {exec: [/act, twice]}", 1))
	if _, err := Open(Options{Bundle: once, Dir: dir, Engine: f}); err == nil || !strings.Contains(err.Error(), "changed in restore, which the run") {
		t.Fatalf("an action of an unstarted phase changed: %v", err)
	}
	touch := engineBundle(t, strings.Replace(enginePlan, "undo: {exec: [/undo, '$(parameters.what)']}", "undo: {exec: [/undo, all]}", 1))
	if _, err := Open(Options{Bundle: touch, Dir: dir, Engine: f}); err == nil || !strings.Contains(err.Error(), "the step provision.first, which succeeded in the run") {
		t.Fatalf("an action of a started phase changed: %v", err)
	}
	script := engineBundle(t, strings.Replace(enginePlan, `helper.sh: "true"`, `helper.sh: "false"`, 1))
	if _, err := Open(Options{Bundle: script, Dir: dir, Engine: f}); err == nil || !strings.Contains(err.Error(), ", which succeeded in the run") {
		t.Fatalf("the runtime of a started phase changed: %v", err)
	}
}

// A policy document beside the plan is part of the digest by its content, and the run hands the procedure the
// content it loaded with the plan: a file changed after the plan was loaded changes nothing the run executes.
func TestAPolicyDocumentBesideThePlanIsPinnedByItsContent(t *testing.T) {
	dir := t.TempDir()
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "plan.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(dir, "plan.yaml")
	policy := filepath.Join(dir, "policy-hosting.yaml")
	hosting, err := os.ReadFile(filepath.Join("testdata", "fresh", "policy-hosting.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string][]byte{plan: raw, policy: hosting} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	load := func() *Bundle {
		b, err := Load([]string{plan, filepath.Join("testdata", "actions.yaml")})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := load()
	edited := strings.Replace(string(hosting), `name: "mesh-*"`, `name: "*"`, 1)
	if edited == string(hosting) {
		t.Fatal("the test policy has no mesh-* rule")
	}
	if err := os.WriteFile(policy, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if after := load(); after.Digest == before.Digest {
		t.Fatal("a changed policy document left the digest as it was")
	}
	work := t.TempDir()
	args, err := before.PolicyArgs(work)
	if err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(filepath.Join(work, strings.TrimPrefix(args[len(args)-1], PolicyMount+"/")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(written), `"mesh-*"`) {
		t.Fatalf("the run took the policy as it is now, not as the plan loaded it: %s", written)
	}
}

// A policy document beside the plan that cannot be read is a problem of the plan, which switchover plan names.
func TestAnUnreadablePolicyDocumentIsAProblem(t *testing.T) {
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "plan.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Load([]string{plan, filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	if problems := Validate(b); !slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, "objects: policy document 6:") }) {
		t.Fatalf("problems: %v", problems)
	}
}

// A step's digest covers what decides it: a removesTarget step's goneWhen action, with that action's runtime, as an
// action step's own action. Otherwise the code that proves a target gone could change under a run unseen, since no
// step names that action as its own.
func TestAGoneCheckIsPartOfItsStepsDigest(t *testing.T) {
	confirm := strings.Replace(retirePhases,
		"{name: remove-target, type: action, actionRef: touch, with: {what: discarded}, bind: {api: targetApi}}",
		"{name: remove-target, type: confirm, message: Delete the target., removesTarget: true, goneWhen: {actionRef: lookup}}", 1)
	b := engineBundle(t, enginePlan+confirm+goneAction)
	before := stepDigests(b)
	for name, change := range map[string]func(*Bundle){
		"the action": func(b *Bundle) {
			b.Actions["lookup"].Spec.Run.Exec = append(b.Actions["lookup"].Spec.Run.Exec, "--quietly")
		},
		"its runtime": func(b *Bundle) {
			rt := b.Runtimes[b.Actions["lookup"].Spec.RuntimeRef.Name]
			rt.Spec.Image.Digest = "sha256:" + strings.Repeat("9", 64)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := engineBundle(t, enginePlan+confirm+goneAction)
			change(b)
			after := stepDigests(b)
			if after["discard.remove-target"] == before["discard.remove-target"] {
				t.Fatalf("a change of %s leaves the step's digest %s", name, after["discard.remove-target"])
			}
			// the runtime is also the other step's action's (shell), the action is the gone check's alone
			if name == "the action" && after["retire.remove-source"] != before["retire.remove-source"] {
				t.Fatalf("a change of the gone check's %s changed another step's digest", name)
			}
		})
	}
}
