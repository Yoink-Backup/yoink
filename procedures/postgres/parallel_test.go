package postgres_test

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/chart"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

// parallelObjects applies the example's only override, the restore list of postgres-logical-v2.
func parallelObjects(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile("parallel.values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	patch, err := chart.Catalog(raw)
	if err != nil || len(patch) != 1 {
		t.Fatalf("parallel values: %v, %v", patch, err)
	}
	steps, ok, err := unstructured.NestedSlice(patch[0].Object, "spec", "actions", "restore")
	if err != nil || !ok || len(steps) != 7 {
		t.Fatalf("parallel restore: %v, %v", steps, err)
	}
	objs := recipe.Objects(t, "postgres")
	for _, o := range objs {
		if o.GetKind() != "ClusterBackupProcedure" || o.GetName() != "postgres-logical-v2" {
			continue
		}
		if o.GetName() != patch[0].GetName() || o.GetKind() != patch[0].GetKind() {
			t.Fatal("unexpected override")
		}
		orig, _, err := unstructured.NestedSlice(o.Object, "spec", "actions", "restore")
		if err != nil || len(orig) != 4 || !reflect.DeepEqual(orig[:3], steps[:3]) {
			t.Fatal("parallel restore must keep the recipe's bootstrap steps")
		}
		if err := unstructured.SetNestedSlice(o.Object, steps, "spec", "actions", "restore"); err != nil {
			t.Fatal(err)
		}
		return objs
	}
	t.Fatal("missing postgres-logical-v2")
	return nil
}

func TestParallelRestoreExample(t *testing.T) {
	for _, o := range parallelObjects(t) {
		if o.GetKind() != "ClusterBackupProcedure" || o.GetName() != "postgres-logical-v2" {
			continue
		}
		data, err := json.Marshal(o.Object)
		if err != nil {
			t.Fatal(err)
		}
		recipe.Admitted(t, o.GetKind(), data)
		steps, _, _ := unstructured.NestedSlice(o.Object, "spec", "actions", "restore")
		for i, sections := range [][]string{{"--section=pre-data", "--section=data"}, {"--section=post-data"}} {
			step := steps[4+i].(map[string]any)
			argv, _, err := unstructured.NestedStringSlice(step, "exec")
			want := append([]string{"pg_restore", "--no-password", "--exit-on-error", "--dbname=$(target.database)", "--jobs=2"}, sections...)
			if err != nil || step["bind"] != "targetWriter" || !reflect.DeepEqual(argv, append(want, "/work/database.dump")) {
				t.Fatalf("pass %d: %v", i+1, step)
			}
		}
	}
}
