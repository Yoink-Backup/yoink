package offline

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// An adoption restores from latest before it freezes the source, then
// reconciles from the final backup in the same process.
func TestProcedureUsesTheFinalPointAfterRestoringFromLatest(t *testing.T) {
	b, err := switchover.Load([]string{"../switchover/testdata/adopt/plan.yaml", "../switchover/testdata/actions.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	e, err := switchover.Open(switchover.Options{Bundle: b, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const dataSet = "cluster-state/cluster-state"
	const finalRun = "20261124t160000z"
	cache := func(selector, run string) string {
		t.Helper()
		dir := filepath.Join(e.Dir(), "points", "cluster-state_cluster-state-"+selector, "ready")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "cluster-a-cluster-state-cluster-state-"+run+".tar")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	latest := cache("latest", "20261124t100000z")
	final := cache("final", finalRun)
	r := SwitchoverSteps{}
	if got, err := r.point(t.Context(), e, dataSet, ""); err != nil || got != latest {
		t.Fatalf("initial restore selected %q: %v", got, err)
	}
	if got, err := r.point(t.Context(), e, dataSet, "final"); err == nil {
		t.Errorf("before final backup selected %q", got)
	}
	e.Journal.Source.Points = map[string]string{dataSet: finalRun}
	if got, err := r.point(t.Context(), e, dataSet, "final"); err != nil || got != final {
		t.Fatalf("reconcile selected %q, want %q: %v", got, final, err)
	}
}
