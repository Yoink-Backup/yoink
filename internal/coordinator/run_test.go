package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
)

func object(apiVersion, kind, ns, name string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name, "uid": "uid-" + name, "generation": int64(1)}, "spec": spec}}
	if ns != "" {
		u.SetNamespace(ns)
	}
	return u
}

type registrations struct {
	captureErr error
	catalog    enrollment.CaptureCatalog
	subject    *unstructured.Unstructured
	frozen     int
	// recreated answers for a recreated store and DataSet: of the catalog's identity, with other UIDs
	recreated bool
	// target is the existing store an into writes into, a binding source besides the subject
	target *unstructured.Unstructured
}

func (f *registrations) FreezeCapture(context.Context, string, string) (enrollment.CaptureCatalog, error) {
	f.frozen++
	return f.catalog, nil
}

func (f *registrations) CaptureSubject(context.Context, string, string, map[string]enrollment.InputPin) (enrollment.RestoreSource, error) {
	return enrollment.RestoreSource{Cluster: "east", SubjectUID: f.catalog.SubjectUID, DataSetUID: f.catalog.DataSet.GetUID(), DataSetGeneration: 1}, f.captureErr
}

func (f *registrations) RestoreSubject(context.Context, string, string) (enrollment.RestoreSource, error) {
	identity, err := f.catalog.Identity()
	if f.recreated {
		return enrollment.RestoreSource{Cluster: "east", SubjectUID: "recreated-store", DataSetUID: "recreated-uid", DataSetGeneration: 1, Identity: identity}, err
	}
	return enrollment.RestoreSource{Cluster: "east", SubjectUID: f.catalog.SubjectUID, DataSetUID: f.catalog.DataSet.GetUID(), DataSetGeneration: 1, Identity: identity}, err
}

func (f *registrations) BindingSource(_ context.Context, namespace, apiVersion, kind, name string, uid types.UID) (*unstructured.Unstructured, error) {
	if f.target != nil && namespace == f.target.GetNamespace() && apiVersion == f.target.GetAPIVersion() && kind == f.target.GetKind() && name == f.target.GetName() {
		if uid != f.target.GetUID() {
			return nil, fmt.Errorf("the target was replaced: %s", uid)
		}
		return f.target, nil
	}
	if namespace != "shop" || apiVersion != "platform.example/v1" || kind != "Database" || name != "orders" || uid != f.catalog.SubjectUID {
		return nil, fmt.Errorf("unexpected binding source %s", uid)
	}
	return f.subject, nil
}

func (f *registrations) StoreResource(apiVersion, kind string) (schema.GroupVersionResource, error) {
	if apiVersion != "platform.example/v1" || kind != "Database" {
		return schema.GroupVersionResource{}, fmt.Errorf("no store kind %s %s", apiVersion, kind)
	}
	return schema.GroupVersionResource{Group: "platform.example", Version: "v1", Resource: "databases"}, nil
}

const g = api.Group + "/v1alpha2"

