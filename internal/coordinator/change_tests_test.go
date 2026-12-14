package coordinator

import (
	"bytes"
	"log/slog"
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
		BoundSets: "DataSetList", Restores: "RestoreList", Backups: "BackupList", Policies: "ExternalPointPolicyList", ClusterProcedures: "ClusterBackupProcedureList",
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

// A labelled DataSet gets one restore test of its newest point per content digest of its procedure, under the
// coordinator's own identity, recording the digest and the change-test image its steps run with; an unlabelled one gets
// none, and a pass over unchanged content starts nothing again.
func TestAChangedProcedureStartsOneDrillPerLabelledDataSet(t *testing.T) {
	platform, c, _ := changeFixture(t)
	pass(t, c)
	pass(t, c)
	tests := changeTests(t, platform)
	if len(tests) != 2 {
		t.Fatalf("want one restore test for each labelled DataSet, got %d: %v", len(tests), keys(tests))
	}
	want := expected(t, platform, "snapshots-a", changeImage)
	var orders *unstructured.Unstructured
	for _, r := range tests {
		if ds, _, _ := unstructured.NestedString(r.Object, "spec", "dataSetRef", "name"); ds == "orders-snapshots" {
			orders = r
		}
	}
	if orders == nil {
		t.Fatal("no restore test of orders-snapshots")
	}
	mode, _, _ := unstructured.NestedString(orders.Object, "spec", "mode")
	point, _, _ := unstructured.NestedString(orders.Object, "spec", "recoveryPointRef", "id")
	digest, _, _ := unstructured.NestedString(orders.Object, "spec", "changeTest", "digest")
	image, _, _ := unstructured.NestedString(orders.Object, "spec", "changeTest", "stepImage")
	if mode != api.ModeDrill || point != "orders-snapshots-point-1" || digest != want || image != changeImage {
		t.Fatalf("restore test: mode %q point %q digest %q image %q, want restore test of the newest point with %s and %s", mode, point, digest, image, want, changeImage)
	}
	if orders.GetLabels()[api.Key("scheduled")] != "change-test" || orders.GetAnnotations()[AnnotationChangeTestProcedure] != "ClusterBackupProcedure/snapshots-a" {
		t.Fatalf("labels %v annotations %v", orders.GetLabels(), orders.GetAnnotations())
	}
	if !ownedByDataSet(orders, "orders-snapshots") {
		t.Fatal("a change test is its DataSet's child")
	}
}

// Only the DataSets whose procedure's digest changed get a new restore test; a runtime that both use changes both.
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
		t.Fatalf("want one new restore test, of ledger-snapshots only, got %v", keys(tests))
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
		t.Fatalf("a shared runtime's change tests a restore of both DataSets again, got %v", keys(tests))
	}
}

// A newer digest supersedes the restore tests of an older one that still run: they are stopped through the normal stop,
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
		t.Fatalf("a new step image changes every digest: want two new restore tests, got %v", keys(after))
	}
	for name := range before {
		stop, found, _ := unstructured.NestedMap(after[name].Object, "spec", "stop")
		if !found {
			t.Fatalf("%s: the superseded restore test was not stopped", name)
		}
		if ds, _, _ := unstructured.NestedString(after[name].Object, "spec", "dataSetRef", "name"); ds == "orders-snapshots" && stop["reason"] != "superseded by digest "+newA {
			t.Fatalf("%s: stop %v, want the reason naming %s", name, stop, newA)
		}
		if stop["requestedBy"] != c.Identity {
			t.Fatalf("%s: stopped by %v, want the coordinator", name, stop["requestedBy"])
		}
	}
	// the stopped restore tests end as Stopped; the metric counts them superseded, never failed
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
		t.Fatalf("a superseded restore test counted as failed: %d", n)
	}
}

// A restore test that failed with a transient class, one Kubernetes reported or one a step declared, such as a list
// stage whose source was busy, is tried once more, and only once; any other failure is final.
func TestATransientFailureRetriesOnce(t *testing.T) {
	for _, transient := range []string{"Evicted", "SourceBusy"} {
		t.Run(transient, func(t *testing.T) { transientFailureRetriesOnce(t, transient) })
	}
}

