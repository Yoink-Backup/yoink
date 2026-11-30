package switchover

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// The review documents of the two example plans of docs/switchover.md, a fresh drill and an adopt move, are what
// `switchover plan` prints for them: every step with what it runs and its undo, every confirmation, the bindings to
// give and no problem.
func TestThePlanReportOfTheExamplePlans(t *testing.T) {
	for _, name := range []string{"fresh", "adopt"} {
		t.Run(name, func(t *testing.T) {
			b, err := Load([]string{filepath.Join("testdata", name, "plan.yaml"), filepath.Join("testdata", "actions.yaml")})
			if err != nil {
				t.Fatal(err)
			}
			r := Report(b)
			if len(r.Problems) != 0 {
				t.Fatalf("problems: %v", r.Problems)
			}
			var out bytes.Buffer
			r.WriteText(&out)
			golden := filepath.Join("testdata", name, "plan.golden")
			if *update {
				if err := os.WriteFile(golden, out.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if out.String() != string(want) {
				t.Fatalf("the report differs from %s (go test -run %s -update):\n%s", golden, t.Name(), out.String())
			}
		})
	}
}

func TestAPlanThatCannotRunIsRefusedWithEveryProblem(t *testing.T) {
	b, err := Load([]string{filepath.Join("testdata", "fresh", "plan.yaml"), filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	p := &b.Plan.Spec
	p.Target.Cluster = p.Source.Cluster
	steps := p.Phases.Provision.Steps
	steps[0].ActionRef = "absent"
	delete(steps[1].With, "cluster")
	steps[2].Bind = map[string]string{"api": "nobody"}
	steps[3].Bind = map[string]string{"api": "forge"}
	// a binding used before the step that provides it
	p.Phases.Provision.Steps = append([]v1alpha2.SwitchoverPlanStep{steps[4]}, steps[:4]...)
	p.Phases.Restore.Steps[2].Type = "data"
	p.Data.Map = append(p.Data.Map, p.Data.Map[0])
	p.Data.Via, p.Data.Namespace = "workstation", ""
	p.Phases.Restore.Steps[2].Bind = map[string]string{"reader": "repositoryReader", "keys": "restoreMaster"}
	problems := Validate(b)
	for _, want := range []string{
		"a fresh switchover's target is a cluster of its own",
		"provision.definition-applied: the files declare no SwitchoverAction absent",
		"provision.kubeconfig: action cluster-kubeconfig needs the parameter cluster",
		"provision.apps-synced binds api to nobody, which spec.bindings does not declare",
		"provision.stores-ready: binding forge is a git-token, action crossplane-await-ready's api a kubernetes-api",
		"provision.datasets-registered uses binding targetApi before provision.kubeconfig provides it",
		"data: shop/orders is mapped twice",
		"restore.data: this program restores a data step's points via the cluster only",
		"restore.data: a data step needs spec.data.namespace",
		"restore.data: a data step binds master",
		"restore.data: a data step has no binding keys",
	} {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
			t.Errorf("no problem says %q:\n%s", want, strings.Join(problems, "\n"))
		}
	}
}

func TestOneSwitchoverRunsOnePlan(t *testing.T) {
	plan := filepath.Join("testdata", "fresh", "plan.yaml")
	if _, err := Load([]string{plan, plan}); err == nil || !strings.Contains(err.Error(), "a second SwitchoverPlan") {
		t.Fatalf("two plans: %v", err)
	}
	if _, err := Load([]string{filepath.Join("testdata", "actions.yaml")}); err == nil || !strings.Contains(err.Error(), "no SwitchoverPlan") {
		t.Fatalf("no plan: %v", err)
	}
	typo := filepath.Join(t.TempDir(), "plan.yaml")
	raw, _ := os.ReadFile(plan)
	if err := os.WriteFile(typo, bytes.Replace(raw, []byte("unmapped: skip"), []byte("unmaped: skip"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load([]string{typo}); err == nil || !strings.Contains(err.Error(), "unmaped") {
		t.Fatalf("a misspelt field: %v", err)
	}
}

func TestThePolicyDocumentsBecomeTheProceduresArguments(t *testing.T) {
	b, err := Load([]string{filepath.Join("testdata", "fresh", "plan.yaml"), filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	args, err := b.PolicyArgs()
	if err != nil {
		t.Fatal(err)
	}
	if args[0] != "--policy" || args[1] != "/procedure/policy-base.json" || args[len(args)-2] != "--policy-json" ||
		!strings.Contains(args[len(args)-1], `"format":"cluster-state-policy/v1"`) {
		t.Fatalf("policy arguments: %q", args)
	}
}

// A plan whose policy leaves objects of the point unmatched cannot run under unmatched: fail, and its review says so
// with each object; under skip or carry they are listed but no problem. A transform that failed is a problem in every
// case: the restore would fail on that object.
func TestUnmatchedObjectsAreProblemsUnderFail(t *testing.T) {
	classification := map[string]any{
		"unmatched": []any{"core/secrets shop/generated", "core/configmaps shop/state"},
		"failed":    map[string]any{"core/secrets shop/endpoint": "test failed at /data/endpoint"},
	}
	problems := ClassificationProblems("fail", classification)
	for _, want := range []string{
		"objects: 2 objects of the point no class takes (unmatched: fail): core/secrets shop/generated",
		"core/configmaps shop/state",
		"objects: core/secrets shop/endpoint: test failed at /data/endpoint",
	} {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
			t.Errorf("no problem says %q:\n%s", want, strings.Join(problems, "\n"))
		}
	}
	for _, policy := range []string{"skip", "carry"} {
		if got := ClassificationProblems(policy, classification); len(got) != 1 {
			t.Errorf("unmatched: %s: %v", policy, got)
		}
	}
	if got := ClassificationProblems("", map[string]any{"unmatched": []any{"core/secrets shop/x"}}); len(got) != 1 {
		t.Errorf("the default is fail: %v", got)
	}
	if got := ClassificationProblems("fail", map[string]any{"unmatched": []any{}}); len(got) != 0 {
		t.Errorf("nothing unmatched: %v", got)
	}
}