func fixture() (*registrations, []kruntime.Object, *unstructured.Unstructured) {
	digest := "sha256:" + strings.Repeat("e", 64)
	rt := object(g, "ClusterBackupRuntime", "", "postgres-client", map[string]any{"image": map[string]any{
		"digest": digest, "platform": "linux/" + runtime.GOARCH, "sources": []any{map[string]any{"registry": "registry.example/pg"}, map[string]any{"recoveryBundle": true}},
	}})
	proc := object(g, "ClusterBackupProcedure", "", "postgres", map[string]any{
		"subjectTypes": []any{map[string]any{"apiVersion": "platform.example/v1", "kind": "Database"}},
		"runtimeRef":   map[string]any{"kind": "ClusterBackupRuntime", "name": "postgres-client"}, "targetProfileRef": "target",
		"captureBindings": map[string]any{"sourceReader": map[string]any{"from": "subjectRef", "grantRef": "database-backup-reader", "configRef": "libpq-environment"}},
		"artifacts":       map[string]any{"dump": map[string]any{"path": "/point/database.dump"}},
		"actions": map[string]any{
			"capture": []any{
				map[string]any{"bind": "sourceReader", "exec": []any{"pg_dump", "--format=custom"}, "stdout": map[string]any{"artifact": "dump"},
					"outputs": map[string]any{"server": map[string]any{"type": "string", "file": "/work/server"}}},
				// it reads what the first step reported, so it runs in a Pod of its own
				map[string]any{"exec": []any{"psql", "--command=select 1", "--server=$(point.outputs.server)"}, "stdout": map[string]any{"discard": true}},
			},
			"restore": []any{map[string]any{"exec": []any{"pg_restore"}}},
			"verify":  []any{map[string]any{"exec": []any{"psql"}}},
		},
	})
	profile := object(g, "ClusterRecoveryTargetProfile", "", "target", map[string]any{"isolation": "private", "storage": map[string]any{"encryption": "required", "lifetime": "request"}})
	ds := object(g, "DataSet", "shop", "orders", map[string]any{
		"subjectRef": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}, "procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "postgres"},
	})
	// the frozen catalog holds declarations only; the live DataSet carries the enrollment's tier
	live := ds.DeepCopy()
	live.Object["status"] = map[string]any{"enrollment": map[string]any{"state": "Registered", "tier": "t1"}}
	subject := object("platform.example/v1", "Database", "shop", "orders", map[string]any{})
	reg := &registrations{subject: subject, catalog: enrollment.CaptureCatalog{
		Version: 1, Cluster: "east", SubjectUID: subject.GetUID(), DataSet: ds, Procedure: proc, Profile: profile, Runtimes: []*unstructured.Unstructured{rt},
	}}
	grant := object(g, "ClusterBackupGrant", "", "database-backup-reader", map[string]any{"subjects": []any{map[string]any{
		"apiVersion": "platform.example/v1", "kind": "Database", "secret": map[string]any{"nameFrom": "metadata.name", "suffix": "-backup-reader"}, "keys": []any{"host", "password"},
	}}})
	format := object(g, "ClusterBindingFormat", "", "libpq-environment", map[string]any{"env": map[string]any{"PGHOST": "host", "PGPASSWORD": "password"}})
	backup := object(g, "Backup", "shop", "orders-1", map[string]any{"dataSetRef": map[string]any{"name": "orders"}})
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	return reg, []kruntime.Object{grant, format, backup, tier, live}, backup
}

// assignUIDs gives created objects the identity the API server would, which the dispatcher relies on, and answers
// without type metadata, as typed clients receive objects from the API server.
func assignUIDs(client *fake.Clientset) {
	client.PrependReactor("*", "jobs", func(a kt.Action) (bool, kruntime.Object, error) {
		var obj kruntime.Object
		var err error
		switch a.GetVerb() {
		case "create":
			c := a.(kt.CreateAction)
			err = client.Tracker().Create(c.GetResource(), c.GetObject(), c.GetNamespace())
			if err == nil {
				obj, err = client.Tracker().Get(c.GetResource(), c.GetNamespace(), c.GetObject().(metav1.Object).GetName())
			}
		case "get":
			g := a.(kt.GetAction)
			obj, err = client.Tracker().Get(g.GetResource(), g.GetNamespace(), g.GetName())
		default:
			return false, nil, nil
		}
		if j, ok := obj.(*batch.Job); ok {
			j = j.DeepCopy()
			j.TypeMeta = metav1.TypeMeta{}
			return true, j, err
		}
		return true, obj, err
	})
	// the fake answers deletecollection without deleting; the API server deletes what the selector matches
	client.PrependReactor("delete-collection", "*", func(a kt.Action) (bool, kruntime.Object, error) {
		d := a.(kt.DeleteCollectionAction)
		gvk := map[string]schema.GroupVersionKind{"secrets": core.SchemeGroupVersion.WithKind("Secret"), "pods": core.SchemeGroupVersion.WithKind("Pod")}[d.GetResource().Resource]
		list, err := client.Tracker().List(d.GetResource(), gvk, d.GetNamespace())
		if err != nil {
			return true, nil, err
		}
		items, err := meta.ExtractList(list)
		if err != nil {
			return true, nil, err
		}
		for _, item := range items {
			o := item.(metav1.Object)
			if d.GetListRestrictions().Labels.Matches(labels.Set(o.GetLabels())) {
				if err := client.Tracker().Delete(d.GetResource(), d.GetNamespace(), o.GetName()); err != nil {
					return true, nil, err
				}
			}
		}
		return true, nil, nil
	})
	n := 0
	client.PrependReactor("create", "*", func(a kt.Action) (bool, kruntime.Object, error) {
		obj := a.(kt.CreateAction).GetObject().(metav1.Object)
		n++
		if obj.GetUID() == "" {
			obj.SetUID(types.UID(fmt.Sprintf("uid-%d", n)))
		}
		obj.SetResourceVersion(fmt.Sprint(n))
		if obj.GetCreationTimestamp().Time.IsZero() {
			obj.SetCreationTimestamp(metav1.Now())
		}
		return false, nil, nil
	})
	refuseInvalidNodeFields(client)
}

