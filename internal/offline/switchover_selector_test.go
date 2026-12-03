package offline

import (
	"io"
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
		path := filepath.Join(dir, b.Plan.Spec.Source.Cluster+"-cluster-state-cluster-state-"+run+".tar")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	latest := cache("latest", "20261124t100000z")
	final := cache("final", finalRun)
	r := SwitchoverSteps{Env: &Env{Err: io.Discard}}
	if got, _, err := r.point(t.Context(), e, dataSet, ""); err != nil || got != latest {
		t.Fatalf("initial restore selected %q: %v", got, err)
	}
	if got, _, err := r.point(t.Context(), e, dataSet, "final"); err == nil {
		t.Errorf("before final backup selected %q", got)
	}
	e.Journal.Source.Points = map[string]string{dataSet: finalRun}
	got, work, err := r.point(t.Context(), e, dataSet, "final")
	if err != nil || got != final || work != filepath.Join(e.Dir(), "work", "cluster-state_cluster-state-final") {
		t.Fatalf("reconcile selected %q, want %q, work %q: %v", got, final, work, err)
	}
	// A later final backup supersedes the first one. A resumed reconciliation
	// must follow the journal even when both archives are already on disk.
	const laterRun = "20261124t180000z"
	later := cache("final-"+laterRun, laterRun)
	e.Journal.Source.Points[dataSet] = laterRun
	got, laterWork, err := r.point(t.Context(), e, dataSet, "final")
	if err != nil || got != later || laterWork == work {
		t.Fatalf("reconcile after another final backup selected %q, want %q, work %q: %v", got, later, laterWork, err)
	}
}
