package offline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// A run's early check that refused the newest point leaves nothing behind: the resume after the plan's fix checks
// again in a directory of its own, so no work file of the refused attempt stops it (the procedure's worker refuses to
// overwrite one), and no attempt's files stay in the run's directory.
func TestAResumeAfterARefusedEarlyCheckChecksAfresh(t *testing.T) {
	b, err := switchover.Load([]string{"../switchover/testdata/fresh/plan.yaml", "../switchover/testdata/actions.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	run := t.TempDir()
	e, err := switchover.Open(switchover.Options{Bundle: b, Dir: run})
	if err != nil {
		t.Fatal(err)
	}
	point := filepath.Join(t.TempDir(), "point.tar")
	if err := os.WriteFile(point, []byte("point"), 0o600); err != nil {
		t.Fatal(err)
	}
	var dirs []string
	refuse := true
	r := &SwitchoverSteps{Points: map[string]string{"cluster-state/cluster-state": point}}
	r.Classify = func(_ context.Context, _ *switchover.Bundle, got, dir string) (map[string]any, error) {
		dirs = append(dirs, dir)
		work := filepath.Join(dir, "work", "classify.json")
		if _, err := os.Stat(work); err == nil {
			t.Errorf("the attempt finds the work file of the one before: %s", work)
		}
		if err := os.MkdirAll(filepath.Dir(work), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(work, []byte("{}"), 0o600); err != nil {
			return nil, err
		}
		if got != point {
			t.Errorf("classified %s, not the point --point gave", got)
		}
		if refuse {
			return map[string]any{"unmatched": []any{"core/configmaps app/new"}}, nil
		}
		return map[string]any{}, nil
	}
	if err := r.CheckObjects(context.Background(), e); err == nil || !strings.Contains(err.Error(), "core/configmaps app/new") {
		t.Fatalf("the refused check: %v", err)
	}
	refuse = false
	if err := r.CheckObjects(context.Background(), e); err != nil {
		t.Fatalf("the resume after the plan's fix: %v", err)
	}
	if len(dirs) != 2 || dirs[0] == dirs[1] {
		t.Fatalf("the attempts' directories: %q", dirs)
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("an attempt's directory stays: %s (%v)", dir, err)
		}
	}
}