func transientFailureRetriesOnce(t *testing.T, transient string) {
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
			fail(r, transient)
		} else {
			fail(r, "ToolFailed")
		}
	}
	pass(t, c)
	tests := changeTests(t, platform)
	if len(tests) != 3 {
		t.Fatalf("want one retry, of the transiently failed restore test only, got %v", keys(tests))
	}
	for name, r := range tests {
		if strings.HasSuffix(name, "-retry") {
			if r.GetLabels()[LabelChangeTestAttempt] != "2" {
				t.Fatalf("retry labels %v", r.GetLabels())
			}
			fail(r, transient)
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

// Each restore test serves its result, start and end, so a day's change tests can be counted.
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
	labels := map[string]string{"namespace": "shop", "data_set": "orders-snapshots", "procedure": "snapshots-a", "digest": digest, "stage": "drill"}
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

// sealedFixture is a cluster with one labelled, registered DataSet of Sealed points (spec.points unset) on the procedure
// dump, one unlabelled such DataSet and one labelled DataSet that is not registered yet.
func sealedFixture(t *testing.T) (*fake.FakeDynamicClient, *ChangeTester, *metrics.Registry, *bytes.Buffer) {
	t.Helper()
	runtime := object(g, "ClusterBackupRuntime", "", "tools", map[string]any{"image": map[string]any{"digest": changeRuntime, "platform": "linux/amd64"}})
	procedure := object(g, "ClusterBackupProcedure", "", "dump", map[string]any{"actions": map[string]any{
		"capture": []any{map[string]any{"name": "dump", "exec": []any{"dump"}, "runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "tools"}}},
	}})
	dataSet := func(name string, labelled bool, state string) *unstructured.Unstructured {
		ds := object(g, "DataSet", "shop", name, map[string]any{"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "dump"}})
		ds.SetUID(types.UID("ds-" + name))
		if labelled {
			ds.SetLabels(map[string]string{LabelChangeTest: "true"})
		}
		ds.Object["status"] = map[string]any{"enrollment": map[string]any{"state": state}}
		return ds
	}
	platform := fake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		BoundSets: "DataSetList", Restores: "RestoreList", Backups: "BackupList", Policies: "ExternalPointPolicyList",
		ClusterProcedures: "ClusterBackupProcedureList", Runtimes: "ClusterBackupRuntimeList", Namespaces: "NamespaceList",
	}, runtime, procedure, dataSet("orders-db", true, "Registered"), dataSet("other-db", false, "Registered"), dataSet("new-db", true, "Pending"))
	reg := &metrics.Registry{}
	logs := &bytes.Buffer{}
	c := &ChangeTester{Platform: coordinatorAPI.Dynamic(platform), Image: changeImage, Identity: "system:serviceaccount:backup:yoink-coordinator",
		Now: time.Now, Log: slog.New(slog.NewTextHandler(logs, nil))}
	c.Register(reg)
	return platform, c, reg, logs
}

func captures(t *testing.T, platform *fake.FakeDynamicClient) map[string]*unstructured.Unstructured {
	t.Helper()
	list, err := platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*unstructured.Unstructured{}
	for i := range list.Items {
		out[list.Items[i].GetName()] = &list.Items[i]
	}
	return out
}

// setStatus replaces a Backup's or Restore's status.
func setStatus(t *testing.T, platform *fake.FakeDynamicClient, resource schema.GroupVersionResource, name string, status map[string]any) {
	t.Helper()
	o, err := platform.Resource(resource).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	o.Object["status"] = status
	if _, err := platform.Resource(resource).Namespace("shop").UpdateStatus(t.Context(), o, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func dumpDigest(t *testing.T, platform *fake.FakeDynamicClient, image string) string {
	t.Helper()
	return expected(t, platform, "dump", image)
}

// A labelled, registered DataSet of Sealed points is change-tested by a capture, then a restore test: a restore test of
// an older point would restore with the procedure frozen at its capture, so the coordinator first captures a point with
// the current procedure and then tests a restore of exactly that point. Both carry the digest, and a pass over
// unchanged content starts nothing again.
func TestASealedDataSetCapturesThenDrillsTheCapturedPoint(t *testing.T) {
	platform, c, reg, _ := sealedFixture(t)
	pass(t, c)
	pass(t, c)
	digest := dumpDigest(t, platform, changeImage)
	name := "orders-db-change-" + strings.TrimPrefix(digest, "sha256:")[:10]
	backups := captures(t, platform)
	if len(backups) != 1 || backups[name] == nil {
		t.Fatalf("want one change-test capture %s of the labelled, registered DataSet, got %v", name, keys(backups))
	}
	if tests := changeTests(t, platform); len(tests) != 0 {
		t.Fatalf("no restore test before the capture sealed its point: %v", keys(tests))
	}
	b := backups[name]
	ds, _, _ := unstructured.NestedString(b.Object, "spec", "dataSetRef", "name")
	trigger, _, _ := unstructured.NestedString(b.Object, "spec", "trigger")
	gotDigest, _, _ := unstructured.NestedString(b.Object, "spec", "changeTest", "digest")
	image, _, _ := unstructured.NestedString(b.Object, "spec", "changeTest", "stepImage")
	if ds != "orders-db" || trigger != "change-test" || gotDigest != digest || image != changeImage {
		t.Fatalf("capture spec %v", b.Object["spec"])
	}
	if b.GetLabels()[api.Key("scheduled")] != "change-test" || b.GetLabels()[LabelChangeTestAttempt] != "1" ||
		b.GetAnnotations()[AnnotationChangeTestProcedure] != "ClusterBackupProcedure/dump" || !ownedByDataSet(b, "orders-db") {
		t.Fatalf("capture labels %v annotations %v owners %v", b.GetLabels(), b.GetAnnotations(), b.GetOwnerReferences())
	}
	if n := series(reg, "yoink_procedure_tested", `result="running"`); n != 1 || series(reg, "yoink_procedure_tested", `stage="capture"`) != 1 {
		t.Fatalf("the running capture serves one series of stage capture: %d", n)
	}
	// a newer scheduled Backup sealed a later point: the restore test still takes the change test's own
	newer := object(g, "Backup", "shop", "orders-db-scheduled", map[string]any{"dataSetRef": map[string]any{"name": "orders-db"}})
	newer.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "point-9"}}
	if _, err := platform.Resource(Backups).Namespace("shop").Create(t.Context(), newer, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	setStatus(t, platform, Backups, name, map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "point-7"}, "finishedAt": "2026-12-03T10:05:00Z"})
	pass(t, c)
	pass(t, c)
	tests := changeTests(t, platform)
	if len(tests) != 1 || tests[name] == nil {
		t.Fatalf("want one restore test named after its capture, got %v", keys(tests))
	}
	r := tests[name]
	mode, _, _ := unstructured.NestedString(r.Object, "spec", "mode")
	point, _, _ := unstructured.NestedString(r.Object, "spec", "recoveryPointRef", "id")
	ds, _, _ = unstructured.NestedString(r.Object, "spec", "dataSetRef", "name")
	gotDigest, _, _ = unstructured.NestedString(r.Object, "spec", "changeTest", "digest")
	image, _, _ = unstructured.NestedString(r.Object, "spec", "changeTest", "stepImage")
	if mode != api.ModeDrill || point != "point-7" || ds != "orders-db" || gotDigest != digest || image != changeImage {
		t.Fatalf("restore test spec %v, want a restore test of the capture's own point-7", r.Object["spec"])
	}
	if r.GetLabels()[api.Key("scheduled")] != "change-test" || r.GetLabels()[LabelChangeTestAttempt] != "1" ||
		r.GetAnnotations()[AnnotationChangeTestProcedure] != "ClusterBackupProcedure/dump" || !ownedByDataSet(r, "orders-db") {
		t.Fatalf("restore test labels %v annotations %v", r.GetLabels(), r.GetAnnotations())
	}
	if len(captures(t, platform)) != 2 {
		t.Fatal("a captured digest is not captured again")
	}
	labels := map[string]string{"namespace": "shop", "data_set": "orders-db", "procedure": "dump", "digest": digest, "restore": name}
	with := func(extra ...string) map[string]string {
		out := map[string]string{}
		for k, v := range labels {
			out[k] = v
		}
		for i := 0; i < len(extra); i += 2 {
			out[extra[i]] = extra[i+1]
		}
		return out
	}
	if v, ok := c.tested.Value(with("stage", "capture", "result", "succeeded")); !ok || v != 1 {
		t.Fatalf("the capture serves succeeded once captured: %v %v", v, ok)
	}
	if v, ok := c.finished.Value(with("stage", "capture")); !ok || v != float64(time.Date(2026, 12, 3, 10, 5, 0, 0, time.UTC).Unix()) {
		t.Fatalf("capture finished: %v %v", v, ok)
	}
	if v, ok := c.tested.Value(with("stage", "drill", "result", "running")); !ok || v != 1 {
		t.Fatalf("the restore test serves its own series: %v %v", v, ok)
	}
}

// A change test's capture waits while another Backup of the DataSet runs, as the scheduler's slots do, and says so.
func TestASealedChangeTestWaitsForARunningBackup(t *testing.T) {
	platform, c, _, logs := sealedFixture(t)
	running := object(g, "Backup", "shop", "orders-db-slot", map[string]any{"dataSetRef": map[string]any{"name": "orders-db"}})
	running.Object["status"] = map[string]any{"phase": PhaseRunning}
	if _, err := platform.Resource(Backups).Namespace("shop").Create(t.Context(), running, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 1 {
		t.Fatalf("no capture beside a running Backup: %v", keys(backups))
	}
	if !strings.Contains(logs.String(), "waits for Backup orders-db-slot") {
		t.Fatalf("the wait is not logged: %s", logs)
	}
	setStatus(t, platform, Backups, "orders-db-slot", map[string]any{"phase": PhaseSucceeded})
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 2 {
		t.Fatalf("the capture starts once the other Backup ended: %v", keys(backups))
	}
}

// A capture that failed is a failed change test; a transient one is captured once more as <name>-retry, and the restore
// test of the retry's point is named after the retry.
func TestAFailedCaptureFailsAndATransientOneRetriesOnce(t *testing.T) {
	platform, c, reg, _ := sealedFixture(t)
	pass(t, c)
	digest := dumpDigest(t, platform, changeImage)
	name := "orders-db-change-" + strings.TrimPrefix(digest, "sha256:")[:10]
	setStatus(t, platform, Backups, name, map[string]any{"phase": PhaseFailed, "reason": "Evicted", "finishedAt": "2026-12-03T10:05:00Z"})
	pass(t, c)
	pass(t, c)
	backups := captures(t, platform)
	retry := backups[name+"-retry"]
	if len(backups) != 2 || retry == nil || retry.GetLabels()[LabelChangeTestAttempt] != "2" {
		t.Fatalf("want one retry with attempt 2, got %v", keys(backups))
	}
	if d, _, _ := unstructured.NestedString(retry.Object, "spec", "changeTest", "digest"); d != digest {
		t.Fatalf("retry digest %q", d)
	}
	if len(changeTests(t, platform)) != 0 {
		t.Fatal("a failed capture has no point for a restore test")
	}
	if n := series(reg, "yoink_procedure_tested", `result="failed"`); n != 1 {
		t.Fatalf("the failed capture is a failed test: %d", n)
	}
	setStatus(t, platform, Backups, name+"-retry", map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "point-8"}})
	pass(t, c)
	tests := changeTests(t, platform)
	r := tests[name+"-retry"]
	if len(tests) != 1 || r == nil || r.GetLabels()[LabelChangeTestAttempt] != "2" {
		t.Fatalf("want the restore test named after the retry, got %v", keys(tests))
	}
	if point, _, _ := unstructured.NestedString(r.Object, "spec", "recoveryPointRef", "id"); point != "point-8" {
		t.Fatalf("restore test of %q, want the retry's point-8", point)
	}
	// the retry's restore test failing transiently is final: the change test used its one retry
	setStatus(t, platform, Restores, name+"-retry", map[string]any{"phase": api.Failed, "conditions": []any{map[string]any{
		"type": Succeeded, "status": "False", "reason": "Evicted", "message": "x", "lastTransitionTime": "2026-12-03T10:09:00Z",
	}}})
	pass(t, c)
	if len(captures(t, platform)) != 2 || len(changeTests(t, platform)) != 1 {
		t.Fatalf("a change test retries once: %v %v", keys(captures(t, platform)), keys(changeTests(t, platform)))
	}
	if n := series(reg, "yoink_procedure_tested", `result="failed"`); n != 2 {
		t.Fatalf("failed series of both stages: %d, want 2", n)
	}
}

// A capture that failed for a reason of the data or the procedure is final.
func TestANonTransientCaptureFailureIsFinal(t *testing.T) {
	platform, c, _, _ := sealedFixture(t)
	pass(t, c)
	for name := range captures(t, platform) {
		setStatus(t, platform, Backups, name, map[string]any{"phase": PhaseFailed, "reason": "ToolFailed"})
	}
	pass(t, c)
	if len(captures(t, platform)) != 1 || len(changeTests(t, platform)) != 0 {
		t.Fatalf("got %v %v", keys(captures(t, platform)), keys(changeTests(t, platform)))
	}
}

// A newer digest stops the change-test captures of an older one that still run, with the reason naming the new digest,
// and captures anew once the stopped one ended; the stopped capture counts superseded, never failed.
func TestANewerDigestStopsASupersededCapture(t *testing.T) {
	platform, c, reg, _ := sealedFixture(t)
	pass(t, c)
	old := ""
	for name := range captures(t, platform) {
		old = name
		setStatus(t, platform, Backups, name, map[string]any{"phase": PhaseRunning})
	}
	c.Image = "registry.example/yoink@sha256:" + strings.Repeat("d", 64)
	pass(t, c)
	newDigest := dumpDigest(t, platform, c.Image)
	b := captures(t, platform)[old]
	stop, found, _ := unstructured.NestedMap(b.Object, "spec", "stop")
	if !found || stop["reason"] != "superseded by digest "+newDigest || stop["requestedBy"] != c.Identity {
		t.Fatalf("stop %v, want the coordinator's naming %s", stop, newDigest)
	}
	if len(captures(t, platform)) != 1 {
		t.Fatal("the new capture waits until the superseded one ended")
	}
	setStatus(t, platform, Backups, old, map[string]any{"phase": PhaseStopped, "reason": "Stopped"})
	pass(t, c)
	if len(captures(t, platform)) != 2 {
		t.Fatalf("want the new digest's capture, got %v", keys(captures(t, platform)))
	}
	if series(reg, "yoink_procedure_tested", `result="superseded"`) != 1 || series(reg, "yoink_procedure_tested", `result="failed"`) != 0 {
		t.Fatal("the superseded capture counts superseded")
	}
	// a running restore test of the old digest is stopped too
	newName := "orders-db-change-" + strings.TrimPrefix(newDigest, "sha256:")[:10]
	setStatus(t, platform, Backups, newName, map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "point-3"}})
	pass(t, c)
	setStatus(t, platform, Restores, newName, map[string]any{"phase": api.Running})
	c.Image = changeImage
	pass(t, c)
	if _, found, _ := unstructured.NestedMap(changeTests(t, platform)[newName].Object, "spec", "stop"); !found {
		t.Fatal("the superseded restore test was not stopped")
	}
}

