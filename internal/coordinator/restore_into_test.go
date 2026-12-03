package coordinator

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
)

var finalPointID = "sha256:" + strings.Repeat("9", 64)

// intoEnv is restoreEnv with a procedure that restores into a Database, its target orders-new and a Restore into it.
func intoEnv(t *testing.T) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	e, _, _ := restoreEnv(t)
	c := e.reg.catalog
	proc := c.Procedure.DeepCopy()
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"targetTypes": []any{map[string]any{"apiVersion": "platform.example/v1", "kind": "Database"}}}, "spec", "into")
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"writer": map[string]any{"from": "target", "grantRef": "database-owner-writer", "configRef": "libpq-environment"}}, "spec", "intoBindings")
	_ = unstructured.SetNestedSlice(proc.Object, []any{
		map[string]any{"bind": "writer", "stdin": map[string]any{"artifact": "dump"}, "exec": []any{"pg_restore", "--no-owner", "--no-acl"}},
	}, "spec", "actions", "into")
	c.Procedure = proc
	e.reg.catalog = c
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	target := object("platform.example/v1", "Database", "shop", "orders-new", map[string]any{})
	e.reg.target = target
	if _, err := e.kube.CoreV1().Secrets("shop").Create(t.Context(), &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-new-postgres-credentials"},
		Data: map[string][]byte{"host": []byte("orders-new"), "password": []byte("owner")}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	grant := object(g, "ClusterBackupGrant", "", "database-owner-writer", map[string]any{"subjects": []any{map[string]any{
		"apiVersion": "platform.example/v1", "kind": "Database", "secret": map[string]any{"nameFrom": "metadata.name", "suffix": "-postgres-credentials"}, "keys": []any{"host", "password"},
	}}})
	if _, err := e.platform.Resource(Grants).Create(t.Context(), grant, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	restore := object(g, "Restore", "shop", "orders-move", map[string]any{
		"mode": "into", "dataSetRef": map[string]any{"name": "orders"}, "reason": "the app's own instance",
		"target": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders-new"},
		"authorization": map[string]any{"cluster": "east", "dataSetUID": string(c.DataSet.GetUID()), "requestedBy": "requester",
			"store":  map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"},
			"target": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders-new"}, "targetUID": string(target.GetUID())},
	})
	if _, err := e.platform.Resource(Restores).Namespace("shop").Create(t.Context(), restore, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return e, restore, catalogs{raw: raw, point: finalPointID}
}

type intoRun struct {
	t       *testing.T
	e       *env
	restore *unstructured.Unstructured
	cat     catalogs
}

func (r intoRun) reconcile() {
	r.t.Helper()
	b, err := r.e.platform.Resource(Restores).Namespace("shop").Get(r.t.Context(), r.restore.GetName(), metav1.GetOptions{})
	if err != nil {
		r.t.Fatal(err)
	}
	runner := r.e.runner()
	runner.Catalogs = r.cat
	if err := runner.ReconcileRestore(r.t.Context(), b); err != nil {
		r.t.Fatal(err)
	}
}

func (r intoRun) status() restoreStatus { return readRestoreStatus(r.t, r.e, r.restore) }

// finalBackup ends the into's final Backup in phase, sealing the point when it succeeded.
func (r intoRun) finalBackup(phase string) *unstructured.Unstructured {
	r.t.Helper()
	backups := r.e.platform.Resource(Backups).Namespace("shop")
	b, err := backups.Get(r.t.Context(), finalBackupName(string(r.restore.GetUID())), metav1.GetOptions{})
	if err != nil {
		r.t.Fatalf("the final Backup: %v", err)
	}
	status := map[string]any{"phase": phase, "message": "the dump failed", "reason": "SourceUnavailable"}
	if phase == api.RunSucceeded {
		status = map[string]any{"phase": phase, "point": map[string]any{"id": finalPointID, "run": "20261129t080000z"}}
	}
	_ = unstructured.SetNestedMap(b.Object, status, "status")
	if _, err := backups.UpdateStatus(r.t.Context(), b, metav1.UpdateOptions{}); err != nil {
		r.t.Fatal(err)
	}
	return b
}

func (r intoRun) finish(job, container string, result any) {
	r.t.Helper()
	ns := "shop"
	j, err := r.e.kube.BatchV1().Jobs(ns).Get(r.t.Context(), job, metav1.GetOptions{})
	if err != nil {
		r.t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"result": result})
	if _, err := r.e.kube.CoreV1().Pods(ns).Create(r.t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: job + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(j, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		r.t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := r.e.kube.BatchV1().Jobs(ns).UpdateStatus(r.t.Context(), j, metav1.UpdateOptions{}); err != nil {
		r.t.Fatal(err)
	}
}

// An into takes the data set's final point with a Backup of its own, which the DataSet owns and the Restore's reason
// explains, then fetches that point and writes it into the target through a grant on the target, starting no private
// target; it ends with the target restored and the granted credential gone.
func TestAnIntoTakesTheFinalPointAndRestoresItIntoTheTarget(t *testing.T) {
	e, restore, cat := intoEnv(t)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	backup, err := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), finalBackupName(uid), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("an into starts with its final Backup: %v", err)
	}
	reason, _, _ := unstructured.NestedString(backup.Object, "spec", "reason")
	trigger, _, _ := unstructured.NestedString(backup.Object, "spec", "trigger")
	owners := backup.GetOwnerReferences()
	if trigger != "request" || !strings.Contains(reason, "orders-move") || !strings.Contains(reason, "the app's own instance") || len(owners) != 1 || owners[0].Kind != "DataSet" {
		t.Fatalf("the final Backup is a request the DataSet owns, with the Restore's reason: %v %q %v", trigger, reason, owners)
	}
	if s := run.status(); s.FinalBackup != finalBackupName(uid) || stepState(s, FinalBackupStep) != api.Running {
		t.Fatalf("the Restore records its final Backup: %+v", s)
	}
	run.reconcile()
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "fetch"), metav1.GetOptions{}); err == nil {
		t.Fatal("an into fetched before its final point was sealed")
	}
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	if s := run.status(); s.FinalPoint != finalPointID || stepState(s, FinalBackupStep) != api.Succeeded {
		t.Fatalf("the Restore records the final point: %+v", s)
	}
	fetch := shortName(uid, "fetch")
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil || !strings.Contains(strings.Join(job.Spec.Template.Spec.Containers[0].Args, " "), finalPointID) {
		t.Fatalf("the fetch takes the final point: %v", err)
	}
	run.finish(fetch, "fetch", map[string]any{"point": finalPointID, "run": "20261129t080000z", "files": 1})
	run.reconcile()
	if pods, _ := e.kube.CoreV1().Pods("shop").List(t.Context(), metav1.ListOptions{LabelSelector: api.Key("target")}); len(pods.Items) != 0 {
		t.Fatal("an into starts no private target")
	}
	into := shortName(uid, "i1")
	plan, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), into, metav1.GetOptions{})
	if err != nil || !strings.Contains(stepPlan(plan), `"phase":"into"`) || !strings.Contains(stepPlan(plan), finalPointID) {
		t.Fatalf("the into step's plan pins its phase and the final point: %v", err)
	}
	grant, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), into+"-grant", metav1.GetOptions{})
	if err != nil || string(grant.Data["host"]) != "orders-new" || grant.Annotations[api.Key("grant-source-uid")] != string(e.reg.target.GetUID()) {
		t.Fatalf("the into step writes through a grant on the target: %v", err)
	}
	released, _ := e.kube.BatchV1().Jobs("shop").Get(t.Context(), into, metav1.GetOptions{})
	if *released.Spec.Suspend {
		t.Fatal("the into step was not released")
	}
	cm, _ := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), into, metav1.GetOptions{})
	run.finish(into, "step", map[string]any{"stepDigest": fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(stepPlan(cm))))})
	run.reconcile()
	s := run.status()
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Succeeded || c == nil || c.Status != metav1.ConditionTrue || c.Reason != "Restored" || !strings.Contains(c.Message, "orders-new") {
		t.Fatalf("the into succeeded: %+v", s)
	}
	if _, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), into+"-grant", metav1.GetOptions{}); err == nil {
		t.Fatal("the granted copy of the target's credential must go with the step")
	}
}

