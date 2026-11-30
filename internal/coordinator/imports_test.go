package coordinator

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// Each import says whether it serves: Ready while it has not ended, Expired once it has, Invalid when it would last
// more than a day.
func TestAnImportSaysWhetherItServes(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	for name, c := range map[string]struct{ created, expires time.Time }{
		"serving":  {now.Add(-time.Hour), now.Add(time.Hour)},
		"ended":    {now.Add(-2 * time.Hour), now.Add(-time.Minute)},
		"overlong": {now.Add(-time.Hour), now.Add(24 * time.Hour)},
	} {
		imp := object(g, "ClusterBackupImport", "", name, map[string]any{"sourceCluster": "west", "expires": c.expires.UTC().Format(time.RFC3339)})
		imp.SetCreationTimestamp(metav1.NewTime(c.created))
		if _, err := e.platform.Resource(api.Imports).Create(t.Context(), imp, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	runner := e.runner()
	for range 2 {
		if err := runner.ReconcileImports(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]struct {
		status metav1.ConditionStatus
		reason string
	}{"serving": {metav1.ConditionTrue, "Serving"}, "ended": {metav1.ConditionFalse, "Expired"}, "overlong": {metav1.ConditionFalse, "Invalid"}} {
		obj, err := e.platform.Resource(api.Imports).Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var status struct {
			Conditions []metav1.Condition `json:"conditions"`
		}
		_ = api.Decode(obj.Object, &status, "status")
		c := meta.FindStatusCondition(status.Conditions, "Ready")
		if c == nil || c.Status != want.status || c.Reason != want.reason {
			t.Fatalf("%s: %+v", name, status.Conditions)
		}
	}
}