// A held namespace gets no change-test capture, as it gets no scheduled Backup: its Pods would meet the hold.
func TestAHeldNamespaceGetsNoChangeTestCapture(t *testing.T) {
	platform, c, reg, logs := sealedFixture(t)
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "shop", "labels": map[string]any{LabelHold: "true"}, "annotations": map[string]any{LabelHold: "restoring"}}}}
	if _, err := platform.Resource(Namespaces).Create(t.Context(), ns, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 0 {
		t.Fatalf("a held namespace got a capture: %v", keys(backups))
	}
	if !strings.Contains(logs.String(), "namespace shop is held") {
		t.Fatalf("the hold is not logged: %s", logs)
	}
	if n := series(reg, "yoink_procedure_tested", `result="held"`); n != 1 {
		t.Fatalf("held series: %d, want 1", n)
	}
}

// A storage quota that refuses captures refuses a change-test capture too, and the refusal is a visible result.
func TestARefusingQuotaGetsNoChangeTestCapture(t *testing.T) {
	platform, c, reg, _ := sealedFixture(t)
	c.CaptureRefused = func(namespace, name string) string { return "quota shop-storage is exceeded" }
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 0 {
		t.Fatalf("a refusing quota got a capture: %v", keys(backups))
	}
	if n := series(reg, "yoink_procedure_tested", `result="refused"`); n != 1 {
		t.Fatalf("refused series: %d, want 1", n)
	}
	c.CaptureRefused = func(string, string) string { return "" }
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 1 {
		t.Fatalf("the capture starts once the quota allows it: %v", keys(backups))
	}
	if n := series(reg, "yoink_procedure_tested", `result="refused"`); n != 0 {
		t.Fatalf("a refusal that ended is still served: %d", n)
	}
}