// A final Backup that fails fails the into before it writes anything into the target.
func TestAnIntoWhoseFinalBackupFailsWritesNothing(t *testing.T) {
	e, restore, cat := intoEnv(t)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	run.finalBackup(api.RunFailed)
	run.reconcile()
	s := run.status()
	if s.Phase != api.Failed || stepState(s, FinalBackupStep) != api.Failed || !strings.Contains(s.cause(), "the dump failed") {
		t.Fatalf("a failed final Backup fails the into: %+v", s)
	}
	jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{})
	if len(jobs.Items) != 0 {
		t.Fatalf("a failed into ran %d Jobs", len(jobs.Items))
	}
}

// An into of a target whose kind the point's frozen procedure does not restore into fails before it fetches.
func TestAnIntoOfAKindItsFrozenProcedureDoesNotRestoreIntoFails(t *testing.T) {
	e, restore, cat := intoEnv(t)
	c := e.reg.catalog
	proc := c.Procedure.DeepCopy()
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"targetTypes": []any{map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}}}, "spec", "into")
	c.Procedure = proc
	cat.raw, _ = json.Marshal(c)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	if s := run.status(); s.Phase != api.Failed || !strings.Contains(s.cause(), "does not restore into") {
		t.Fatalf("an into of an undeclared kind fails: %+v", s)
	}
}

