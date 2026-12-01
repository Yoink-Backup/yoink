package chart

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// promtoolVariable names the promtool binary the alert rules' tests run; without it they take the one on the PATH.
const promtoolVariable = "PROMTOOL"

// promtool finds the binary that tests the rendered alert rules. A named binary must exist; with none named and none
// on the PATH the test is skipped.
func promtool(t *testing.T) string {
	t.Helper()
	if named := os.Getenv(promtoolVariable); named != "" {
		if _, err := os.Stat(named); err != nil {
			t.Fatalf("%s: %v", promtoolVariable, err)
		}
		return named
	}
	path, err := exec.LookPath("promtool")
	if err != nil {
		t.Skip("promtool is not installed and " + promtoolVariable + " names none")
	}
	return path
}

// The restore tests' rules behave as they say, evaluated by promtool on the chart's rendered expressions
// (testdata/restore-tests.yaml): a daily rule whose restore tests stop arriving is silent within its cadence and its
// margin and alerts after them, an hourly rule's newest restore test that failed alerts, a data set a rule tests
// without a finished restore test alerts after a day though a person restored it, and a data set no rule tests never
// alerts.
func TestTheRestoreTestAlertsFireWhenARestoreTestFailsOrStopsArriving(t *testing.T) {
	tool := promtool(t)
	rule := named(t, render(t, "metrics.prometheusRules=true"), "PrometheusRule", "yoink-restore-tests")
	groups := dig(rule, "spec", "groups").([]any)
	for _, g := range groups {
		for _, r := range g.(map[string]any)["rules"].([]any) {
			// the tests judge when an alert fires and with which labels, not its words
			delete(r.(map[string]any), "annotations")
		}
	}
	rules, err := json.Marshal(map[string]any{"groups": groups})
	if err != nil {
		t.Fatal(err)
	}
	tests, err := os.ReadFile("testdata/restore-tests.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// JSON is YAML: promtool reads the rendered groups as they are
	for name, data := range map[string][]byte{"rules.yaml": rules, "restore-tests.yaml": tests} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command(tool, "check", "rules", filepath.Join(dir, "rules.yaml")).CombinedOutput(); err != nil {
		t.Fatalf("promtool refuses the rendered rules: %v\n%s", err, out)
	}
	if out, err := exec.Command(tool, "test", "rules", filepath.Join(dir, "restore-tests.yaml")).CombinedOutput(); err != nil {
		t.Fatalf("the restore test alerts do not behave as their tests say: %v\n%s", err, out)
	}
}