// A change test's capture is the first backup of a new data set as much as its first slot is: while the DataSet's
// subject has never been Ready, the capture is not made and waits, visibly, as a held namespace's does, and it starts
// at the pass after the subject turns Ready.
func TestAChangeTestCaptureWaitsForASubjectThatWasNeverReady(t *testing.T) {
	platform, c, reg, logs := sealedFixture(t)
	c.Subjects = func(apiVersion, kind string) (schema.GroupVersionResource, error) { return databases, nil }
	ds, err := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-db", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ds.Object["spec"].(map[string]any)["subjectRef"] = map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}
	if _, err := platform.Resource(BoundSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	subject := object("platform.example/v1", "Database", "shop", "orders", map[string]any{})
	subject.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "Creating"}}}
	if _, err := platform.Resource(databases).Namespace("shop").Create(t.Context(), subject, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 0 {
		t.Fatalf("a subject that was never Ready got a change-test capture: %v", keys(backups))
	}
	if !strings.Contains(logs.String(), "Database orders is not Ready") {
		t.Fatalf("the wait is not logged: %s", logs)
	}
	if n := series(reg, "yoink_procedure_tested", `result="subjectNotReady"`); n != 1 {
		t.Fatalf("subjectNotReady series: %d, want 1", n)
	}
	subject.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "lastTransitionTime": "2026-12-03T06:20:00Z"}}}
	if _, err := platform.Resource(databases).Namespace("shop").UpdateStatus(t.Context(), subject, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 1 {
		t.Fatalf("the capture starts once the subject is Ready: %v", keys(backups))
	}
	if n := series(reg, "yoink_procedure_tested", `result="subjectNotReady"`); n != 0 {
		t.Fatalf("a wait that ended is still served: %d", n)
	}
}