// What an into's steps report as they check the target (string outputs, such as how many tables, rows and sequences
// matched the point) is the Restore's: its status records them and its Succeeded message names them, so nobody reads a
// step's log for the result.
func TestAnIntoRecordsWhatItsStepsChecked(t *testing.T) {
	e, restore, cat := intoEnv(t)
	c := e.reg.catalog
	proc := c.Procedure.DeepCopy()
	_ = unstructured.SetNestedSlice(proc.Object, []any{map[string]any{"bind": "writer", "stdin": map[string]any{"artifact": "dump"},
		"exec": []any{"pg_restore", "--no-owner", "--no-acl"},
		"outputs": map[string]any{
			"tables": map[string]any{"type": "string", "file": "/work/tables"}, "rows": map[string]any{"type": "string", "file": "/work/rows"},
			"sequences": map[string]any{"type": "string", "file": "/work/sequences"},
		}}}, "spec", "actions", "into")
	c.Procedure = proc
	e.reg.catalog = c
	raw, _ := json.Marshal(c)
	cat.raw = raw
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	run.reconcile()
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	run.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": finalPointID, "run": "20261129t080000z", "files": 1})
	run.reconcile()
	into := shortName(uid, "i1")
	cm, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), into, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	run.finish(into, "step", map[string]any{"stepDigest": fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(stepPlan(cm)))),
		"outputs": map[string]any{"tables": "19", "rows": "385687", "sequences": "3"}})
	run.reconcile()
	s := run.status()
	if s.Checked["tables"] != "19" || s.Checked["rows"] != "385687" || s.Checked["sequences"] != "3" {
		t.Fatalf("the status records what the steps checked: %+v", s.Checked)
	}
	cond := meta.FindStatusCondition(s.Conditions, Succeeded)
	if cond == nil || !strings.Contains(cond.Message, "rows 385687, sequences 3, tables 19") {
		t.Fatalf("the message names it: %+v", cond)
	}
}

