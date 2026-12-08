package offline

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// A plan's repositories become the offline restore's store options, each region's endpoint once.
func TestThePlansRepositoriesBecomeTheRestoresStores(t *testing.T) {
	got := StoreArgs([]v1alpha2.SwitchoverPlanRepository{
		{Site: "a", Bucket: "region-a/points", ObjectBucket: "region-a/objects", Endpoint: "https://s3.region-a.example.com"},
		{Site: "b", Bucket: "region-b/points"},
	})
	want := []string{"--bucket", "region-a/points", "--object-bucket", "region-a/objects", "--region-endpoint", "region-a=https://s3.region-a.example.com", "--bucket", "region-b/points"}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

// The plan's object settings reach the procedure of its objects' data set as the values of the parameters the plan
// names, the step's own set over them; another data set's procedure gets none.
func TestAProcedureStepGetsThePlansObjectSettings(t *testing.T) {
	b, err := switchover.Load([]string{"../switchover/testdata/fresh/plan.yaml", "../switchover/testdata/actions.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	e, err := switchover.Open(switchover.Options{Bundle: b, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	r := &SwitchoverSteps{}
	compare := b.Plan.Spec.Phases.Precheck.Steps[0]
	work := t.TempDir()
	set, err := r.parameters(e, compare, work)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(set["mode"], []string{"fresh"}) || !slices.Equal(set["unmatched"], []string{"fail"}) ||
		!slices.Equal(set["run"], []string{e.Journal.ID}) || !slices.Equal(set["expect"], []string{"--expect", "disjoint"}) {
		t.Fatalf("%q", set)
	}
	// the plan's own document is a file of the step's /work, in the plan's order
	if p := set["policy"]; len(p) != 6 || p[0] != "/procedure/policy-base.json" || p[5] != switchover.PolicyMount+"/policies/6.json" {
		t.Fatalf("policy %q", p)
	}
	if _, err := os.Stat(filepath.Join(work, "policies", "6.json")); err != nil {
		t.Fatal(err)
	}
	other := compare
	other.DataSet = "shop/orders"
	if set, _ := r.parameters(e, other, work); len(set) != 1 {
		t.Fatalf("another data set's procedure got the object settings: %q", set)
	}
}

// Only the parameters the plan names receive object settings: a setting without one reaches no step.
func TestAnObjectSettingWithoutAParameterReachesNoStep(t *testing.T) {
	b, err := switchover.Load([]string{"../switchover/testdata/fresh/plan.yaml", "../switchover/testdata/actions.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	b.Plan.Spec.Objects.Parameters = &v1alpha2.SwitchoverPlanObjectParameters{Mode: "restore-mode"}
	e, err := switchover.Open(switchover.Options{Bundle: b, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	compare := b.Plan.Spec.Phases.Precheck.Steps[0]
	set, err := (&SwitchoverSteps{}).parameters(e, compare, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(set) != 2 || !slices.Equal(set["restore-mode"], []string{"fresh"}) {
		t.Fatalf("%q", set)
	}
}

// A plan whose objects declare no check classifies nothing ahead: neither a run's early check nor switchover plan
// fetches a point.
func TestAPlanWithoutAnObjectsCheckChecksNothingAhead(t *testing.T) {
	b, err := switchover.Load([]string{"../switchover/testdata/fresh/plan.yaml", "../switchover/testdata/actions.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := newestObjectsChecked(b.Plan); !ok {
		t.Fatal("the plan with a check checks nothing")
	}
	b.Plan.Spec.Objects.Check = nil
	if dataSet, ok := newestObjectsChecked(b.Plan); ok {
		t.Fatalf("the plan without a check checks %s", dataSet)
	}
	e, err := switchover.Open(switchover.Options{Bundle: b, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	r := &SwitchoverSteps{Classify: func(context.Context, *switchover.Bundle, string, string) (map[string]any, error) {
		t.Fatal("classified")
		return nil, nil
	}}
	if err := r.CheckObjects(t.Context(), e); err != nil {
		t.Fatal(err)
	}
}
