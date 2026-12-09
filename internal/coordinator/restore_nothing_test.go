package coordinator

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
)

// restoredCountEnv is restoreEnv with a procedure whose restore step reports how many objects it restored
// (spec.restoredCount).
func restoredCountEnv(t *testing.T) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	e, restore, drilled := restoreEnv(t)
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(drilled.raw, &c); err != nil {
		t.Fatal(err)
	}
	proc := c.Procedure.DeepCopy()
	steps, _, _ := unstructured.NestedSlice(proc.Object, "spec", "actions", "restore")
	steps[0].(map[string]any)["outputs"] = map[string]any{"restored": map[string]any{"type": "string", "file": "/work/restored"}}
	_ = unstructured.SetNestedSlice(proc.Object, steps, "spec", "actions", "restore")
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"output": "restored"}, "spec", "restoredCount")
	c.Procedure = proc
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return e, restore, catalogs{raw: raw, point: point}
}

// passReporting runs restoredCountEnv's restore test to its end, its restore step reporting restored.
func passReporting(t *testing.T, d drillRun, restored string) restoreStatus {
	t.Helper()
	ns, uid := d.restore.GetNamespace(), string(d.restore.GetUID())
	d.reconcile()
	d.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	d.reconcile()
	pod, err := d.e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serviceUp(t, pod)
	if _, err := d.e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	d.reconcile()
	d.finish(shortName(uid, "r1"), "step", map[string]any{"stepDigest": d.planDigest(shortName(uid, "r1")), "outputs": map[string]any{"restored": restored}})
	d.reconcile()
	d.finish(shortName(uid, "v1"), "step", map[string]any{"stepDigest": d.planDigest(shortName(uid, "v1"))})
	d.reconcile()
	return d.status()
}

// A restore test whose procedure counts what its restore wrote and whose restore wrote nothing succeeds with the reason
// RestoredNothing, never a plain Verified, and its record says so; one that restored objects is Verified.
func TestADrillThatRestoredNothingSaysSo(t *testing.T) {
	e, restore, cat := restoredCountEnv(t)
	s := passReporting(t, drillRun{t, e, restore, cat}, "0")
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Succeeded || c == nil || c.Status != metav1.ConditionTrue || c.Reason != api.RestoredNothing ||
		!strings.Contains(c.Message, "restored nothing: restore-1 reported 0 objects") {
		t.Fatalf("a restore test that restored nothing says so: %+v", s)
	}
	records, err := RestoreRecords(t.Context(), e.kube, testJournal, "shop", "orders")
	if err != nil || len(records) != 1 || records[0].Class != api.RestoredNothing {
		t.Fatalf("its record's class: %+v %v", records, err)
	}

	e, restore, cat = restoredCountEnv(t)
	s = passReporting(t, drillRun{t, e, restore, cat}, "12")
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); c == nil || c.Reason != "Verified" {
		t.Fatalf("a restore test that restored objects is Verified: %+v", c)
	}
}