// An into of an object set writes the final point's set whole into the bucket of an into binding, an existing store
// that must be empty, with a job-owned copy of what the binding's grant gives for the target, then records what it
// checked and wrote.
func TestAnIntoMaterializesAnObjectSetStraightIntoTheTargetsBucket(t *testing.T) {
	e, restore, cat := intoEnv(t)
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	proc := c.Procedure
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"type": "versionedObjectSet", "inventory": "/point/objects.json", "source": "blobs"}, "spec", "artifacts", "blobs")
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"bucket": map[string]any{"from": "target", "grantRef": "bucket-writer", "configRef": "s3-reader"}}, "spec", "intoBindings")
	_ = unstructured.SetNestedSlice(proc.Object, []any{map[string]any{"materialize": map[string]any{
		"artifact": "blobs", "destination": "into.bucket", "preserveObjectKeys": true, "writtenInventory": "/work/blobs-written.json"}}}, "spec", "actions", "into")
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	cat.raw = raw
	if _, err := e.kube.CoreV1().Secrets("shop").Create(t.Context(), &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-new-bucket"},
		Data: map[string][]byte{"endpoint": []byte("https://s3.example.com"), "region": []byte("region-a"), "bucket": []byte("orders-new"),
			"access-key-id": []byte("writer"), "secret-access-key": []byte("secret")}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	grant := object(g, "ClusterBackupGrant", "", "bucket-writer", map[string]any{"subjects": []any{map[string]any{
		"apiVersion": "platform.example/v1", "kind": "Database", "secret": map[string]any{"nameFrom": "metadata.name", "suffix": "-bucket"},
		"keys": []any{"endpoint", "region", "bucket", "access-key-id", "secret-access-key"},
	}}})
	if _, err := e.platform.Resource(Grants).Create(t.Context(), grant, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	format := object(g, "ClusterBindingFormat", "", "s3-reader", map[string]any{"env": map[string]any{"S3_BUCKET": "bucket"}})
	if _, err := e.platform.Resource(Formats).Create(t.Context(), format, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	run.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": finalPointID, "run": "20261129t080000z", "files": 1})
	run.reconcile()
	into := shortName(uid, "i1")
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), into, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the materialize Job: %v", err)
	}
	args := strings.Join(job.Spec.Template.Spec.Containers[0].Args, " ")
	for _, want := range []string{"worker materialize", "--recovery-point " + finalPointID, "--target /run/yoink/target", "--existing-empty",
		"--written-inventory /work/blobs-written.json", "--inventory /point/objects.json"} {
		if !strings.Contains(args, want) {
			t.Errorf("materialize Job without %q: %s", want, args)
		}
	}
	if strings.Contains(args, "--sample") {
		t.Errorf("an into writes the whole set: %s", args)
	}
	copied, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), into+"-target", metav1.GetOptions{})
	if err != nil || string(copied.Data["bucket"]) != "orders-new" || copied.Annotations[api.Key("grant-source-uid")] != string(e.reg.target.GetUID()) ||
		len(copied.OwnerReferences) != 1 || copied.OwnerReferences[0].Name != into {
		t.Fatalf("the Job's copy of the target's bucket key: %+v %v", copied, err)
	}
	run.finish(into, "materialize", map[string]any{"verified": 2, "verifiedBytes": 2000, "written": 2, "writtenBytes": 2000, "milliseconds": 1000})
	run.reconcile()
	s := run.status()
	if s.Phase != api.Succeeded || len(s.ObjectSets) != 1 || s.ObjectSets[0].Step != "into-1" || s.ObjectSets[0].WrittenObjects != 2 || s.ObjectSets[0].Sampled {
		t.Fatalf("the into records what it wrote: %+v", s)
	}
}

