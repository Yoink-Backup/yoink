package coordinator

import (
	"encoding/json"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

// recoverEnv is restoreEnv with a procedure that recovers its Database through a grant on the subject's owner login,
// the app's writer Deployment it names as stopped, and a Restore that recovers the point into the Database.
func recoverEnv(t *testing.T, writerReplicas int32, change map[string]any) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	e, _, drilled := restoreEnv(t)
	// the restore test's catalog: its target profile and its restore and verify steps
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(drilled.raw, &c); err != nil {
		t.Fatal(err)
	}
	proc := c.Procedure.DeepCopy()
	_ = unstructured.SetNestedField(proc.Object, map[string]any{
		"description": "rolls the store back to $(point.time); writes since then are lost",
		"stopped":     []any{map[string]any{"kind": "Deployment", "name": "writer"}},
	}, "spec", "recover")
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"owner": map[string]any{"from": "subjectRef", "grantRef": "database-owner-writer", "configRef": "libpq-environment"}}, "spec", "recoverBindings")
	_ = unstructured.SetNestedSlice(proc.Object, []any{
		map[string]any{"bind": "owner", "stdin": map[string]any{"artifact": "dump"}, "exec": []any{"pg_restore", "--clean"}},
	}, "spec", "actions", "recover")
	c.Procedure = proc
	e.reg.catalog = c
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.kube.CoreV1().Secrets("shop").Create(t.Context(), &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-postgres-credentials"},
		Data: map[string][]byte{"host": []byte("orders"), "password": []byte("owner")}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kube.AppsV1().Deployments("shop").Create(t.Context(), &apps.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "writer"},
		Spec: apps.DeploymentSpec{Replicas: &writerReplicas}, Status: apps.DeploymentStatus{Replicas: writerReplicas}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	grant := object(g, "ClusterBackupGrant", "", "database-owner-writer", map[string]any{"subjects": []any{map[string]any{
		"apiVersion": "platform.example/v1", "kind": "Database", "secret": map[string]any{"nameFrom": "metadata.name", "suffix": "-postgres-credentials"}, "keys": []any{"host", "password"},
	}}})
	if _, err := e.platform.Resource(Grants).Create(t.Context(), grant, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	spec := map[string]any{
		"mode": "recover", "dataSetRef": map[string]any{"name": "orders"}, "recoveryPointRef": map[string]any{"id": point}, "reason": "the volume was lost",
		"authorization": map[string]any{"cluster": "east", "dataSetUID": string(c.DataSet.GetUID()), "requestedBy": "requester", "subjectUID": string(c.SubjectUID),
			"store": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}},
	}
	for k, v := range change {
		spec[k] = v
	}
	restore := object(g, "Restore", "shop", "orders-recover", spec)
	if _, err := e.platform.Resource(Restores).Namespace("shop").Create(t.Context(), restore, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return e, restore, catalogs{raw: raw, point: point}
}

// drill runs a recover's restore test of the chosen point to its end: the fetch, the target, the restore and verify
// steps.
func (r intoRun) drill() {
	r.t.Helper()
	d := drillRun{t: r.t, e: r.e, restore: r.restore, cat: r.cat}
	uid := string(r.restore.GetUID())
	fetch := shortName(uid, "fetch")
	job, err := r.e.kube.BatchV1().Jobs("shop").Get(r.t.Context(), fetch, metav1.GetOptions{})
	if err != nil || !strings.Contains(strings.Join(job.Spec.Template.Spec.Containers[0].Args, " "), point) {
		r.t.Fatalf("a recover fetches the chosen point, not its final one: %v", err)
	}
	d.finish(fetch, "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	d.reconcile()
	pod, err := r.e.kube.CoreV1().Pods("shop").Get(r.t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		r.t.Fatalf("a recover restores and verifies its point in a private target first: %v", err)
	}
	serviceUp(r.t, pod)
	if _, err := r.e.kube.CoreV1().Pods("shop").UpdateStatus(r.t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		r.t.Fatal(err)
	}
	for _, job := range []string{shortName(uid, "r1"), shortName(uid, "v1")} {
		d.reconcile()
		d.finish(job, "step", map[string]any{"stepDigest": d.planDigest(job)})
	}
	d.reconcile()
}

// A recover takes a final point of the subject, which the Restore records, then restores the chosen point into a
// private target and verifies it there, removes that target, and only then writes the point into the subject through
// a grant on the subject; it says what it overwrites, with the point's time, before it writes anything.
func TestARecoverTakesTheFinalPointDrillsThePointThenOverwritesTheSubject(t *testing.T) {
	e, restore, cat := recoverEnv(t, 0, nil)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	if s := run.status(); s.Overwrites != "rolls the store back to 2026-11-27T12:00:00Z; writes since then are lost" || s.FinalBackup != finalBackupName(uid) {
		t.Fatalf("a recover says what it overwrites and starts with its final Backup: %+v", s)
	}
	hold, err := e.kube.CoreV1().ConfigMaps(testJournal).Get(t.Context(), recoverHoldName(uid), metav1.GetOptions{})
	if err != nil || hold.Labels[LabelRecoverHold] != "true" || hold.Data["namespace"] != "shop" || hold.Data["workloads"] != "Deployment/writer" || hold.Data["restore"] != "shop/orders-recover" {
		t.Fatalf("a recover holds its stopped workloads from its start: %v %+v", err, hold)
	}
	backup, err := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), finalBackupName(uid), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if reason, _, _ := unstructured.NestedString(backup.Object, "spec", "reason"); !strings.Contains(reason, "before it overwrites Database orders") || !strings.Contains(reason, "the volume was lost") {
		t.Fatalf("the final Backup says why: %q", reason)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "fetch"), metav1.GetOptions{}); err == nil {
		t.Fatal("a recover fetched before its final point was sealed")
	}
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	if s := run.status(); s.FinalPoint != finalPointID {
		t.Fatalf("the Restore records the final point: %+v", s)
	}
	run.drill()
	if s := run.status(); stepState(s, DrillStep) != api.Succeeded || stepState(s, "verify-1") != api.Succeeded {
		t.Fatalf("the restore test passed: %+v", s.Steps)
	}
	if pods, _ := e.kube.CoreV1().Pods("shop").List(t.Context(), metav1.ListOptions{LabelSelector: api.Key("target")}); len(pods.Items) != 0 {
		t.Fatal("the private target goes before the recover writes into the subject")
	}
	step := shortName(uid, "c1")
	plan, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), step, metav1.GetOptions{})
	if err != nil || !strings.Contains(stepPlan(plan), `"phase":"recover"`) || !strings.Contains(stepPlan(plan), point) {
		t.Fatalf("the recover step's plan pins its phase and the chosen point: %v %+v", err, run.status())
	}
	grant, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), step+"-grant", metav1.GetOptions{})
	if err != nil || string(grant.Data["host"]) != "orders" || grant.Annotations[api.Key("grant-source-uid")] != string(e.reg.catalog.SubjectUID) {
		t.Fatalf("the recover step writes through a grant on the subject: %v", err)
	}
	d := drillRun{t, e, restore, cat}
	d.finish(step, "step", map[string]any{"stepDigest": d.planDigest(step)})
	run.reconcile()
	s := run.status()
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Succeeded || c == nil || c.Reason != "Recovered" || !strings.Contains(c.Message, "overwriting") || !strings.Contains(c.Message, finalPointID) {
		t.Fatalf("the recover succeeded and names the final point: %+v", s)
	}
	if _, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), step+"-grant", metav1.GetOptions{}); err == nil {
		t.Fatal("the granted copy of the subject's credential must go with the step")
	}
	if _, err := e.kube.CoreV1().ConfigMaps(testJournal).Get(t.Context(), recoverHoldName(uid), metav1.GetOptions{}); err == nil {
		t.Fatal("the recover hold ends with the recover")
	}
}

