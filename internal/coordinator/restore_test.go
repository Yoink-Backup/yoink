package coordinator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"
)

type catalogs struct {
	raw   []byte
	point string
	// imported is the import whose point the catalog is (ImportCatalog), of the other cluster's data set app/orders
	imported string
	// site is the only site whose copy can be read, unless unread says why not
	site   string
	unread error
}

// CopyCatalog reads the copy of the one site: the capture site's point is no answer for it.
func (c catalogs) CopyCatalog(ctx context.Context, site, namespace, dataSet, point string) (PointDeclarations, error) {
	if site != c.site {
		return PointDeclarations{}, fmt.Errorf("no key of site %s", site)
	}
	if c.unread != nil {
		return PointDeclarations{}, c.unread
	}
	return c.PointCatalog(ctx, namespace, dataSet, point)
}

var dumpEvidence = procedure.Input{Path: "/point/database.dump", Bytes: 4711, Digest: "sha256:" + strings.Repeat("f", 64)}

func (c catalogs) ImportCatalog(_ context.Context, name, namespace, dataSet, point string) (PointDeclarations, error) {
	if c.imported == "" || name != c.imported || namespace != "app" || dataSet != "orders" || point != c.point {
		return PointDeclarations{}, fmt.Errorf("no point %s of %s/%s through import %s", point, namespace, dataSet, name)
	}
	return PointDeclarations{Run: "20261129t080000z", Catalog: c.raw, Evidence: []procedure.Input{dumpEvidence}}, nil
}

func (c catalogs) PointCatalog(_ context.Context, namespace, dataSet, point string) (PointDeclarations, error) {
	if c.imported != "" || namespace != "shop" || dataSet != "orders" || point != c.point {
		return PointDeclarations{}, fmt.Errorf("no point %s of %s/%s", point, namespace, dataSet)
	}
	return PointDeclarations{Run: "20261127t120000z", Catalog: c.raw, Evidence: []procedure.Input{dumpEvidence}, Outputs: map[string]string{"nativeID": "run-7"}}, nil
}

var point = "sha256:" + strings.Repeat("5", 64)

func restoreEnv(t *testing.T) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	e := newEnv(t)
	c := e.reg.catalog
	c.Profile = object(g, "ClusterRecoveryTargetProfile", "", "target", map[string]any{
		"isolation": "private", "storage": map[string]any{"encryption": "required", "lifetime": "request"},
		"services": map[string]any{"postgres": map[string]any{"imageRef": "source-compatible-postgres"}},
		"bindings": map[string]any{
			"database":     map[string]any{"from": "postgres.database"},
			"targetWriter": map[string]any{"from": "postgres.writerConnection", "configRef": "libpq-environment"},
		},
	})
	proc := c.Procedure.DeepCopy()
	_ = unstructured.SetNestedSlice(proc.Object, []any{
		map[string]any{"bind": "targetWriter", "stdin": map[string]any{"artifact": "dump"}, "exec": []any{"pg_restore", "--dbname=$(target.database)", "--native=$(point.outputs.nativeID)"}},
	}, "spec", "actions", "restore")
	// the capture reports the native run's ID, which the point records and its restores read (repository.OutputsOf)
	capture, _, _ := unstructured.NestedSlice(proc.Object, "spec", "actions", "capture")
	capture[0].(map[string]any)["outputs"] = map[string]any{"nativeID": map[string]any{"type": "string", "file": "/work/native-id"}}
	_ = unstructured.SetNestedSlice(proc.Object, capture, "spec", "actions", "capture")
	_ = unstructured.SetNestedSlice(proc.Object, []any{map[string]any{"bind": "targetWriter", "exec": []any{"psql", "-c", "select 1"}}}, "spec", "actions", "verify")
	c.Procedure = proc
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	service := object(g, "ClusterRecoveryService", "", "source-compatible-postgres", map[string]any{
		"runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "postgres-server"}, "port": int64(5432), "dataPath": "/var/lib/postgresql/data",
		"credentials": []any{"password"}, "writablePaths": []any{"/var/run/postgresql", "/tmp"},
		"env":       map[string]any{"POSTGRES_PASSWORD": "$(credentials.password)", "POSTGRES_DB": "restored"},
		"readiness": map[string]any{"exec": []any{"pg_isready"}, "timeout": "5m"},
		"outputs": map[string]any{
			"database":         map[string]any{"value": "restored"},
			"writerConnection": map[string]any{"binding": map[string]any{"host": "$(service.host)", "password": "$(credentials.password)"}},
		},
	})
	server := object(g, "ClusterBackupRuntime", "", "postgres-server", map[string]any{"image": map[string]any{
		"digest": "sha256:" + strings.Repeat("7", 64), "platform": "linux/amd64", "sources": []any{map[string]any{"registry": "registry.example/pg-server"}, map[string]any{"recoveryBundle": true}},
	}})
	restore := object(g, "Restore", "shop", "orders-drill", map[string]any{
		"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}, "recoveryPointRef": map[string]any{"id": point},
		"authorization": map[string]any{"cluster": "east", "dataSetUID": string(c.DataSet.GetUID()),
			"store": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}},
	})
	objs := []kruntime.Object{service, server, restore}
	for _, gvr := range []schema.GroupVersionResource{Grants, Formats, api.BackupTiers, api.DataSets} {
		list, _ := e.platform.Resource(gvr).List(t.Context(), metav1.ListOptions{})
		for i := range list.Items {
			objs = append(objs, &list.Items[i])
		}
	}
	e.platform = dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Restores: "RestoreList", Grants: "ClusterBackupGrantList", Formats: "ClusterBindingFormatList",
		api.BackupTiers: "BackupTierList", api.DataSets: "DataSetList", RecoveryServices: "ClusterRecoveryServiceList", Runtimes: "ClusterBackupRuntimeList",
	}, objs...)
	return e, restore, catalogs{raw: raw, point: point}
}