// subjectFixture is sealedFixture whose labelled DataSet orders-db binds the subject Database orders, which has been
// Ready (status.subjectReadySince) and is Ready now, in tier t1 (captureEvery 6h), at a clock the test moves; its first
// change-test capture is made. It returns the capture's name and a function that sets the subject's Ready condition.
func subjectFixture(t *testing.T) (*fake.FakeDynamicClient, *ChangeTester, *metrics.Registry, *bytes.Buffer, *time.Time, string, func(string)) {
	t.Helper()
	platform, c, reg, logs := sealedFixture(t)
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	c.Now = func() time.Time { return now }
	c.Subjects = func(apiVersion, kind string) (schema.GroupVersionResource, error) { return databases, nil }
	if _, err := platform.Resource(api.BackupTiers).Create(t.Context(), object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"}), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ds, err := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-db", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ds.Object["spec"].(map[string]any)["subjectRef"] = map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}
	ds.Object["status"] = map[string]any{"enrollment": map[string]any{"state": "Registered", "tier": "t1"}, "subjectReadySince": "2026-12-01T10:00:00Z"}
	if _, err := platform.Resource(BoundSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	subject := object("platform.example/v1", "Database", "shop", "orders", map[string]any{})
	if _, err := platform.Resource(databases).Namespace("shop").Create(t.Context(), subject, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ready := func(status string) {
		t.Helper()
		s, err := platform.Resource(databases).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		s.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status, "reason": "Restarting",
			"lastTransitionTime": now.Format(time.RFC3339)}}}
		if _, err := platform.Resource(databases).Namespace("shop").UpdateStatus(t.Context(), s, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	ready("True")
	pass(t, c)
	name := "orders-db-change-" + strings.TrimPrefix(dumpDigest(t, platform, changeImage), "sha256:")[:10]
	if captures(t, platform)[name] == nil {
		t.Fatalf("no first capture %s: %v", name, keys(captures(t, platform)))
	}
	return platform, c, reg, logs, &now, name, ready
}

// A capture that failed while its subject was not Ready failed for the subject, not for the procedure: it counts as
// transient, waits while the subject is still not Ready and is captured once more as <name>-retry at the pass after the
// subject reports Ready; the retry's point is tested by a restore as any retry's is.
func TestACaptureThatFailedWhileItsSubjectWasNotReadyRetriesOnceItIsReady(t *testing.T) {
	platform, c, reg, logs, now, name, ready := subjectFixture(t)
	ready("False")
	setStatus(t, platform, Backups, name, map[string]any{"phase": PhaseFailed, "reason": "ToolFailed", "finishedAt": "2026-12-03T10:05:00Z",
		"notReadyAtFailure": "Database orders is not Ready: condition Ready is False (Restarting)"})
	*now = now.Add(10 * time.Minute)
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 1 {
		t.Fatalf("the retry must wait while the subject is not Ready: %v", keys(backups))
	}
	if !strings.Contains(logs.String(), name+"-retry waits") || !strings.Contains(logs.String(), "Database orders is not Ready") {
		t.Fatalf("the wait is not logged: %s", logs)
	}
	if n := series(reg, "yoink_procedure_tested", `restore="`+name+`-retry"`); n != 1 || series(reg, "yoink_procedure_tested", `result="subjectNotReady"`) != 1 {
		t.Fatalf("the waiting retry must be served as subjectNotReady: %d", n)
	}
	*now = now.Add(10 * time.Minute)
	ready("True")
	pass(t, c)
	retry := captures(t, platform)[name+"-retry"]
	if retry == nil || retry.GetLabels()[LabelChangeTestAttempt] != "2" {
		t.Fatalf("want the retry once the subject is Ready, got %v", keys(captures(t, platform)))
	}
	setStatus(t, platform, Backups, name+"-retry", map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "point-9"}})
	pass(t, c)
	if drill := changeTests(t, platform)[name+"-retry"]; drill == nil {
		t.Fatalf("the retry's point must be tested by a restore: %v", keys(changeTests(t, platform)))
	}
	if n := series(reg, "yoink_procedure_tested", `result="subjectNotReady"`); n != 0 {
		t.Fatalf("a wait that ended is still served: %d", n)
	}
}