// A writer that runs anyway between two recover steps fails the next one before it writes.
func TestAWriterThatRunsBetweenTwoRecoverStepsFailsTheNextOne(t *testing.T) {
	e, restore, _ := recoverEnv(t, 0, map[string]any{"finalPoint": "Skip"})
	c := e.reg.catalog
	var cat catalogs
	{
		_, _, drilled := restoreEnv(t)
		_ = json.Unmarshal(drilled.raw, &c)
	}
	proc := c.Procedure.DeepCopy()
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"description": "d", "stopped": []any{map[string]any{"kind": "Deployment", "name": "writer"}}}, "spec", "recover")
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"owner": map[string]any{"from": "subjectRef", "grantRef": "database-owner-writer", "configRef": "libpq-environment"}}, "spec", "recoverBindings")
	// two groups: a step through the owner binding, then one without it
	_ = unstructured.SetNestedSlice(proc.Object, []any{
		map[string]any{"bind": "owner", "stdin": map[string]any{"artifact": "dump"}, "exec": []any{"pg_restore"}},
		map[string]any{"exec": []any{"true"}},
	}, "spec", "actions", "recover")
	c.Procedure = proc
	raw, _ := json.Marshal(c)
	cat = catalogs{raw: raw, point: point}
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	run.drill()
	d := drillRun{t, e, restore, cat}
	d.finish(shortName(uid, "c1"), "step", map[string]any{"stepDigest": d.planDigest(shortName(uid, "c1"))})
	two := int32(2)
	writer, _ := e.kube.AppsV1().Deployments("shop").Get(t.Context(), "writer", metav1.GetOptions{})
	writer.Spec.Replicas, writer.Status.Replicas = &two, 2
	if _, err := e.kube.AppsV1().Deployments("shop").Update(t.Context(), writer, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	run.reconcile()
	s := run.status()
	cond := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Failed || cond == nil || cond.Reason != string(failure.SubjectNotReady) {
		t.Fatalf("a writer between two recover steps fails the recover: %+v", s)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "c2"), metav1.GetOptions{}); err == nil {
		t.Fatal("the second recover step ran while the writer ran")
	}
}