// drillRun moves one restore test's Restore of restoreEnv's fixture: it reconciles the Restore and ends the Jobs of its
// steps as their Pods would.
type drillRun struct {
	t       *testing.T
	e       *env
	restore *unstructured.Unstructured
	cat     catalogs
}

func (d drillRun) reconcile() {
	d.t.Helper()
	b, err := d.e.platform.Resource(Restores).Namespace(d.restore.GetNamespace()).Get(d.t.Context(), d.restore.GetName(), metav1.GetOptions{})
	if err != nil {
		d.t.Fatal(err)
	}
	r := d.e.runner()
	r.Catalogs = d.cat
	if err := r.ReconcileRestore(d.t.Context(), b); err != nil {
		d.t.Fatal(err)
	}
}

func (d drillRun) status() restoreStatus {
	b, _ := d.e.platform.Resource(Restores).Namespace(d.restore.GetNamespace()).Get(d.t.Context(), d.restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	return s
}

// finish ends a step's Job with the result its container reports.
func (d drillRun) finish(job, container string, result any) {
	d.t.Helper()
	ns, kube := d.restore.GetNamespace(), d.e.kube
	j, err := kube.BatchV1().Jobs(ns).Get(d.t.Context(), job, metav1.GetOptions{})
	if err != nil {
		d.t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"result": result})
	if _, err := kube.CoreV1().Pods(ns).Create(d.t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: job + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(j, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		d.t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := kube.BatchV1().Jobs(ns).UpdateStatus(d.t.Context(), j, metav1.UpdateOptions{}); err != nil {
		d.t.Fatal(err)
	}
}

func (d drillRun) planDigest(job string) string {
	d.t.Helper()
	cm, err := d.e.kube.CoreV1().ConfigMaps(d.restore.GetNamespace()).Get(d.t.Context(), job, metav1.GetOptions{})
	if err != nil {
		d.t.Fatal(err)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(stepPlan(cm))))
}

// pass runs the restore test to its end: the fetch, the target, the restore step and the verify step all succeed.
func (d drillRun) pass() {
	d.t.Helper()
	ns, uid := d.restore.GetNamespace(), string(d.restore.GetUID())
	d.reconcile()
	d.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	d.reconcile()
	pod, err := d.e.kube.CoreV1().Pods(ns).Get(d.t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		d.t.Fatalf("target Pod: %v", err)
	}
	serviceUp(d.t, pod)
	if _, err := d.e.kube.CoreV1().Pods(ns).UpdateStatus(d.t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		d.t.Fatal(err)
	}
	for _, job := range []string{shortName(uid, "r1"), shortName(uid, "v1")} {
		d.reconcile()
		d.finish(job, "step", map[string]any{"stepDigest": d.planDigest(job)})
	}
	d.reconcile()
}

func TestADrillFetchesStartsTheTargetRunsItsStepsAndRemovesTheTarget(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns := "shop"
	d := drillRun{t, e, restore, cat}
	reconcile, status, finish, planDigest := d.reconcile, d.status, d.finish, d.planDigest
	uid := string(restore.GetUID())
	// the restore test was asked for a minute ago
	restore.SetCreationTimestamp(metav1.NewTime(e.now.Add(-time.Minute).Truncate(time.Second)))
	if _, err := e.platform.Resource(Restores).Namespace(ns).Update(t.Context(), restore, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	reconcile()
	originalImage := e.image
	e.image = "registry.example/yoink@sha256:" + strings.Repeat("d", 64) // leader changes during fetch
	fetch := shortName(uid, "fetch")
	job, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil || job.Spec.Template.Spec.ServiceAccountName != FetchAccount || !strings.Contains(strings.Join(job.Spec.Template.Spec.Containers[0].Args, " "), point) {
		t.Fatalf("fetch Job: %v", err)
	}
	finish(fetch, "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	reconcile()
	target := shortName(uid, "target-postgres")
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), target, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("target Pod: %v", err)
	}
	password := slices.IndexFunc(pod.Spec.Containers[0].Env, func(v core.EnvVar) bool { return v.Name == "POSTGRES_PASSWORD" && v.ValueFrom != nil && v.Value == "" })
	if *pod.Spec.AutomountServiceAccountToken || pod.Spec.ServiceAccountName != TargetAccount || password < 0 {
		t.Fatal("a target Pod has no API token, runs as yoink-target and takes its password from its credentials")
	}
	container := pod.Spec.Containers[0]
	if !*container.SecurityContext.ReadOnlyRootFilesystem || len(container.VolumeMounts) != 3 || container.VolumeMounts[1].MountPath != "/var/run/postgresql" {
		t.Fatalf("a target runs on a read-only root with its declared writable paths: %+v", container.VolumeMounts)
	}
	if s := status(); s.Phase != api.Running || stepState(s, "fetch") != api.Succeeded || stepState(s, "target") != api.Running {
		t.Fatalf("waiting for the target: %+v", s)
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	restoreJob := shortName(uid, "r1")
	checkRunImage(t, e.kube, restoreJob, originalImage)
	plan, err := e.kube.CoreV1().ConfigMaps(ns).Get(t.Context(), restoreJob, metav1.GetOptions{})
	if err != nil || !strings.Contains(stepPlan(plan), `"target.database":"restored"`) || !strings.Contains(stepPlan(plan), point) {
		t.Fatalf("restore step plan must pin the target and the point: %v", err)
	}
	if !strings.Contains(stepPlan(plan), `"point.outputs.nativeID":"run-7"`) {
		t.Fatalf("a restore step reads the capture outputs the point records: %s", stepPlan(plan))
	}
	released, _ := e.kube.BatchV1().Jobs(ns).Get(t.Context(), restoreJob, metav1.GetOptions{})
	if *released.Spec.Suspend {
		t.Fatal("the restore step was not released")
	}
	finish(restoreJob, "step", map[string]any{"stepDigest": planDigest(restoreJob)})
	reconcile()
	verifyJob := shortName(uid, "v1")
	checkRunImage(t, e.kube, verifyJob, originalImage)
	finish(verifyJob, "step", map[string]any{"stepDigest": planDigest(verifyJob)})
	reconcile()
	s := status()
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("a passing restore test reports Succeeded=True: %+v", s.Conditions)
	}
	if s.Phase != api.Succeeded || s.Backup != "20261127t120000z" || stepState(s, "verify-1") != api.Succeeded {
		t.Fatalf("restore test did not succeed: %+v", s)
	}
	if _, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), target, metav1.GetOptions{}); err == nil {
		t.Fatal("the private target must be removed")
	}
	if pods, _ := e.kube.CoreV1().Pods(ns).List(t.Context(), metav1.ListOptions{}); len(pods.Items) != 0 {
		t.Fatalf("a finished restore test's Pods must go, or their claims keep its volume: %d remain", len(pods.Items))
	}
	secrets, _ := e.kube.CoreV1().Secrets(ns).List(t.Context(), metav1.ListOptions{})
	if len(secrets.Items) != 1 {
		t.Fatalf("only the source credential may remain, found %d Secrets", len(secrets.Items))
	}
	// the passed restore test left its record in the journal before it reported its end: the point, the outcome, how
	// long it took, how old the data was and the data set's tier
	records, err := RestoreRecords(t.Context(), e.kube, testJournal, ns, "orders")
	if err != nil || len(records) != 1 {
		t.Fatalf("records: %+v, %v", records, err)
	}
	rec := records[0]
	if rec.Restore != "orders-drill" || rec.UID != uid || rec.Mode != api.ModeDrill || !rec.Passed() || rec.Class != "Verified" || rec.Tier != "t1" ||
		rec.Point != point || rec.Backup != "20261127t120000z" || rec.Started == "" || rec.Finished == "" || int64(rec.Seconds) != 60 || rec.External != nil {
		t.Fatalf("record: %+v", rec)
	}
	made, _ := time.Parse(time.RFC3339, "2026-11-27T12:00:00Z")
	if want := e.now.Add(-time.Minute).Truncate(time.Second).Sub(made).Seconds(); rec.DataAgeSeconds == nil || *rec.DataAgeSeconds != want {
		t.Fatalf("the data's age is the request's time less the point's: %v, want %v", rec.DataAgeSeconds, want)
	}
	// and in short in the DataSet's status, which stays when the Restore is deleted
	ds, _ := e.platform.Resource(BoundSets).Namespace(ns).Get(t.Context(), "orders", metav1.GetOptions{})
	shown, _, _ := unstructured.NestedSlice(ds.Object, "status", "restores")
	if len(shown) != 1 {
		t.Fatalf("the DataSet's status: %v", shown)
	}
	if got := shown[0].(map[string]any); got["restore"] != "orders-drill" || got["mode"] != api.ModeDrill || got["phase"] != api.Succeeded || got["tier"] != "t1" ||
		got["point"] != point || got["seconds"] != int64(60) || got["dataAgeSeconds"] == nil {
		t.Fatalf("the DataSet's status: %v", got)
	}
	if tier, _, _ := unstructured.NestedString(ds.Object, "status", "enrollment", "tier"); tier != "t1" {
		t.Fatal("the record's patch keeps the rest of the DataSet's status")
	}
}