// A capture that failed while its subject was Ready failed for the procedure or the data: it is final as before,
// also once the subject is Ready again later.
func TestACaptureThatFailedWhileItsSubjectWasReadyIsFinal(t *testing.T) {
	platform, c, _, _, now, name, _ := subjectFixture(t)
	setStatus(t, platform, Backups, name, map[string]any{"phase": PhaseFailed, "reason": "ToolFailed", "finishedAt": "2026-12-03T10:05:00Z"})
	*now = now.Add(10 * time.Minute)
	pass(t, c)
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 1 {
		t.Fatalf("a failure while the subject was Ready must not retry: %v", keys(backups))
	}
}

// A retry waits for its subject only as long as a first slot would: until the tier's captureEvery after the failure.
// When the subject is still not Ready then, the change test ends failed without a retry, says so, and serves no wait;
// it never waits for good.
func TestARetryWaitsForItsSubjectNoLongerThanTheTiersInterval(t *testing.T) {
	platform, c, reg, logs, now, name, ready := subjectFixture(t)
	ready("False")
	setStatus(t, platform, Backups, name, map[string]any{"phase": PhaseFailed, "reason": "ToolFailed", "finishedAt": "2026-12-03T10:05:00Z",
		"notReadyAtFailure": "Database orders is not Ready: condition Ready is False (Restarting)"})
	*now = time.Date(2026, 12, 3, 16, 4, 0, 0, time.UTC)
	pass(t, c)
	if n := series(reg, "yoink_procedure_tested", `result="subjectNotReady"`); n != 1 || len(captures(t, platform)) != 1 {
		t.Fatalf("within the interval the retry waits: %d %v", n, keys(captures(t, platform)))
	}
	*now = time.Date(2026, 12, 3, 16, 6, 0, 0, time.UTC)
	pass(t, c)
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 1 {
		t.Fatalf("past the interval no retry is made: %v", keys(backups))
	}
	if n := series(reg, "yoink_procedure_tested", `result="subjectNotReady"`); n != 0 {
		t.Fatalf("a wait that ended must not be served: %d", n)
	}
	if n := series(reg, "yoink_procedure_tested", `result="failed"`); n != 1 {
		t.Fatalf("the change test failed: %d", n)
	}
	if !strings.Contains(logs.String(), "is not retried") {
		t.Fatalf("giving up is not logged: %s", logs)
	}
	ready("True")
	pass(t, c)
	if backups := captures(t, platform); len(backups) != 1 {
		t.Fatalf("a change test that gave up stays failed: %v", keys(backups))
	}
}

