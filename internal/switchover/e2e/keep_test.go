package e2e_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// artifactsVariable names the directory a failed scenario's runs are kept in, as the pipeline uploads it: each run's
// journal and its steps' logs, under the test's name.
const artifactsVariable = "YOINK_E2E_ARTIFACTS"

// keepOnFailure keeps the runs below dir when the test failed and artifactsVariable names a directory; it runs before
// the test's temporary directories go.
func keepOnFailure(t *testing.T, dir string) {
	t.Cleanup(func() {
		dest := os.Getenv(artifactsVariable)
		if dest == "" || !t.Failed() {
			return
		}
		dest = filepath.Join(dest, strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()))
		if err := keepRuns(dir, dest); err != nil {
			t.Logf("the runs were not kept: %v", err)
			return
		}
		t.Logf("the runs' journals and step logs: %s", dest)
	})
}

// keepRuns copies each run below src, a directory with a journal, into dest at the same relative path: its journal and
// its logs directory. Nothing else of a run (its points, work directories, images) is copied.
func keepRuns(src, dest string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if runOf(src, rel) == "" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dest, rel)), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dest, rel), raw, 0o644)
	})
}

// runOf is the run directory a file below src belongs to as a run's journal or one of its logs, empty otherwise.
func runOf(src, rel string) string {
	dir, name := filepath.Split(rel)
	dir = filepath.Clean(dir)
	if name == switchover.JournalFile {
		return dir
	}
	if filepath.Base(dir) == "logs" {
		if _, err := os.Stat(filepath.Join(src, filepath.Dir(dir), switchover.JournalFile)); err == nil {
			return filepath.Dir(dir)
		}
	}
	return ""
}

// A failed scenario's runs are kept with their journals and step logs, nothing else of them.
func TestKeptRunsAreTheirJournalsAndStepLogs(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	for path, content := range map[string]string{
		"001/run/switchover.json":          "{}",
		"001/run/logs/discard-02-role.log": "the step's error",
		"001/run/points/a/point.tar":       "data",
		"001/run/steps/x/work/out/s.json":  "{}",
		"002/other/logs/not-a-run.log":     "x",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, path)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := keepRuns(src, dest); err != nil {
		t.Fatal(err)
	}
	var kept []string
	_ = filepath.WalkDir(dest, func(path string, d fs.DirEntry, _ error) error {
		if !d.IsDir() {
			rel, _ := filepath.Rel(dest, path)
			kept = append(kept, rel)
		}
		return nil
	})
	if strings.Join(kept, " ") != "001/run/logs/discard-02-role.log 001/run/switchover.json" {
		t.Fatalf("kept %v", kept)
	}
}