func TestAPointOfAnEarlierRegistrationRestoresIntoTheRecreatedStore(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns := "shop"
	// the store and its DataSet were deleted and recreated: the Restore was admitted under the new registration, the
	// point was taken by the earlier one
	_ = unstructured.SetNestedField(restore.Object, "recreated-uid", "spec", "authorization", "dataSetUID")
	if _, err := e.platform.Resource(Restores).Namespace(ns).Update(t.Context(), restore, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	earlier := string(e.reg.catalog.DataSet.GetUID())
	e.reg.recreated = true
	reconcile := func() restoreStatus {
		t.Helper()
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		r := e.runner()
		r.Catalogs = cat
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		b, _ = e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		var s restoreStatus
		_ = api.Decode(b.Object, &s, "status")
		return s
	}
	uid := string(restore.GetUID())
	if s := reconcile(); s.Phase != api.Running || s.PointDataSetUID != earlier || s.PointDataSetUID == "recreated-uid" {
		t.Fatalf("the Restore runs and records the registration its point came from: %+v", s)
	}
	fetch := shortName(uid, "fetch")
	j, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"result": map[string]any{"point": point, "run": "20261127t120000z", "files": 1}})
	if _, err := e.kube.CoreV1().Pods(ns).Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fetch + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if s := reconcile(); s.Phase != api.Running || s.PointDataSetUID != earlier {
		t.Fatalf("the restore step runs: %+v", s)
	}
	// the dispatcher releases the step of the earlier registration's point into the recreated store's DataSet
	released, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{})
	if err != nil || *released.Spec.Suspend {
		t.Fatalf("the restore step of an earlier registration's point was not released: %v", err)
	}
}

