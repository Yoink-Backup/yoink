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

// The review documents of the two example plans of docs/switchover.md, a fresh exercise and an adopt move, are what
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
	p.Phases.Restore.Steps[0].RemovesTarget = true
	// a gone check on a step that removes nothing, naming no action
	p.Phases.Restore.Steps[1].GoneWhen = &v1alpha2.SwitchoverPlanGoneWhen{ActionRef: "nowhere"}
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
		"only a discard step removes the target",
		"only a step that removes the target proves it gone (goneWhen)",
		"goneWhen names no SwitchoverAction nowhere",
	} {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
			t.Errorf("no problem says %q:\n%s", want, strings.Join(problems, "\n"))
		}
	}
}

// A pair comes after other pairs of the map only: the review refuses an after that names no pair, the pair itself or a
// cycle, and a data step that selects a pair without the pairs it comes after when no earlier data step selects them.
func TestAPairComesAfterOtherPairsOfTheMapWithoutACycle(t *testing.T) {
	b, err := Load([]string{filepath.Join("testdata", "fresh", "plan.yaml"), filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	p := &b.Plan.Spec
	p.Data.Map = append(p.Data.Map,
		v1alpha2.SwitchoverPlanDataPair{From: "shop/carts", To: "shop/carts", After: []string{"shop/carts"}},
		v1alpha2.SwitchoverPlanDataPair{From: "shop/states", To: "shop/states", After: []string{"shop/absent"}})
	p.Data.Map[0].After = []string{"shop/images"}
	p.Data.Map[1].After = []string{"shop/orders"}
	p.Phases.Restore.Steps[2].Select = []string{"shop/images"}
	problems := Validate(b)
	for _, want := range []string{
		"data: shop/carts comes after itself",
		"data: shop/states comes after shop/absent, which spec.data.map does not map",
		"data: the pairs come after each other in a cycle: shop/orders, shop/images",
		"restore.data: selects shop/images without shop/orders, which it comes after and no earlier data step selects",
	} {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
			t.Errorf("no problem says %q:\n%s", want, strings.Join(problems, "\n"))
		}
	}

	b, err = Load([]string{filepath.Join("testdata", "fresh", "plan.yaml"), filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	b.Plan.Spec.Data.Map[1].After = []string{"shop/orders"}
	if problems := Validate(b); len(problems) != 0 {
		t.Fatalf("a pair after another: %v", problems)
	}
	if r := Report(b); !slices.Contains(r.Data, "shop/images -> shop/images (point latest, via cluster, after shop/orders)") {
		t.Fatalf("the review's data: %v", r.Data)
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
	if err := os.WriteFile(typo, bytes.Replace(raw, []byte("via: cluster"), []byte("vai: cluster"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load([]string{typo}); err == nil || !strings.Contains(err.Error(), "vai") {
		t.Fatalf("a misspelt field: %v", err)
	}
}

// A data set the map does not name is never restored: no plan field pretends otherwise, so spec.data.unmapped, which
// earlier versions took and did nothing with, is refused like any unknown field.
func TestAPlanThatSaysWhatHappensToUnmappedDataSetsIsRefused(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "plan.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(plan, bytes.Replace(raw, []byte("    map:\n"), []byte("    unmapped: skip\n    map:\n"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load([]string{plan}); err == nil || !strings.Contains(err.Error(), "unmapped") {
		t.Fatalf("a plan with spec.data.unmapped: %v", err)
	}
}

// Each policy document becomes one value of the parameter that receives them: its path as the step sees it.
func TestThePolicyDocumentsBecomeTheParametersValues(t *testing.T) {
	b, err := Load([]string{filepath.Join("testdata", "fresh", "plan.yaml"), filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	args, err := b.PolicyArgs(work)
	if err != nil {
		t.Fatal(err)
	}
	last := args[len(args)-1]
	raw, err := os.ReadFile(filepath.Join(work, strings.TrimPrefix(last, PolicyMount+"/")))
	if len(args) != 6 || args[0] != "/procedure/policy-base.json" || !strings.HasPrefix(last, PolicyMount+"/policies/") || err != nil || !strings.Contains(string(raw), `"format":"cluster-state-policy/v1"`) {
		t.Fatalf("policy arguments: %q (%v)", args, err)
	}
}

// The plan's order is the policy's order, whatever kind each document is: a plan document listed before the
// runtime's files comes before them, as a file of the step's /work: the procedure merges the documents in the order of
// the parameter's values.
func TestThePolicyDocumentsKeepThePlansOrder(t *testing.T) {
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "plan.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	first := `      - {format: cluster-state-policy/v1, identities: [{group: example.org, kind: Bucket, path: spec.forProvider.name}]}` + "\n"
	edited := strings.Replace(string(raw), "    policy:\n", "    policy:\n"+first, 1)
	if err := os.WriteFile(plan, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	hosting, _ := os.ReadFile(filepath.Join("testdata", "fresh", "policy-hosting.yaml"))
	if err := os.WriteFile(filepath.Join(filepath.Dir(plan), "policy-hosting.yaml"), hosting, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Load([]string{plan, filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	args, err := b.PolicyArgs(work)
	if err != nil {
		t.Fatal(err)
	}
	paths := args
	want := []string{PolicyMount + "/policies/1.json", "/procedure/policy-base.json", "/procedure/policy-kubernetes.json",
		"/procedure/policy-argo-cd.json", "/procedure/policy-helm.json", "/procedure/policy-crossplane.json", PolicyMount + "/policies/7.json"}
	if !slices.Equal(paths, want) {
		t.Fatalf("policy paths %q, want %q", paths, want)
	}
	doc, err := os.ReadFile(filepath.Join(work, "policies", "1.json"))
	if err != nil || !strings.Contains(string(doc), `"identities"`) {
		t.Fatalf("the first document: %s %v", doc, err)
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

// A plan's objects name the data set whose procedure receives their settings: objects without one reach no step, so
// the review names the gap instead of running a plan whose policy nothing applies.
func TestPlanObjectsWithoutTheirDataSetAreAProblem(t *testing.T) {
	b, err := Load([]string{filepath.Join("testdata", "fresh", "plan.yaml"), filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	b.Plan.Spec.Objects.DataSet = ""
	if problems := strings.Join(Validate(b), "\n"); !strings.Contains(problems, "objects: name the data set") {
		t.Fatalf("problems: %s", problems)
	}
}
