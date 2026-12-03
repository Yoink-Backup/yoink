package coordinator

import (
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/contentdigest"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
)

const (
	changeImage   = "registry.example/yoink@sha256:" + "c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0"
	changeRuntime = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// changeFixture is a cluster with two labelled External DataSets on two procedures, each through its own policy, and an
// unlabelled one; the procedures share one runtime.
func changeFixture(t *testing.T) (*fake.FakeDynamicClient, *ChangeTester, *metrics.Registry) {
	t.Helper()
	runtime := object(g, "ClusterBackupRuntime", "", "tools", map[string]any{"image": map[string]any{"digest": changeRuntime, "platform": "linux/amd64"}})
	procedure := func(name string) *unstructured.Unstructured {
		return object(g, "ClusterBackupProcedure", "", name, map[string]any{"points": "External", "actions": map[string]any{
			"restore": []any{map[string]any{"name": "copy", "exec": []any{"copy"}, "runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "tools"}}},
		}})
	}
	policy := func(name, proc string) *unstructured.Unstructured {
		return object(g, "ExternalPointPolicy", "", name, map[string]any{"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": proc}})
	}
	dataSet := func(name, pol string, labelled bool) *unstructured.Unstructured {
		ds := object(g, "DataSet", "shop", name, map[string]any{"points": "External"})
		ds.SetUID(types.UID("ds-" + name))
		labels := map[string]string{LabelExternalPolicy: pol}
		if labelled {
			labels[LabelChangeTest] = "true"
		}
		ds.SetLabels(labels)
		ds.Object["status"] = map[string]any{"external": map[string]any{"newestPoint": name + "-point-1"}}
		return ds
	}
	platform := fake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		BoundSets: "DataSetList", Restores: "RestoreList", Policies: "ExternalPointPolicyList", ClusterProcedures: "ClusterBackupProcedureList",
		Runtimes: "ClusterBackupRuntimeList", Namespaces: "NamespaceList",
	}, runtime, procedure("snapshots-a"), procedure("snapshots-b"), policy("pol-a", "snapshots-a"), policy("pol-b", "snapshots-b"),
		dataSet("orders-snapshots", "pol-a", true), dataSet("ledger-snapshots", "pol-b", true), dataSet("other-snapshots", "pol-a", false))
	reg := &metrics.Registry{}
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	c := &ChangeTester{Platform: coordinatorAPI.Dynamic(platform), Image: changeImage, Identity: "system:serviceaccount:backup:yoink-coordinator", Now: func() time.Time { return now }}
	c.Register(reg)
	return platform, c, reg
}

func changeTests(t *testing.T, platform *fake.FakeDynamicClient) map[string]*unstructured.Unstructured {
	t.Helper()
	list, err := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*unstructured.Unstructured{}
	for i := range list.Items {
		out[list.Items[i].GetName()] = &list.Items[i]
	}
	return out
}