func TestADrillOfAnotherStoresPointFails(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	// the DataSet of the same name now protects another store: its points are not this store's
	_ = unstructured.SetNestedField(restore.Object, "invoices", "spec", "authorization", "store", "name")
	if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), restore, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	r := e.runner()
	r.Catalogs = cat
	b, _ := e.platform.Resource(Restores).Namespace("shop").Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	if err := r.ReconcileRestore(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	b, _ = e.platform.Resource(Restores).Namespace("shop").Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Failed || c == nil || c.Reason != string(failure.InvalidDeclaration) ||
		!strings.Contains(c.Message, "Database/orders of namespace shop in cluster east") || !strings.Contains(c.Message, "Database/invoices of namespace shop in cluster east") {
		t.Fatalf("a point of another store must not restore, naming both stores: %+v", s)
	}
	if jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{}); len(jobs.Items) != 0 {
		t.Fatalf("a refused point starts nothing: %d Jobs", len(jobs.Items))
	}
}

func TestAFailedRestoreLeavesNoStepRunning(t *testing.T) {
	e, restore, _ := restoreEnv(t)
	started := metav1.NewTime(e.now)
	status := restoreStatus{Phase: api.Running, Steps: []api.Step{
		{Name: "fetch", State: api.Succeeded, Started: &started, Finished: &started},
		{Name: "target", State: api.Failed, Started: &started, Finished: &started, Message: "exceeded quota"},
		{Name: "restore-1", State: api.Running, Started: &started},
	}}
	if err := e.runner().finishRestore(t.Context(), restore, status, errors.New("target: exceeded quota")); err != nil {
		t.Fatal(err)
	}
	b, err := e.platform.Resource(Restores).Namespace(restore.GetNamespace()).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var got restoreStatus
	if err := api.Decode(b.Object, &got, "status"); err != nil {
		t.Fatal(err)
	}
	if got.Phase != api.Failed {
		t.Fatalf("phase %q", got.Phase)
	}
	for _, s := range got.Steps {
		if s.State == api.Running || s.Finished == nil {
			t.Fatalf("a failed restore keeps step %s %s", s.Name, s.State)
		}
	}
	if s := got.Steps[2]; s.State != api.Failed || s.Message != "stopped: the restore failed" {
		t.Fatalf("an interrupted step names why it stopped: %+v", s)
	}
	// a failed restore leaves its record too, with its cause
	records, err := RestoreRecords(t.Context(), e.kube, testJournal, restore.GetNamespace(), "orders")
	if err != nil || len(records) != 1 || records[0].Passed() || records[0].Phase != api.Failed || records[0].Class != "PlatformError" ||
		records[0].Message != "target: exceeded quota" || records[0].Point != point {
		t.Fatalf("records: %+v, %v", records, err)
	}
}