// A fixture that opts into recovers (yoink-backup.org/change-test-recover) and whose procedure declares recover is
// change-tested by capture, then a recover of the captured point over the fixture's own store, whose restore test comes
// first: so a change of the recover steps is proven too. It takes no final point of the disposable fixture.
func TestAFixtureThatOptsIntoRecoversIsChangeTestedByARecover(t *testing.T) {
	platform, c, _, _ := sealedFixture(t)
	proc, err := platform.Resource(ClusterProcedures).Get(t.Context(), "dump", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"description": "rolls back to $(point.time)"}, "spec", "recover")
	_ = unstructured.SetNestedSlice(proc.Object, []any{map[string]any{"exec": []any{"restore"}}}, "spec", "actions", "recover")
	if _, err := platform.Resource(ClusterProcedures).Update(t.Context(), proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	ds, err := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-db", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ds.SetLabels(map[string]string{LabelChangeTest: "true", LabelChangeTestRecover: "true"})
	if _, err := platform.Resource(BoundSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass(t, c)
	digest := dumpDigest(t, platform, changeImage)
	name := "orders-db-change-" + strings.TrimPrefix(digest, "sha256:")[:10]
	setStatus(t, platform, Backups, name, map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "point-7"}})
	pass(t, c)
	r := changeTests(t, platform)[name]
	if r == nil {
		t.Fatalf("no change test %s", name)
	}
	mode, _, _ := unstructured.NestedString(r.Object, "spec", "mode")
	point, _, _ := unstructured.NestedString(r.Object, "spec", "recoveryPointRef", "id")
	final, _, _ := unstructured.NestedString(r.Object, "spec", "finalPoint")
	reason, _, _ := unstructured.NestedString(r.Object, "spec", "reason")
	if mode != api.ModeRecover || point != "point-7" || final != api.FinalPointSkip || !strings.Contains(reason, "change test") {
		t.Fatalf("the change test recovers the captured point over the fixture: %v", r.Object["spec"])
	}
	// without the label, the same procedure is tested by a restore
	ds, _ = platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-db", metav1.GetOptions{})
	ds.SetLabels(map[string]string{LabelChangeTest: "true"})
	if _, err := platform.Resource(BoundSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := platform.Resource(Restores).Namespace("shop").Delete(t.Context(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	pass(t, c)
	if mode, _, _ := unstructured.NestedString(changeTests(t, platform)[name].Object, "spec", "mode"); mode != api.ModeDrill {
		t.Fatalf("a fixture that does not opt in is tested by a restore: %s", mode)
	}
}
