package statusview

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/failure"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A failed run and step carry their class and its plain wording from the shared catalog; a class the catalog does not
// know gets no wording, so the console says the platform gave no classification.
func TestAFailedRunAndStepCarryTheirClassInPlainWords(t *testing.T) {
	backup := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "shop", "name": "orders-1", "uid": "b"},
		"spec":     map[string]any{"dataSetRef": map[string]any{"name": "orders"}},
		"status": map[string]any{"phase": "Failed", "reason": "OutOfMemory", "steps": []any{
			map[string]any{"phase": "capture", "index": int64(1), "attempt": int64(1), "job": "j", "state": "Failed", "reason": "OutOfMemory"},
			map[string]any{"phase": "capture", "index": int64(2), "attempt": int64(1), "job": "k", "state": "Failed", "reason": "Unheard"},
		}},
	}}
	b, err := BackupRun(backup, "pilot")
	if err != nil {
		t.Fatal(err)
	}
	oom, _ := failure.Explain(failure.OutOfMemory)
	if b.Reason != "OutOfMemory" || b.Explanation == nil || *b.Explanation != oom || b.Steps[0].Explanation == nil || *b.Steps[0].Explanation != oom {
		t.Fatalf("backup %+v", b)
	}
	if b.Steps[1].Reason != "Unheard" || b.Steps[1].Explanation != nil {
		t.Fatalf("an unknown class has no wording: %+v", b.Steps[1])
	}
	restore := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "shop", "name": "drill", "uid": "r"},
		"spec":     map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}},
		"status": map[string]any{"phase": "Failed",
			"conditions": []any{map[string]any{"type": "Succeeded", "status": "False", "reason": "QuotaExceeded", "message": "m", "lastTransitionTime": "2026-11-28T10:00:00Z"}},
			"steps":      []any{map[string]any{"name": "target", "state": "Failed", "reason": "QuotaExceeded"}}},
	}}
	r, _, err := restoreView(restore, "pilot")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(r)
	quota, _ := failure.Explain(failure.QuotaExceeded)
	if !strings.Contains(string(raw), `"reason":"QuotaExceeded","explanation":{"summary":"`+quota.Summary) || r.Outcome.Reason != "QuotaExceeded" ||
		r.Explanation == nil || *r.Explanation != quota {
		t.Fatalf("restore %s", raw)
	}
	run := r.Run("pilot")
	if run.Reason != "QuotaExceeded" || run.Explanation == nil || run.Steps[0].Reason != "QuotaExceeded" || run.Steps[0].Explanation == nil {
		t.Fatalf("the restore's run lost its class: %+v", run)
	}
}
