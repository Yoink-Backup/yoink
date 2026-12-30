package reader_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/reader"

	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
)

// A random restore test proves another thing than a test of the newest point, so it has restore test series of its own:
// neither one's pass hides the other's failure or absence. Its results are served only while a rule still selects it.
func TestEachSelectionsRestoreTestIsServedApart(t *testing.T) {
	observe := func(cadences []any) reader.Observed {
		t.Helper()
		ds := dataSet("shop", "carts", map[string]any{"subjectRef": map[string]any{"apiVersion": "example.com/v1", "kind": "Database", "name": "carts"},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "database"}})
		ds.Object["status"] = map[string]any{
			"nextRestoreTest": map[string]any{"at": "2026-12-02T00:00:00Z", "tier": "t1", "every": "1d", "rule": int64(2), "select": "latest"},
			"restores": []any{
				map[string]any{"restore": "carts-test-random", "mode": "drill", "selects": []any{"random"}, "tier": "t1", "phase": "Failed", "finished": "2026-12-01T04:00:00Z"},
				map[string]any{"restore": "carts-test-oldest", "mode": "drill", "selects": []any{"oldest", "latest"}, "tier": "t1", "phase": "Succeeded", "finished": "2026-12-01T04:30:00Z"},
				map[string]any{"restore": "carts-test-latest", "mode": "drill", "tier": "t1", "phase": "Succeeded", "finished": "2026-12-01T05:00:00Z"},
			}}
		if cadences != nil {
			ds.Object["status"].(map[string]any)["restoreTestCadences"] = cadences
		}
		client := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{api.DataSets: "DataSetList"}, ds)
		observed, err := reader.Sources(context.Background(), readerAPI.Dynamic(client))
		if err != nil {
			t.Fatal(err)
		}
		return observed
	}
	results := func(o reader.Observed) []string {
		var out []string
		for _, r := range o.Restored {
			out = append(out, fmt.Sprintf("%s/%s=%v", r.Type, r.Select, r.Passed))
		}
		slices.Sort(out)
		return out
	}
	day := 24 * time.Hour
	got := observe([]any{map[string]any{"tier": "t1", "select": "latest", "every": "1d"}, map[string]any{"tier": "t1", "select": "oldest", "every": "7d"}, map[string]any{"tier": "t1", "select": "random", "every": "7d"}})
	if want := []string{"drill/=true", "drill/oldest=true", "drill/random=false"}; !slices.Equal(results(got), want) {
		t.Fatalf("results %v, want %v", results(got), want)
	}
	tests := []reader.RestoreTest{{DataSet: "shop/carts", Tier: "t1", Every: day}, {DataSet: "shop/carts", Tier: "t1", Select: "random", Every: 7 * day}}
	tests = slices.Insert(tests, 1, reader.RestoreTest{DataSet: "shop/carts", Tier: "t1", Select: "oldest", Every: 7 * day})
	if !slices.Equal(got.RestoreTests, tests) {
		t.Fatalf("cadences %+v", got.RestoreTests)
	}
	// no rule selects random any more: its last result no longer counts
	got = observe(nil)
	if want := []string{"drill/=true"}; !slices.Equal(results(got), want) || !slices.Equal(got.RestoreTests, tests[:1]) {
		t.Fatalf("results %v, cadences %+v", results(got), got.RestoreTests)
	}

	_, r, reg := setup(t)
	observed := observe([]any{map[string]any{"tier": "t1", "select": "latest", "every": "1d"}, map[string]any{"tier": "t1", "select": "oldest", "every": "7d"}, map[string]any{"tier": "t1", "select": "random", "every": "7d"}})
	r.Restored, r.RestoreTests = observed.Restored, observed.RestoreTests
	r.Poll(context.Background())
	out := series(reg)
	for _, want := range []string{
		`yoink_restore_passed{dataset="shop/carts",tier="t1",type="drill"} 1`,
		`yoink_restore_passed{dataset="shop/carts",select="random",tier="t1",type="drill"} 0`,
		`yoink_restore_passed{dataset="shop/carts",select="oldest",tier="t1",type="drill"} 1`,
		`yoink_restore_test_interval_seconds{dataset="shop/carts",tier="t1"} 86400`,
		`yoink_restore_test_interval_seconds{dataset="shop/carts",select="random",tier="t1"} 604800`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("no %s in\n%s", want, out)
		}
	}
}

// A restore test of the copy at a site proves another thing than the same selection's at the capture site: its series
// name the site as their location, and those of the tests that name none stay as they are.
func TestACopysRestoreTestIsServedApart(t *testing.T) {
	ds := dataSet("shop", "carts", map[string]any{"subjectRef": map[string]any{"apiVersion": "example.com/v1", "kind": "Database", "name": "carts"},
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "database"}})
	ds.Object["status"] = map[string]any{
		"restoreTestCadences": []any{map[string]any{"tier": "t1", "select": "latest", "every": "1d"}, map[string]any{"tier": "t1", "select": "latest", "every": "7d", "site": "site-b"}},
		"restores": []any{
			map[string]any{"restore": "carts-test-latest-site-b", "mode": "drill", "site": "site-b", "tier": "t1", "phase": "Failed", "finished": "2026-12-01T04:00:00Z"},
			map[string]any{"restore": "carts-test-latest", "mode": "drill", "tier": "t1", "phase": "Succeeded", "finished": "2026-12-01T05:00:00Z"},
			// no rule names site-c any more
			map[string]any{"restore": "carts-test-latest-site-c", "mode": "drill", "site": "site-c", "tier": "t1", "phase": "Failed", "finished": "2026-12-01T06:00:00Z"},
		}}
	client := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{api.DataSets: "DataSetList"}, ds)
	observed, err := reader.Sources(context.Background(), readerAPI.Dynamic(client))
	if err != nil {
		t.Fatal(err)
	}
	_, r, reg := setup(t)
	r.Restored, r.RestoreTests = observed.Restored, observed.RestoreTests
	r.Poll(context.Background())
	out := series(reg)
	for _, want := range []string{
		`yoink_restore_passed{dataset="shop/carts",tier="t1",type="drill"} 1`,
		`yoink_restore_passed{dataset="shop/carts",location="site-b",tier="t1",type="drill"} 0`,
		`yoink_restore_test_interval_seconds{dataset="shop/carts",tier="t1"} 86400`,
		`yoink_restore_test_interval_seconds{dataset="shop/carts",location="site-b",tier="t1"} 604800`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("no %s in\n%s", want, out)
		}
	}
	if strings.Contains(out, "site-c") {
		t.Errorf("a site no rule names is still served:\n%s", out)
	}
}
