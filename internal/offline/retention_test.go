package offline_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/offline"
)

func TestRetentionPreviewResolvesAdminResourcesAndKeepsConflicts(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, doc any) string {
		t.Helper()
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	resource := func(kind, name string, spec any) any {
		return map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": kind, "metadata": map[string]string{"name": name}, "spec": spec}
	}
	items := []any{
		resource("BackupTier", "daily", map[string]string{"planRef": "pair", "retentionRef": "rolling"}),
		resource("BackupPlan", "pair", map[string]any{"copies": []any{map[string]string{"name": "second", "siteRef": "western", "storeClass": "locked"}}}),
		resource("RetentionStrategy", "rolling", map[string]any{"engine": "calendar/v1", "windows": []any{map[string]any{"select": map[string]bool{"everySealedPoint": true}, "keepFor": "30d", "copies": []string{"second"}}}}),
	}
	catalog := map[string]any{"kind": "List", "apiVersion": "v1", "items": items}
	point := map[string]any{"id": "sha256:" + strings.Repeat("f", 64), "sourceCuts": []string{"2026-11-01T00:00:00Z"}, "sealedAt": "2026-11-01T06:00:00Z"}
	journal := map[string]any{"version": 1, "dataSet": map[string]string{"cluster": "fixture", "namespace": "orders", "name": "db"}, "dataSetUID": "original", "points": []any{point}}
	args := []string{"plan-retention", "orders/db", "--cluster", "fixture", "--dataset-uid", "original", "--cutoff", "2026-11-02T00:00:00Z", "--tier", "daily", "--catalog", write("catalog", catalog), "--journal", write("journal", journal)}
	run := func(code int, expected string) string {
		t.Helper()
		var out, err bytes.Buffer
		env := &offline.Env{Out: &out, Err: &err}
		if got := offline.Main(t.Context(), args, env); got != code || !strings.Contains(out.String()+err.String(), expected) {
			t.Fatalf("exit=%d stdout=%q stderr=%q", got, &out, &err)
		}
		return out.String()
	}
	first := run(0, `"siteRef":"western"`)
	if !strings.Contains(first, `"recoverThrough":"2026-12-01T00:00:00Z"`) || first != run(0, `"ceilingConflict":false`) {
		t.Fatal(first)
	}
	point["disposeBy"] = "2026-11-30T00:00:00Z"
	write("journal", journal)
	run(1, `"ceilingConflict":true`)
	journal["dataSetUID"] = "replacement"
	write("journal", journal)
	if run(1, "identity") != "" {
		t.Fatal("emitted another DataSet's policy results")
	}
	catalog["items"] = append(items, items[0])
	write("catalog", catalog)
	run(1, "ambiguous")
}