// A recover whose stopped workload still runs fails after its restore test and before it writes into the subject:
// stopping the app is the person's change, never the platform's.
func TestARecoverWritesNothingWhileAStoppedWorkloadRuns(t *testing.T) {
	e, restore, cat := recoverEnv(t, 2, map[string]any{"finalPoint": "Skip"})
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	if _, err := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), finalBackupName(uid), metav1.GetOptions{}); err == nil {
		t.Fatal("a recover that skips its final point takes none")
	}
	run.drill()
	s := run.status()
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Failed || c == nil || c.Reason != string(failure.SubjectNotReady) || !strings.Contains(c.Message, "Deployment writer (2 of 2 replicas)") {
		t.Fatalf("a running writer fails the recover: %+v", s)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "c1"), metav1.GetOptions{}); err == nil {
		t.Fatal("a recover wrote into the subject while its writer ran")
	}
}

// A recover of a point whose frozen procedure declares no recover fails before it fetches.
func TestARecoverOfAProcedureWithoutRecoverFails(t *testing.T) {
	e, restore, _ := recoverEnv(t, 0, nil)
	c := e.reg.catalog
	proc := c.Procedure.DeepCopy()
	unstructured.RemoveNestedField(proc.Object, "spec", "recover")
	unstructured.RemoveNestedField(proc.Object, "spec", "actions", "recover")
	c.Procedure = proc
	raw, _ := json.Marshal(c)
	run := intoRun{t: t, e: e, restore: restore, cat: catalogs{raw: raw, point: point}}
	run.reconcile()
	s := run.status()
	if s.Phase != api.Failed || !strings.Contains(s.cause(), "does not declare recover") {
		t.Fatalf("a recover of a procedure without one fails: %+v", s)
	}
	if jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{}); len(jobs.Items) != 0 {
		t.Fatalf("a refused recover ran %d Jobs", len(jobs.Items))
	}
}

// failJob ends a step's Job as failed, its container exiting 1.
func failJob(t *testing.T, e *env, job string) {
	t.Helper()
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: job + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(j, "step"), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue, Reason: "BackoffLimitExceeded"}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// A recover step that fails fails the recover and keeps its final point, from which a person rolls back.
func TestAFailedRecoverStepFailsTheRecoverAndKeepsItsFinalPoint(t *testing.T) {
	e, restore, cat := recoverEnv(t, 0, nil)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	run.drill()
	failJob(t, e, shortName(string(restore.GetUID()), "c1"))
	run.reconcile()
	if s := run.status(); s.Phase != api.Failed || s.FinalPoint != finalPointID || stepState(s, "recover-1") != api.Failed {
		t.Fatalf("a failed recover step fails the recover: %+v", s)
	}
}

