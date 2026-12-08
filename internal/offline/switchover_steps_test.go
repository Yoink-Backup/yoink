package offline

import (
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

// The plan's object settings reach the procedure of its cluster-state data set, the step's own set over them.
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
	if !slices.Equal(set["mode"], []string{"--mode", "fresh"}) || !slices.Equal(set["unmatched"], []string{"--unmatched", "fail"}) ||
		!slices.Equal(set["run"], []string{"--run-id", e.Journal.ID}) || !slices.Equal(set["expect"], []string{"--expect", "disjoint"}) {
		t.Fatalf("%q", set)
	}
	// the plan's own document is a file of the step's /work, in the plan's order
	if p := set["policy"]; p[0] != "--policy" || p[1] != "/procedure/policy-base.json" || p[len(p)-2] != "--policy" ||
		p[len(p)-1] != switchover.PolicyMount+"/policies/6.json" {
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