func readRestoreStatus(t *testing.T, e *env, restore *unstructured.Unstructured) restoreStatus {
	t.Helper()
	b, err := e.platform.Resource(Restores).Namespace(restore.GetNamespace()).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var got restoreStatus
	if err := api.Decode(b.Object, &got, "status"); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestTheStepThatFailedKeepsItsError(t *testing.T) {
	e, restore, _ := restoreEnv(t)
	started := metav1.NewTime(e.now)
	status := restoreStatus{Phase: api.Running, Steps: []api.Step{
		{Name: "fetch", State: api.Succeeded, Started: &started, Finished: &started},
		{Name: "restore-1", State: api.Running, Started: &started},
	}}
	cause := errors.New("binding format libpq-environment: not found")
	if err := e.runner().finishRestore(t.Context(), restore, status, cause); err != nil {
		t.Fatal(err)
	}
	if s := readRestoreStatus(t, e, restore).Steps[1]; s.State != api.Failed || s.Message != cause.Error() {
		t.Fatalf("the running step failed with the restore's cause: %+v", s)
	}
}

func TestAFailedRemovalKeepsTheCauseForTheNextPass(t *testing.T) {
	e, restore, _ := restoreEnv(t)
	started := metav1.NewTime(e.now)
	status := restoreStatus{Phase: api.Running, Steps: []api.Step{{Name: "restore-1", State: api.Running, Started: &started}}}
	fail := true
	e.kube.PrependReactor("delete-collection", "secrets", func(kt.Action) (bool, kruntime.Object, error) {
		return fail, nil, errors.New("the API server is unavailable")
	})
	cause := errors.New("restore-1: native command exited with code 1")
	if err := e.runner().finishRestore(t.Context(), restore, status, cause); err == nil {
		t.Fatal("the removal failed, so the pass must fail")
	}
	got := readRestoreStatus(t, e, restore)
	if got.Phase != api.Running || got.Steps[0].State != api.Running || got.cause() != cause.Error() {
		t.Fatalf("until the target is gone the cause is recorded and the step stays as it was: %+v", got)
	}
}

func TestARecordedFailureIsFinal(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	started := metav1.NewTime(e.now)
	status := restoreStatus{Phase: api.Running, Steps: []api.Step{{Name: "restore-1", State: api.Running, Started: &started}}}
	cause := "restore-1: native command exited with code 1"
	status.outcome(metav1.ConditionFalse, "Failed", cause, restore.GetGeneration(), e.now)
	// a pass recorded the failure, then failed to remove the target
	if err := e.runner().writeRestore(t.Context(), restore, status); err != nil {
		t.Fatal(err)
	}
	r := e.runner()
	r.Catalogs = cat
	if err := r.ReconcileRestore(t.Context(), restore); err != nil {
		t.Fatal(err)
	}
	got := readRestoreStatus(t, e, restore)
	if got.Phase != api.Failed || got.cause() != cause {
		t.Fatalf("the next pass only removes the target and keeps the cause: %+v", got)
	}
	if s := got.Steps[0]; s.State != api.Failed || s.Message != cause {
		t.Fatalf("the step that was running failed with the cause: %+v", s)
	}
	jobs, err := e.kube.BatchV1().Jobs(restore.GetNamespace()).List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("a failed restore starts no step: %d Jobs", len(jobs.Items))
	}
}

