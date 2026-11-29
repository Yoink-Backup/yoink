package statusview

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The console renders each step's times and attempts, so the view carries them as the platform wrote them.
func TestTheViewsCarryEachStepsTimesAndAttempts(t *testing.T) {
	attempt := map[string]any{"pod": "yk-1-c1-a1-x", "node": "node-a", "startedAt": "2026-11-28T10:00:00Z", "finishedAt": "2026-11-28T10:05:00Z",
		"container": "step", "exitCode": int64(137), "signal": int64(9), "reason": "OOMKilled"}
	backup := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "shop", "name": "orders-1", "uid": "b"},
		"spec":     map[string]any{"dataSetRef": map[string]any{"name": "orders"}},
		"status": map[string]any{"phase": "Failed", "steps": []any{map[string]any{
			"phase": "capture", "index": int64(1), "attempt": int64(1), "job": "yk-1-c1-a1", "state": "Failed",
			"startedAt": "2026-11-28T09:59:00Z", "finishedAt": "2026-11-28T10:05:10Z", "attempts": []any{attempt},
		}}},
	}}
	b, err := BackupRun(backup, "steel")
	if err != nil {
		t.Fatal(err)
	}
	step := b.Steps[0]
	if step.Started == nil || step.Finished == nil || len(step.Attempts) != 1 || step.Attempts[0].Reason != "OOMKilled" ||
		*step.Attempts[0].ExitCode != 137 || step.Attempts[0].Node != "node-a" {
		t.Fatalf("a Backup's step lost its times or attempts: %+v", step)
	}
	restore := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "shop", "name": "drill", "uid": "r"},
		"spec":     map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}},
		"status":   map[string]any{"phase": "Failed", "steps": []any{map[string]any{"name": "restore-1", "state": "Failed", "attempts": []any{attempt}}}},
	}}
	r, _, err := restoreView(restore, "steel")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(r)
	if !strings.Contains(string(raw), `"attempts":[{"pod":"yk-1-c1-a1-x","node":"node-a"`) || !strings.Contains(string(raw), `"reason":"OOMKilled"`) {
		t.Fatalf("a Restore's step lost its attempts: %s", raw)
	}
}