// A point whose restore test fails its verify step never reaches the subject.
func TestARecoverWhoseDrillFailsWritesNothingIntoTheSubject(t *testing.T) {
	e, restore, cat := recoverEnv(t, 0, map[string]any{"finalPoint": "Skip"})
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	d := drillRun{t, e, restore, cat}
	uid := string(restore.GetUID())
	run.reconcile()
	d.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	d.reconcile()
	pod, err := e.kube.CoreV1().Pods("shop").Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods("shop").UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	d.reconcile()
	d.finish(shortName(uid, "r1"), "step", map[string]any{"stepDigest": d.planDigest(shortName(uid, "r1"))})
	d.reconcile()
	failJob(t, e, shortName(uid, "v1"))
	d.reconcile()
	if s := run.status(); s.Phase != api.Failed || stepState(s, DrillStep) == api.Succeeded {
		t.Fatalf("a failed restore test fails the recover: %+v", s)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "c1"), metav1.GetOptions{}); err == nil {
		t.Fatal("a recover wrote a point into the subject whose restore test failed")
	}
}

// While a recover of a data set runs, every other Backup of it waits: a capture would read a store half restored. The
// recover's own final Backup does not wait for it.
func TestABackupWaitsWhileARecoverOfItsDataSetRuns(t *testing.T) {
	e, restore, cat := recoverEnv(t, 0, nil)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	backups := e.platform.Resource(Backups).Namespace("shop")
	final, err := backups.Get(t.Context(), finalBackupName(string(restore.GetUID())), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	scheduled := object(g, "Backup", "shop", "orders-scheduled", map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "schedule"})
	if scheduled, err = backups.Create(t.Context(), scheduled, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	runner := e.runner()
	runner.Catalogs = cat
	for _, b := range []*unstructured.Unstructured{final, scheduled} {
		if err := runner.Reconcile(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := backups.Get(t.Context(), "orders-scheduled", metav1.GetOptions{})
	if message, _, _ := unstructured.NestedString(got.Object, "status", "message"); !strings.Contains(message, "waits for Restore orders-recover") {
		t.Fatalf("a Backup during a recover waits for it: %q", message)
	}
	got, _ = backups.Get(t.Context(), final.GetName(), metav1.GetOptions{})
	if message, _, _ := unstructured.NestedString(got.Object, "status", "message"); strings.Contains(message, "waits for Restore") {
		t.Fatalf("the recover's own final Backup does not wait for it: %q", message)
	}
}

// A change test recovers a disposable fixture that opted in, whose app runs: it holds and checks no stopped workload.
func TestAChangeTestRecoverOfAFixtureIgnoresItsRunningApp(t *testing.T) {
	e, restore, cat := recoverEnv(t, 2, map[string]any{"finalPoint": "Skip",
		"changeTest": map[string]any{"digest": "sha256:" + strings.Repeat("a", 64), "stepImage": "registry.example/yoink@sha256:" + strings.Repeat("c", 64)}})
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	if _, err := e.kube.CoreV1().ConfigMaps(testJournal).Get(t.Context(), recoverHoldName(uid), metav1.GetOptions{}); err == nil {
		t.Fatal("a change test's recover holds its fixture's app")
	}
	run.drill()
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "c1"), metav1.GetOptions{}); err != nil {
		t.Fatalf("a change test's recover writes while its fixture's app runs: %v %+v", err, run.status())
	}
}

func TestDeletedRecoverReleasesItsHoldWhenItsWorkersAreGone(t *testing.T) {
	e, restore, cat := recoverEnv(t, 0, nil)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	ctx := t.Context()
	name := recoverHoldName(string(restore.GetUID()))
	checkHold := func(want bool) {
		t.Helper()
		if err := e.runner().CollectJournal(ctx); err != nil {
			t.Fatal(err)
		}
		_, err := e.kube.CoreV1().ConfigMaps(testJournal).Get(ctx, name, metav1.GetOptions{})
		if (want && err != nil) || (!want && !apierrors.IsNotFound(err)) {
			t.Fatalf("want hold present=%t, get returned %v", want, err)
		}
	}
	checkHold(true)
	meta := metav1.ObjectMeta{Name: "writing", Namespace: "shop", Labels: map[string]string{api.Key("run"): string(restore.GetUID())}}
	jobs := e.kube.BatchV1().Jobs("shop")
	pods := e.kube.CoreV1().Pods("shop")
	if _, err := jobs.Create(ctx, &batch.Job{ObjectMeta: meta}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.platform.Resource(Restores).Namespace("shop").Delete(ctx, restore.GetName(), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	checkHold(true)
	if _, err := pods.Create(ctx, &core.Pod{ObjectMeta: meta, Status: core.PodStatus{Phase: core.PodRunning}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Delete(ctx, meta.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	checkHold(true)
	if err := pods.Delete(ctx, meta.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	checkHold(false)
}