func TestCaptureRunChainsStepsThroughTheDispatcherAndSurvivesRestarts(t *testing.T) {
	reg, platformObjects, backup := fixture()
	kube := fake.NewClientset(&core.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-backup-reader"},
		Data:       map[string][]byte{"host": []byte("db"), "password": []byte("pw"), "uri": []byte("not granted")},
	})
	assignUIDs(kube)
	scheme := kruntime.NewScheme()
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		Backups: "BackupList", Restores: "RestoreList", Grants: "ClusterBackupGrantList", Formats: "ClusterBindingFormatList", api.BackupTiers: "BackupTierList", api.DataSets: "DataSetList",
		api.Imports: "ClusterBackupImportList",
	}, platformObjects...)
	image := "registry.example/yoink@sha256:" + strings.Repeat("c", 64)
	newRunner := func() *Runner {
		return &Runner{
			Cluster: "east", Kube: coordinatorAPI.Kube(kube), Platform: coordinatorAPI.Dynamic(platform), Registrations: reg, Journal: "yoink-journal",
			PlatformImage: image, RunVolume: resource.MustParse("1Gi"),
			Broker: "http://broker", StepDeadline: time.Hour, Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
	}
	current := func() *unstructured.Unstructured {
		b, err := platform.Resource(Backups).Namespace("shop").Get(t.Context(), backup.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	status := func() RunStatus {
		var s RunStatus
		if err := api.Decode(current().Object, &s, "status"); err != nil {
			t.Fatal(err)
		}
		return s
	}
	reconcile := func() {
		t.Helper()
		// A fresh Runner each pass: nothing may live only in memory.
		if err := newRunner().Reconcile(t.Context(), current()); err != nil {
			t.Fatal(err)
		}
	}
	finishAs := func(container string, step StepStatus, result any) {
		t.Helper()
		job, err := kube.BatchV1().Jobs("shop").Get(t.Context(), step.Job, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if job.Spec.Suspend != nil && *job.Spec.Suspend {
			t.Fatalf("step %s was not released", step.Job)
		}
		raw, _ := json.Marshal(map[string]any{"result": result})
		if _, err := kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: step.Job + "-pod", Labels: podLabels(job)},
			Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(job, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
		if _, err := kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(step StepStatus, result any) {
		t.Helper()
		finishAs(fmt.Sprintf("capture-%d", step.Index), step, result)
	}

	// the Job controller updates a new Job right after its creation: the first release meets a conflict
	conflicted := false
	kube.PrependReactor("update", "jobs", func(a kt.Action) (bool, kruntime.Object, error) {
		if !conflicted {
			conflicted = true
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "batch", Resource: "jobs"}, "step", errors.New("the object has been modified"))
		}
		return false, nil, nil
	})
	for !conflicted {
		if err := newRunner().Reconcile(t.Context(), current()); err != nil {
			if !conflicted || !apierrors.IsConflict(err) {
				t.Fatal(err)
			}
			if s := status(); s.Phase != PhaseRunning || s.Steps[0].State != StepPrepared {
				t.Fatalf("a conflict must leave the step for the next pass: %+v", s)
			}
		}
	}
	reconcile() // the next pass releases with the stored approval
	s := status()
	if s.Phase != PhaseRunning || s.Catalog == "" || len(s.Steps) != 1 || s.Steps[0].State != StepReleased || reg.frozen != 1 {
		t.Fatalf("after release of step 1: %+v (frozen %d)", s, reg.frozen)
	}
	originalImage := image
	image = "registry.example/yoink@sha256:" + strings.Repeat("d", 64) // new leader during capture
	reconcile()                                                        // an unfinished Job changes nothing
	if status().Steps[0].State != StepReleased {
		t.Fatal("a running step changed state")
	}
	grant, err := kube.CoreV1().Secrets("shop").Get(t.Context(), s.Steps[0].Job+"-grant", metav1.GetOptions{})
	if err != nil || len(grant.Data) != 2 || grant.OwnerReferences[0].Name != s.Steps[0].Job {
		t.Fatalf("step 1 grant: %+v %v", grant, err)
	}
	dumpBytes := int64(4711)
	finish(s.Steps[0], map[string]any{"stepDigest": s.Steps[0].Digest, "stdout": map[string]any{"path": "/point/database.dump", "bytes": dumpBytes, "digest": "sha256:" + strings.Repeat("f", 64)}, "outputs": map[string]any{"server": "17"}})
	for range 3 { // record step 1, record step 2, release step 2
		reconcile()
	}
	s = status()
	if len(s.Steps) != 2 || s.Steps[0].State != StepSucceeded || s.Steps[1].State != StepReleased {
		t.Fatalf("after step 1: %+v", s)
	}
	checkRunImage(t, kube, s.Steps[1].Job, originalImage)
	plan, err := kube.CoreV1().ConfigMaps("shop").Get(t.Context(), s.Steps[1].Job, metav1.GetOptions{})
	if err != nil || !strings.Contains(stepPlan(plan), `"point.outputs.server":"17"`) {
		t.Fatalf("step 2 must read step 1's pinned output: %v", err)
	}
	finish(s.Steps[1], map[string]any{"stepDigest": s.Steps[1].Digest})
	for range 3 { // record step 2, captured, start the seal
		reconcile()
	}
	if s = status(); s.Phase != PhaseCaptured || len(s.Steps) != 3 || s.Steps[2].Phase != "seal" || reg.frozen != 1 {
		t.Fatalf("run did not finish its capture and start its seal: %+v", s)
	}
	checkRunImage(t, kube, s.Steps[2].Job, originalImage)
	seal, err := kube.CoreV1().ConfigMaps("shop").Get(t.Context(), s.Steps[2].Job, metav1.GetOptions{})
	if err != nil || !strings.Contains(seal.Data["evidence.json"], `"bytes":4711`) || seal.Data["catalog.json"] == "" {
		t.Fatalf("the seal must receive the frozen catalog and step 1's evidence: %v", err)
	}
	finishAs("seal", s.Steps[2], map[string]any{"id": "sha256:" + strings.Repeat("9", 64), "run": "20261127t120000z", "bytes": 4800})
	reconcile()
	if s = status(); s.Phase != PhaseSucceeded || s.Point == nil || s.Point.Run != "20261127t120000z" || s.Point.ID != "sha256:"+strings.Repeat("9", 64) || s.FinishedAt == nil {
		t.Fatalf("run did not record its sealed point: %+v", s)
	}
	if _, err := kube.CoreV1().PersistentVolumeClaims("shop").Get(t.Context(), runVolumeName(current()), metav1.GetOptions{}); err == nil {
		t.Fatal("a sealed run must free its run volume")
	}
	secrets, _ := kube.CoreV1().Secrets("shop").List(t.Context(), metav1.ListOptions{})
	if len(secrets.Items) != 1 {
		t.Fatalf("only the source credential may remain, found %d Secrets", len(secrets.Items))
	}
	if pods, _ := kube.CoreV1().Pods("shop").List(t.Context(), metav1.ListOptions{}); len(pods.Items) != 0 {
		t.Fatalf("a sealed run's Pods must go, or their claims keep its volume: %d remain", len(pods.Items))
	}
	reconcile() // a finished run stays finished
	if status().Phase != PhaseSucceeded {
		t.Fatal("a finished run changed")
	}
}

func TestCaptureRunFailsOnAForeignResult(t *testing.T) {
	reg, platformObjects, backup := fixture()
	kube := fake.NewClientset(&core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-backup-reader"}, Data: map[string][]byte{"host": []byte("db"), "password": []byte("pw")}})
	assignUIDs(kube)
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{Backups: "BackupList", Restores: "RestoreList", Grants: "ClusterBackupGrantList", Formats: "ClusterBindingFormatList", api.BackupTiers: "BackupTierList", api.DataSets: "DataSetList"}, platformObjects...)
	r := &Runner{Cluster: "east", Kube: coordinatorAPI.Kube(kube), Platform: coordinatorAPI.Dynamic(platform), Registrations: reg, Journal: "yoink-journal",
		PlatformImage: "registry.example/yoink@sha256:" + strings.Repeat("c", 64), RunVolume: resource.MustParse("1Gi"), Broker: "http://broker",
		StepDeadline: time.Hour, Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	get := func() *unstructured.Unstructured {
		b, _ := platform.Resource(Backups).Namespace("shop").Get(t.Context(), backup.GetName(), metav1.GetOptions{})
		return b
	}
	for range 3 {
		if err := r.Reconcile(t.Context(), get()); err != nil {
			t.Fatal(err)
		}
	}
	var s RunStatus
	_ = api.Decode(get().Object, &s, "status")
	job, _ := kube.BatchV1().Jobs("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	raw, _ := json.Marshal(map[string]any{"result": map[string]any{"stepDigest": "sha256:" + strings.Repeat("0", 64)}})
	_, _ = kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "p", Labels: podLabels(job)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "capture-1", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{})
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{})
	if err := r.Reconcile(t.Context(), get()); err != nil {
		t.Fatal(err)
	}
	_ = api.Decode(get().Object, &s, "status")
	if s.Phase != PhaseFailed || s.Steps[0].State != StepFailed {
		t.Fatalf("a result of another step must fail the run: %+v", s)
	}
}

// env is one fake cluster with the fixture's registration, its clients and a controllable clock.
type env struct {
	image    string
	t        *testing.T
	reg      *registrations
	kube     *fake.Clientset
	platform *dynfake.FakeDynamicClient
	backup   string
	now      time.Time
	events   *record.FakeRecorder
}

func newEnv(t *testing.T) *env {
	reg, platformObjects, backup := fixture()
	kube := fake.NewClientset(&core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-backup-reader"}, Data: map[string][]byte{"host": []byte("db"), "password": []byte("pw")}})
	assignUIDs(kube)
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Grants: "ClusterBackupGrantList", Formats: "ClusterBindingFormatList", api.BackupTiers: "BackupTierList", api.DataSets: "DataSetList",
		api.Imports: "ClusterBackupImportList", Restores: "RestoreList",
	}, platformObjects...)
	events := record.NewFakeRecorder(256)
	events.IncludeObject = true
	return &env{image: "registry.example/yoink@sha256:" + strings.Repeat("c", 64), t: t, reg: reg, kube: kube, platform: platform, backup: backup.GetName(), now: time.Now(), events: events}
}

func (e *env) runner() *Runner {
	return &Runner{
		Cluster: "east", Kube: coordinatorAPI.Kube(e.kube), Platform: coordinatorAPI.Dynamic(e.platform), Registrations: e.reg, Journal: "yoink-journal",
		PlatformImage: e.image, RunVolume: resource.MustParse("1Gi"),
		Broker: "http://broker", StepDeadline: time.Hour, Now: func() time.Time { return e.now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Events: e.events, Isolation: testIsolation(),
	}
}

func (e *env) reconcile() error {
	b, err := e.platform.Resource(Backups).Namespace("shop").Get(e.t.Context(), e.backup, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return e.runner().Reconcile(e.t.Context(), b)
}

func (e *env) status() RunStatus {
	b, _ := e.platform.Resource(Backups).Namespace("shop").Get(e.t.Context(), e.backup, metav1.GetOptions{})
	var s RunStatus
	_ = api.Decode(b.Object, &s, "status")
	return s
}

func TestATransientAPIErrorWhileFreezingDoesNotFailTheRun(t *testing.T) {
	e := newEnv(t)
	failed := false
	e.kube.PrependReactor("create", "secrets", func(a kt.Action) (bool, kruntime.Object, error) {
		if !failed && a.GetNamespace() == "yoink-journal" {
			failed = true
			return true, nil, apierrors.NewServerTimeout(schema.GroupResource{Resource: "secrets"}, "create", 1)
		}
		return false, nil, nil
	})
	if err := e.reconcile(); err == nil {
		t.Fatal("the timeout must be reported")
	}
	if s := e.status(); s.Phase == PhaseFailed {
		t.Fatalf("a timeout while freezing failed the run: %+v", s)
	}
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if s := e.status(); s.Phase != PhaseRunning || len(s.Steps) != 1 || s.Steps[0].State != StepReleased {
		t.Fatalf("the run must continue after the timeout: %+v", s)
	}
}

func TestAnApprovalThatExpiredBeforeReleaseIsIssuedAgain(t *testing.T) {
	e := newEnv(t)
	// the API refuses every Job update until the outage ends: release fails after the ticket was issued
	outage := true
	e.kube.PrependReactor("update", "jobs", func(kt.Action) (bool, kruntime.Object, error) {
		if outage {
			return true, nil, apierrors.NewServiceUnavailable("API server unavailable")
		}
		return false, nil, nil
	})
	for range 3 {
		_ = e.reconcile()
	}
	if s := e.status(); s.Phase != PhaseRunning || s.Steps[0].State != StepPrepared {
		t.Fatalf("the outage must leave the step prepared: %+v", s)
	}
	outage = false
	e.now = e.now.Add(time.Hour) // the stored approval expired meanwhile
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if s := e.status(); s.Phase != PhaseRunning || s.Steps[0].State != StepReleased {
		t.Fatalf("an expired approval of an unreleased step must be issued again: %+v", s)
	}
}

// podLabels are a Job's Pod labels as the job controller sets them: the template's and the controller's UID.
func podLabels(job *batch.Job) map[string]string {
	labels := maps.Clone(job.Spec.Template.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels["batch.kubernetes.io/controller-uid"] = string(job.UID)
	return labels
}

// stopBackup adds a person's stop to the env's Backup, as admission admits it.
func (e *env) stopBackup(reason string) {
	b, err := e.platform.Resource(Backups).Namespace("shop").Get(e.t.Context(), e.backup, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	stop := map[string]any{"requestedBy": "oidc:jdoe"}
	if reason != "" {
		stop["reason"] = reason
	}
	_ = unstructured.SetNestedField(b.Object, stop, "spec", "stop")
	if _, err := e.platform.Resource(Backups).Namespace("shop").Update(e.t.Context(), b, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
}

func TestAStoppedBackupEndsItsRunningStepRemovesItsRunAndRecordsWhoStoppedIt(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s := e.status()
	if s.Phase != PhaseRunning || len(s.Steps) != 1 || s.Steps[0].State != StepReleased {
		t.Fatalf("the first capture step must run: %+v", s)
	}
	job := s.Steps[0].Job
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{}); err != nil {
		t.Fatalf("the step's Job runs: %v", err)
	}
	e.stopBackup("wrong data set")
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s = e.status()
	if s.Phase != PhaseStopped || s.Reason != string(failure.Stopped) || s.Message != "Stopped by oidc:jdoe: wrong data set" || s.FinishedAt == nil {
		t.Fatalf("the run is recorded as stopped by its person: %+v", s)
	}
	if st := s.Steps[0]; st.State != StepStopped || st.Message != "stopped by oidc:jdoe" || st.FinishedAt == nil {
		t.Fatalf("the running step ends as stopped: %+v", st)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the step's Job is removed: %v", err)
	}
	if _, err := e.kube.CoreV1().PersistentVolumeClaims("shop").Get(t.Context(), runVolumeName(e.get()), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the run volume is removed: %v", err)
	}
	if _, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), job+"-grant", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the step's credential copy is removed: %v", err)
	}
	stopped := false
	for len(e.events.Events) > 0 {
		if ev := <-e.events.Events; strings.HasPrefix(ev, "Normal BackupStopped") && strings.Contains(ev, "oidc:jdoe") {
			stopped = true
		}
	}
	if !stopped {
		t.Fatal("the stop is reported as an Event")
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if e.status().Phase != PhaseStopped {
		t.Fatal("a stopped run is final")
	}
}

func (e *env) get() *unstructured.Unstructured {
	b, err := e.platform.Resource(Backups).Namespace("shop").Get(e.t.Context(), e.backup, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func TestAPersonsBackupBecomesItsDataSetsChild(t *testing.T) {
	e := newEnv(t)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	refs := e.get().GetOwnerReferences()
	if len(refs) != 1 || refs[0].Kind != "DataSet" || refs[0].Name != "orders" || refs[0].UID != "uid-orders" || refs[0].Controller == nil || !*refs[0].Controller {
		t.Fatalf("a Backup a person asked for is adopted by its DataSet: %+v", refs)
	}
}

// A step's Job and Pod name the DataSet they work for, so a namespace's network policies can give one DataSet's steps
// what they need and no other's.
func TestAStepsPodCarriesItsDataSet(t *testing.T) {
	reg, platformObjects, backup := fixture()
	kube := fake.NewClientset(&core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-backup-reader"}, Data: map[string][]byte{"host": []byte("db"), "password": []byte("pw")}})
	assignUIDs(kube)
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{Backups: "BackupList", Restores: "RestoreList", Grants: "ClusterBackupGrantList", Formats: "ClusterBindingFormatList", api.BackupTiers: "BackupTierList", api.DataSets: "DataSetList"}, platformObjects...)
	r := &Runner{Cluster: "east", Kube: coordinatorAPI.Kube(kube), Platform: coordinatorAPI.Dynamic(platform), Registrations: reg, Journal: "yoink-journal",
		PlatformImage: "registry.example/yoink@sha256:" + strings.Repeat("c", 64), RunVolume: resource.MustParse("1Gi"), Broker: "http://broker",
		StepDeadline: time.Hour, Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for range 3 {
		b, _ := platform.Resource(Backups).Namespace("shop").Get(t.Context(), backup.GetName(), metav1.GetOptions{})
		if err := r.Reconcile(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := platform.Resource(Backups).Namespace("shop").Get(t.Context(), backup.GetName(), metav1.GetOptions{})
	var s RunStatus
	_ = api.Decode(b.Object, &s, "status")
	job, err := kube.BatchV1().Jobs("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if job.Labels[api.Key("data-set")] != "orders" || job.Spec.Template.Labels[api.Key("data-set")] != "orders" {
		t.Fatalf("job labels %v, pod labels %v", job.Labels, job.Spec.Template.Labels)
	}
}

func TestInputUpdateAtReleaseFailsTheFrozenRun(t *testing.T) {
	e := newEnv(t)
	e.reg.captureErr = failure.Classed(failure.CaptureInputUpdated, errors.New("input version changed"))
	for range 4 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
		if e.status().Phase == PhaseFailed {
			break
		}
	}
	if s := e.status(); s.Phase != PhaseFailed || s.Reason != string(failure.CaptureInputUpdated) || s.Point != nil {
		t.Fatalf("want a failed capture with its input update reason and no point: %+v", s)
	}
}

func checkRunImage(t *testing.T, kube *fake.Clientset, name, want string) {
	t.Helper()
	job, err := kube.BatchV1().Jobs("shop").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	found := false
	for _, c := range append(spec.InitContainers, spec.Containers...) {
		if len(c.Command) == 1 && c.Command[0] == "/yoink" {
			if c.Image != want {
				t.Errorf("%s %s uses %s, want %s", name, c.Name, c.Image, want)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("%s has no platform worker", name)
	}
}