func pass(t *testing.T, c *ChangeTester) {
	t.Helper()
	if err := c.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// expected is the content digest the coordinator must compute for a procedure of the fixture.
func expected(t *testing.T, platform *fake.FakeDynamicClient, proc, image string) string {
	t.Helper()
	p, err := platform.Resource(ClusterProcedures).Get(t.Context(), proc, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := platform.Resource(Runtimes).Get(t.Context(), "tools", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := func(o *unstructured.Unstructured) map[string]any {
		s, _, _ := unstructured.NestedMap(o.Object, "spec")
		return s
	}
	d, err := contentdigest.Of(contentdigest.Object{Kind: p.GetKind(), Name: p.GetName(), Spec: spec(p)},
		[]contentdigest.Object{{Kind: r.GetKind(), Name: r.GetName(), Spec: spec(r)}}, image)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A labelled DataSet gets one drill of its newest point per content digest of its procedure, under the coordinator's
// own identity, recording the digest and the change-test image its steps run with; an unlabelled one gets none, and a
// pass over unchanged content starts nothing again.
func TestAChangedProcedureStartsOneDrillPerLabelledDataSet(t *testing.T) {
	platform, c, _ := changeFixture(t)
	pass(t, c)
	pass(t, c)
	tests := changeTests(t, platform)
	if len(tests) != 2 {
		t.Fatalf("want one drill for each labelled DataSet, got %d: %v", len(tests), keys(tests))
	}
	want := expected(t, platform, "snapshots-a", changeImage)
	var orders *unstructured.Unstructured
	for _, r := range tests {
		if ds, _, _ := unstructured.NestedString(r.Object, "spec", "dataSetRef", "name"); ds == "orders-snapshots" {
			orders = r
		}
	}
	if orders == nil {
		t.Fatal("no drill of orders-snapshots")
	}
	mode, _, _ := unstructured.NestedString(orders.Object, "spec", "mode")
	point, _, _ := unstructured.NestedString(orders.Object, "spec", "recoveryPointRef", "id")
	digest, _, _ := unstructured.NestedString(orders.Object, "spec", "changeTest", "digest")
	image, _, _ := unstructured.NestedString(orders.Object, "spec", "changeTest", "stepImage")
	if mode != api.ModeDrill || point != "orders-snapshots-point-1" || digest != want || image != changeImage {
		t.Fatalf("drill: mode %q point %q digest %q image %q, want drill of the newest point with %s and %s", mode, point, digest, image, want, changeImage)
	}
	if orders.GetLabels()[api.Key("scheduled")] != "change-test" || orders.GetAnnotations()[AnnotationChangeTestProcedure] != "ClusterBackupProcedure/snapshots-a" {
		t.Fatalf("labels %v annotations %v", orders.GetLabels(), orders.GetAnnotations())
	}
	if !ownedByDataSet(orders, "orders-snapshots") {
		t.Fatal("a change test is its DataSet's child")
	}
}

// Only the DataSets whose procedure's digest changed get a new drill; a runtime that both use changes both.
func TestOnlyTheChangedProceduresDataSetsDrillAgain(t *testing.T) {
	platform, c, _ := changeFixture(t)
	pass(t, c)
	p, _ := platform.Resource(ClusterProcedures).Get(t.Context(), "snapshots-b", metav1.GetOptions{})
	if err := unstructured.SetNestedField(p.Object, "v2", "spec", "parameters"); err != nil {
		t.Fatal(err)
	}
	if _, err := platform.Resource(ClusterProcedures).Update(t.Context(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass(t, c)
	tests := changeTests(t, platform)
	if len(tests) != 3 {
		t.Fatalf("want one new drill, of ledger-snapshots only, got %v", keys(tests))
	}
	r, _ := platform.Resource(Runtimes).Get(t.Context(), "tools", metav1.GetOptions{})
	if err := unstructured.SetNestedField(r.Object, "sha256:"+strings.Repeat("b", 64), "spec", "image", "digest"); err != nil {
		t.Fatal(err)
	}
	if _, err := platform.Resource(Runtimes).Update(t.Context(), r, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass(t, c)
	if tests := changeTests(t, platform); len(tests) != 5 {
		t.Fatalf("a shared runtime's change drills both DataSets again, got %v", keys(tests))
	}
}

// A newer digest supersedes the drills of an older one that still run: they are stopped through the normal stop,
// which releases their copies, with the reason naming the new digest; a finished one is left as it is.
func TestANewerDigestStopsTheSupersededDrills(t *testing.T) {
	platform, c, reg := changeFixture(t)
	pass(t, c)
	before := changeTests(t, platform)
	for _, r := range before {
		r.Object["status"] = map[string]any{"phase": api.Running}
		if _, err := platform.Resource(Restores).Namespace("shop").UpdateStatus(t.Context(), r, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	c.Image = "registry.example/yoink@sha256:" + strings.Repeat("d", 64)
	pass(t, c)
	newA := expected(t, platform, "snapshots-a", c.Image)
	after := changeTests(t, platform)
	if len(after) != 4 {
		t.Fatalf("a new step image changes every digest: want two new drills, got %v", keys(after))
	}
	for name := range before {
		stop, found, _ := unstructured.NestedMap(after[name].Object, "spec", "stop")
		if !found {
			t.Fatalf("%s: the superseded drill was not stopped", name)
		}
		if ds, _, _ := unstructured.NestedString(after[name].Object, "spec", "dataSetRef", "name"); ds == "orders-snapshots" && stop["reason"] != "superseded by digest "+newA {
			t.Fatalf("%s: stop %v, want the reason naming %s", name, stop, newA)
		}
		if stop["requestedBy"] != c.Identity {
			t.Fatalf("%s: stopped by %v, want the coordinator", name, stop["requestedBy"])
		}
	}
	// the stopped drills end as Stopped; the metric counts them superseded, never failed
	for name := range before {
		r := after[name]
		r.Object["status"] = map[string]any{"phase": api.RunStopped}
		if _, err := platform.Resource(Restores).Namespace("shop").UpdateStatus(t.Context(), r, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	pass(t, c)
	if n := series(reg, "yoink_procedure_tested", `result="superseded"`); n != 2 {
		t.Fatalf("superseded series: %d, want 2", n)
	}
	if n := series(reg, "yoink_procedure_tested", `result="failed"`); n != 0 {
		t.Fatalf("a superseded drill counted as failed: %d", n)
	}
}

// A drill that failed with a transient class is tried once more, and only once; any other failure is final.
func TestATransientFailureRetriesOnce(t *testing.T) {
	platform, c, reg := changeFixture(t)
	pass(t, c)
	fail := func(r *unstructured.Unstructured, class string) {
		r.Object["status"] = map[string]any{"phase": api.Failed, "conditions": []any{map[string]any{
			"type": Succeeded, "status": "False", "reason": class, "message": "x", "lastTransitionTime": "2026-12-03T10:05:00Z",
		}}}
		if _, err := platform.Resource(Restores).Namespace("shop").UpdateStatus(t.Context(), r, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range changeTests(t, platform) {
		ds, _, _ := unstructured.NestedString(r.Object, "spec", "dataSetRef", "name")
		if ds == "orders-snapshots" {
			fail(r, "Evicted")
		} else {
			fail(r, "ToolFailed")
		}
	}
	pass(t, c)
	tests := changeTests(t, platform)
	if len(tests) != 3 {
		t.Fatalf("want one retry, of the evicted drill only, got %v", keys(tests))
	}
	for name, r := range tests {
		if strings.HasSuffix(name, "-retry") {
			if r.GetLabels()[LabelChangeTestAttempt] != "2" {
				t.Fatalf("retry labels %v", r.GetLabels())
			}
			fail(r, "Evicted")
		}
	}
	pass(t, c)
	if tests := changeTests(t, platform); len(tests) != 3 {
		t.Fatalf("a retry is tried once: got %v", keys(tests))
	}
	if n := series(reg, "yoink_procedure_tested", `result="failed"`); n != 3 {
		t.Fatalf("failed series: %d, want 3", n)
	}
}

// Each drill serves its result, start and end, so a day's change tests can be counted.
func TestEachDrillServesItsResultStartAndEnd(t *testing.T) {
	platform, c, reg := changeFixture(t)
	pass(t, c)
	for _, r := range changeTests(t, platform) {
		r.Object["status"] = map[string]any{"phase": api.Succeeded, "conditions": []any{map[string]any{
			"type": Succeeded, "status": "True", "reason": "Succeeded", "message": "x", "lastTransitionTime": "2026-12-03T10:07:00Z",
		}}}
		if _, err := platform.Resource(Restores).Namespace("shop").UpdateStatus(t.Context(), r, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	pass(t, c)
	digest := expected(t, platform, "snapshots-a", changeImage)
	labels := map[string]string{"namespace": "shop", "data_set": "orders-snapshots", "procedure": "snapshots-a", "digest": digest}
	var restore string
	for name := range changeTests(t, platform) {
		if strings.HasPrefix(name, "orders-snapshots-") {
			restore = name
		}
	}
	labels["restore"] = restore
	with := func(extra map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range labels {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	if v, ok := c.tested.Value(with(map[string]string{"result": "succeeded"})); !ok || v != 1 {
		t.Fatalf("tested: %v %v", v, ok)
	}
	if v, ok := c.finished.Value(labels); !ok || v != float64(time.Date(2026, 12, 3, 10, 7, 0, 0, time.UTC).Unix()) {
		t.Fatalf("finished: %v %v", v, ok)
	}
	if _, ok := c.started.Value(labels); !ok {
		t.Fatal("no start")
	}
	_ = reg
}

func keys(m map[string]*unstructured.Unstructured) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

// series counts the served series of a family whose labels contain the fragment.
func series(reg *metrics.Registry, family, fragment string) int {
	var b strings.Builder
	reg.Write(&b)
	n := 0
	for line := range strings.SplitSeq(b.String(), "\n") {
		if strings.HasPrefix(line, family+"{") && strings.Contains(line, fragment) {
			n++
		}
	}
	return n
}