func TestAStoppedRestoreEndsItsRunningStepRemovesItsTargetAndRecordsWhoStoppedIt(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns := restore.GetNamespace()
	started := metav1.NewTime(e.now)
	stored, err := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job := shortName(string(stored.GetUID()), "r1")
	if _, err := e.kube.BatchV1().Jobs(ns).Create(t.Context(), &batch.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: job}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	stored.Object["status"] = map[string]any{"phase": api.Running, "steps": []any{
		map[string]any{"name": "fetch", "state": api.Succeeded, "started": started.UTC().Format(time.RFC3339), "finished": started.UTC().Format(time.RFC3339)},
		map[string]any{"name": "target", "state": api.Succeeded, "started": started.UTC().Format(time.RFC3339), "finished": started.UTC().Format(time.RFC3339)},
		map[string]any{"name": "restore-1", "state": api.Running, "started": started.UTC().Format(time.RFC3339)},
	}}
	_ = unstructured.SetNestedField(stored.Object, map[string]any{"requestedBy": "oidc:jdoe"}, "spec", "stop")
	if stored, err = e.platform.Resource(Restores).Namespace(ns).Update(t.Context(), stored, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	r := e.runner()
	r.Catalogs = cat
	if err := r.ReconcileRestore(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	got := readRestoreStatus(t, e, restore)
	c := meta.FindStatusCondition(got.Conditions, Succeeded)
	if got.Phase != api.RunStopped || c == nil || c.Status != metav1.ConditionFalse || c.Reason != string(failure.Stopped) || c.Message != "Stopped by oidc:jdoe" {
		t.Fatalf("the restore is recorded as stopped by its person: %+v", got)
	}
	if s := got.Steps[2]; s.State != api.RunStopped || s.Message != "stopped by oidc:jdoe" || s.Finished == nil {
		t.Fatalf("the running step ends as stopped: %+v", s)
	}
	if _, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), job, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the running step's Job is removed: %v", err)
	}
	stopped := false
	for len(e.events.Events) > 0 {
		if ev := <-e.events.Events; strings.HasPrefix(ev, "Normal RestoreTestStopped") && strings.Contains(ev, "Stopped by oidc:jdoe") {
			stopped = true
		}
	}
	if !stopped {
		t.Fatal("the stop is reported as an Event")
	}
	if err := r.ReconcileRestore(t.Context(), mustGet(t, e, restore)); err != nil {
		t.Fatal(err)
	}
	if readRestoreStatus(t, e, restore).Phase != api.RunStopped {
		t.Fatal("a stopped restore is final")
	}
}