// importEnv is intoEnv with a Restore into from another cluster's backups: its import lists the other cluster's
// data set app/orders with shop/orders, whose own store receives the point; the point's catalog is the other
// cluster's, read through the import.
func importEnv(t *testing.T, expires time.Time, created time.Time) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	e, _, cat := intoEnv(t)
	c := e.reg.catalog
	// the other cluster's catalog: its DataSet app/orders of cluster west
	other := c
	other.DataSet = c.DataSet.DeepCopy()
	other.DataSet.SetNamespace("app")
	other.DataSet.SetLabels(map[string]string{})
	other.Cluster = "west"
	raw, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	imp := object(g, "ClusterBackupImport", "", "sw-1", map[string]any{"sourceCluster": "west", "expires": expires.UTC().Format(time.RFC3339),
		"dataSets": []any{map[string]any{"from": "app/orders", "to": "shop/orders"}}})
	imp.SetCreationTimestamp(metav1.NewTime(created))
	if _, err := e.platform.Resource(api.Imports).Create(t.Context(), imp, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kube.CoreV1().Secrets("shop").Create(t.Context(), &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-postgres-credentials"},
		Data: map[string][]byte{"host": []byte("orders"), "password": []byte("owner")}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	restore := object(g, "Restore", "shop", "orders-takeover", map[string]any{
		"mode": "into", "dataSetRef": map[string]any{"name": "orders"}, "reason": "the cluster takes over from west",
		"import": map[string]any{"name": "sw-1", "dataSet": "app/orders", "point": importedPointID},
		"authorization": map[string]any{"cluster": "east", "dataSetUID": string(c.DataSet.GetUID()), "dataSetGeneration": c.DataSet.GetGeneration(), "requestedBy": "requester",
			"subjectUID": string(c.SubjectUID), "store": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"},
			"target": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}, "targetUID": string(c.SubjectUID)},
	})
	if _, err := e.platform.Resource(Restores).Namespace("shop").Create(t.Context(), restore, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cat.raw, cat.point, cat.imported = raw, importedPointID, "sw-1"
	return e, restore, cat
}

var importedPointID = "sha256:" + strings.Repeat("8", 64)

// An into from another cluster's backups takes no final point: it reads the import's point's catalog through the
// import, fetches that point and writes it into the DataSet's own store through a grant on it.
func TestAnIntoFromAnImportRestoresTheOtherClustersPointIntoItsOwnStore(t *testing.T) {
	now := time.Now()
	e, restore, cat := importEnv(t, now.Add(time.Hour), now.Add(-time.Hour))
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	if _, err := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), finalBackupName(uid), metav1.GetOptions{}); err == nil {
		t.Fatal("an into from an import took a final point")
	}
	fetch := shortName(uid, "fetch")
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil || !strings.Contains(strings.Join(job.Spec.Template.Spec.Containers[0].Args, " "), importedPointID) {
		t.Fatalf("the fetch takes the import's point: %v %+v", err, run.status())
	}
	run.finish(fetch, "fetch", map[string]any{"point": importedPointID, "run": "20261129t080000z", "files": 1})
	run.reconcile()
	into := shortName(uid, "i1")
	grant, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), into+"-grant", metav1.GetOptions{})
	if err != nil || string(grant.Data["host"]) != "orders" {
		t.Fatalf("the into step writes through a grant on the DataSet's own store: %v %+v", err, run.status())
	}
	cm, _ := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), into, metav1.GetOptions{})
	run.finish(into, "step", map[string]any{"stepDigest": fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(stepPlan(cm))))})
	run.reconcile()
	s := run.status()
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Succeeded || c == nil || !strings.Contains(c.Message, importedPointID) || !strings.Contains(c.Message, "sw-1") {
		t.Fatalf("the into from the import succeeded: %+v", s)
	}
}

// An into from an import that has expired, lasts more than a day or does not list the pair fails before it fetches.
func TestAnIntoFromAnUnusableImportFailsBeforeItFetches(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct{ expires, created time.Time }{
		"expired":           {now.Add(-time.Minute), now.Add(-2 * time.Hour)},
		"more than one day": {now.Add(23 * time.Hour), now.Add(-2 * time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			e, restore, cat := importEnv(t, c.expires, c.created)
			run := intoRun{t: t, e: e, restore: restore, cat: cat}
			run.reconcile()
			if s := run.status(); s.Phase != api.Failed {
				t.Fatalf("an into from an unusable import ran: %+v", s)
			}
			if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(string(restore.GetUID()), "fetch"), metav1.GetOptions{}); err == nil {
				t.Fatal("it fetched")
			}
		})
	}
}

func TestFinalBackupReasonUsesTheCRDCharacterLimit(t *testing.T) {
	e, restore, cat := intoEnv(t)
	reason := strings.Repeat("界", maxRunReason)
	if err := unstructured.SetNestedField(restore.Object, reason, "spec", "reason"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), restore, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	backup, err := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), finalBackupName(string(restore.GetUID())), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, _, _ := unstructured.NestedString(backup.Object, "spec", "reason")
	const prefix = "the final point of Restore orders-move into Database orders-new: "
	if want := prefix + strings.Repeat("界", maxRunReason-len(prefix)); got != want {
		t.Fatalf("final Backup reason retained %d bytes, want %d", len(got), len(want))
	}
}