func mustGet(t *testing.T, e *env, restore *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	b, err := e.platform.Resource(Restores).Namespace(restore.GetNamespace()).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAStopAfterARecordedFailureKeepsTheFailure(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	stored := mustGet(t, e, restore)
	stored.Object["status"] = map[string]any{"phase": api.Running, "conditions": []any{map[string]any{
		"type": Succeeded, "status": "False", "reason": string(failure.VerifyMismatch), "message": "verify-1: checksum differs", "lastTransitionTime": "2026-11-27T10:00:00Z",
	}}}
	_ = unstructured.SetNestedField(stored.Object, map[string]any{"requestedBy": "oidc:jdoe"}, "spec", "stop")
	stored, err := e.platform.Resource(Restores).Namespace(restore.GetNamespace()).Update(t.Context(), stored, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := e.runner()
	r.Catalogs = cat
	if err := r.ReconcileRestore(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	got := readRestoreStatus(t, e, restore)
	if c := meta.FindStatusCondition(got.Conditions, Succeeded); got.Phase != api.Failed || c == nil || c.Reason != string(failure.VerifyMismatch) {
		t.Fatalf("a stop that comes after the failure was recorded does not hide it: %+v", got)
	}
}

func TestAStopRemovesTheJobOfAStepWhoseStartWasNotRecordedYet(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns := restore.GetNamespace()
	stored := mustGet(t, e, restore)
	uid := string(stored.GetUID())
	// fetch succeeded and the pass that released restore-1 ended before it recorded the step
	for _, job := range []string{shortName(uid, "fetch"), shortName(uid, "r1")} {
		if _, err := e.kube.BatchV1().Jobs(ns).Create(t.Context(), &batch.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: job}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	stored.Object["status"] = map[string]any{"phase": api.Running, "steps": []any{
		map[string]any{"name": "fetch", "state": api.Succeeded}, map[string]any{"name": "target", "state": api.Succeeded},
	}}
	_ = unstructured.SetNestedField(stored.Object, map[string]any{"requestedBy": "oidc:jdoe"}, "spec", "stop")
	stored, err := e.platform.Resource(Restores).Namespace(ns).Update(t.Context(), stored, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := e.runner()
	r.Catalogs = cat
	if err := r.ReconcileRestore(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	for _, job := range []string{shortName(uid, "fetch"), shortName(uid, "r1")} {
		if _, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), job, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("Job %s outlives the stop: %v", job, err)
		}
	}
}

// A restore beside the live data never runs for a kind whose frozen procedure does not declare beside, or declares it
// unreadably, should one ever pass the reviewer.
func TestARestoreBesideOfAKindThatRefusesItFails(t *testing.T) {
	for _, tc := range []struct {
		name, beside, want string
	}{
		{"undeclared", "", "does not declare beside: beside restores only kinds whose data is inert without its app"},
		{"a word", "allowed", "beside is no declaration of the new store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, restore, cat := restoreEnv(t)
			var c map[string]any
			if err := json.Unmarshal(cat.raw, &c); err != nil {
				t.Fatal(err)
			}
			if tc.beside != "" {
				_ = unstructured.SetNestedField(c, tc.beside, "procedure", "spec", "beside")
			}
			cat.raw, _ = json.Marshal(c)
			_ = unstructured.SetNestedField(restore.Object, "beside", "spec", "mode")
			if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), restore, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			r := e.runner()
			r.Catalogs = cat
			b, _ := e.platform.Resource(Restores).Namespace("shop").Get(t.Context(), restore.GetName(), metav1.GetOptions{})
			if err := r.ReconcileRestore(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			b, _ = e.platform.Resource(Restores).Namespace("shop").Get(t.Context(), restore.GetName(), metav1.GetOptions{})
			var s restoreStatus
			_ = api.Decode(b.Object, &s, "status")
			cond := meta.FindStatusCondition(s.Conditions, Succeeded)
			if s.Phase != api.Failed || cond == nil || cond.Reason != string(failure.InvalidDeclaration) || !strings.Contains(cond.Message, tc.want) {
				t.Fatalf("want failed with %q, got %+v", tc.want, s)
			}
			if jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{}); len(jobs.Items) != 0 {
				t.Fatalf("a refused restore beside starts nothing: %d Jobs", len(jobs.Items))
			}
		})
	}
}

// A restore test starts its target while its point is fetched, not after: the target needs nothing of the point, so its
// Pod, its volume and its readiness overlap the fetch, and the first restore step waits for both.
func TestADrillStartsItsTargetWhileTheFetchRuns(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns, uid := "shop", string(restore.GetUID())
	reconcile := func() {
		t.Helper()
		b, err := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		r := e.runner()
		r.Catalogs = cat
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	if _, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "fetch"), metav1.GetOptions{}); err != nil {
		t.Fatalf("fetch Job: %v", err)
	}
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the target did not start beside the fetch: %v", err)
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if _, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{}); err == nil {
		t.Fatal("a restore step started before its point was fetched")
	}
	finishJob(t, e, ns, shortName(uid, "fetch"), "fetch", map[string]any{"result": map[string]any{"point": cat.point, "run": "20261127t120000z", "files": 1}}, false)
	reconcile()
	if _, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{}); err != nil {
		t.Fatalf("the restore step did not start once the point and the target were there: %v", err)
	}
}
