package coordinator

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kt "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

// databases are the tests' store kind, the subject's: platform.example/v1 Database.
var databases = schema.GroupVersionResource{Group: "platform.example", Version: "v1", Resource: "databases"}

// besideStoreOf is the store the Restore orders-beside creates: the subject's name, then the first 8 characters of the
// Restore's UID.
const besideStoreOf = "orders-restore-uid-orde"

// besideEnv is restoreEnv with a procedure that restores beside: a new Database that takes over the subject's instance,
// size and class, written into by the into steps through a grant on it; and a Restore beside the live data.
func besideEnv(t *testing.T) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	e, _, cat := restoreEnv(t)
	c := e.reg.catalog
	proc := c.Procedure.DeepCopy()
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"store": map[string]any{"copy": []any{"spec.instanceRef", "spec.size", "spec.class"}}}, "spec", "beside")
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
	cat.raw = raw
	// the live subject: its instance and size, no class, and a field the new store does not take over
	e.reg.subject.Object["spec"] = map[string]any{"instanceRef": map[string]any{"name": "main"}, "size": "5Gi", "databaseName": "orders"}
	grant := object(g, "ClusterBackupGrant", "", "database-owner-writer", map[string]any{"subjects": []any{map[string]any{
		"apiVersion": "platform.example/v1", "kind": "Database", "secret": map[string]any{"nameFrom": "metadata.name", "suffix": "-postgres-credentials"}, "keys": []any{"host", "password"},
	}}})
	if _, err := e.platform.Resource(Grants).Create(t.Context(), grant, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// the API server gives a created store its identity
	e.platform.PrependReactor("create", "databases", func(a kt.Action) (bool, kruntime.Object, error) {
		obj := a.(kt.CreateAction).GetObject().(*unstructured.Unstructured)
		obj.SetUID(types.UID("uid-created-" + obj.GetName()))
		obj.SetCreationTimestamp(metav1.NewTime(e.now))
		return false, nil, nil
	})
	restore := object(g, "Restore", "shop", "orders-beside", map[string]any{
		"mode": "beside", "dataSetRef": map[string]any{"name": "orders"}, "recoveryPointRef": map[string]any{"id": point}, "reason": "a deleted row",
		"authorization": map[string]any{"cluster": "east", "dataSetUID": string(c.DataSet.GetUID()), "requestedBy": "requester", "subjectUID": string(c.SubjectUID),
			"store": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}},
	})
	if _, err := e.platform.Resource(Restores).Namespace("shop").Create(t.Context(), restore, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return e, restore, cat
}

// connect gives the new store the connection Secret its grant resolves, as its provisioner would once it is ready.
func connect(t *testing.T, e *env, store string) {
	t.Helper()
	if _, err := e.kube.CoreV1().Secrets("shop").Create(t.Context(), &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: store + "-postgres-credentials"},
		Data: map[string][]byte{"host": []byte(store), "password": []byte("owner")}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func besideStore(t *testing.T, e *env) (*unstructured.Unstructured, error) {
	t.Helper()
	return e.platform.Resource(databases).Namespace("shop").Get(t.Context(), besideStoreOf, metav1.GetOptions{})
}

// stepDone is the result a step Job reports for the plan it was released with.
func stepDone(t *testing.T, e *env, job string) map[string]any {
	t.Helper()
	cm, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), job, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the plan of %s: %v", job, err)
	}
	return map[string]any{"stepDigest": fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(stepPlan(cm))))}
}

// A restore beside fetches its point, creates a new store of the subject's kind in its namespace (named after the
// subject and the Restore, labelled with the Restore, taking over the subject's spec fields the procedure names and no
// other), waits until the store's connection Secret is there, and writes the point into it with the into steps through
// a grant on the new store, starting no private target. It records the store and leaves it for a person.
func TestARestoreBesideCreatesANewStoreAndRestoresIntoIt(t *testing.T) {
	e, restore, cat := besideEnv(t)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	fetch := shortName(uid, "fetch")
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), fetch, metav1.GetOptions{}); err != nil {
		t.Fatalf("a beside fetches its point first: %v", err)
	}
	if _, err := besideStore(t, e); !apierrors.IsNotFound(err) {
		t.Fatalf("a beside creates its store once the point is fetched: %v", err)
	}
	run.finish(fetch, "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	run.reconcile()
	store, err := besideStore(t, e)
	if err != nil {
		t.Fatalf("the beside's new store: %v", err)
	}
	want := map[string]any{"instanceRef": map[string]any{"name": "main"}, "size": "5Gi"}
	if store.GetAPIVersion() != "platform.example/v1" || store.GetKind() != "Database" || !reflect.DeepEqual(store.Object["spec"], want) {
		t.Fatalf("the new store is of the subject's kind with the copied fields alone: %v", store.Object)
	}
	if store.GetLabels()[api.Key("restore")] != uid || store.GetAnnotations()[api.Key("restore")] != "orders-beside" || len(store.GetOwnerReferences()) != 0 {
		t.Fatalf("the new store is labelled with the Restore and owned by nothing: %v", store.Object["metadata"])
	}
	s := run.status()
	if s.Target == nil || *s.Target != (statusTarget{APIVersion: "platform.example/v1", Kind: "Database", Name: besideStoreOf, UID: string(store.GetUID())}) || stepState(s, BesideStoreStep) != api.Running {
		t.Fatalf("the Restore records the new store as soon as it exists: %+v", s)
	}
	into := shortName(uid, "i1")
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), into, metav1.GetOptions{}); err == nil {
		t.Fatal("an into step ran before the new store's connection was ready")
	}
	connect(t, e, besideStoreOf)
	run.reconcile()
	if s := run.status(); stepState(s, BesideStoreStep) != api.Succeeded {
		t.Fatalf("the store step ends once its connection is ready: %+v", s.Steps)
	}
	if pods, _ := e.kube.CoreV1().Pods("shop").List(t.Context(), metav1.ListOptions{LabelSelector: api.Key("target")}); len(pods.Items) != 0 {
		t.Fatal("a beside starts no private target")
	}
	plan, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), into, metav1.GetOptions{})
	if err != nil || !strings.Contains(stepPlan(plan), `"phase":"into"`) || !strings.Contains(stepPlan(plan), point) {
		t.Fatalf("the into step's plan pins its phase and the point: %v", err)
	}
	grant, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), into+"-grant", metav1.GetOptions{})
	if err != nil || string(grant.Data["host"]) != besideStoreOf || grant.Annotations[api.Key("grant-source-uid")] != string(store.GetUID()) {
		t.Fatalf("the into step writes through a grant on the new store: %v", err)
	}
	run.finish(into, "step", stepDone(t, e, into))
	run.reconcile()
	s = run.status()
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Succeeded || c == nil || c.Status != metav1.ConditionTrue || c.Reason != "Restored" || !strings.Contains(c.Message, "Database "+besideStoreOf) {
		t.Fatalf("the beside succeeded, naming its store: %+v", s)
	}
	if _, err := besideStore(t, e); err != nil {
		t.Fatalf("the new store stays until a person removes it: %v", err)
	}
	if _, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), into+"-grant", metav1.GetOptions{}); err == nil {
		t.Fatal("the granted copy of the new store's credential must go with the step")
	}
}

// A beside whose into step fails fails the Restore and never removes the new store: the Restore records it, and its
// message says that it stays for a person to remove.
func TestAFailedRestoreBesideKeepsItsNewStore(t *testing.T) {
	e, restore, cat := besideEnv(t)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	run.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	run.reconcile()
	connect(t, e, besideStoreOf)
	run.reconcile()
	into := shortName(uid, "i1")
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), into, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	run.reconcile()
	s := run.status()
	if s.Phase != api.Failed || s.Target == nil || s.Target.Name != besideStoreOf || !strings.Contains(s.cause(), "Database "+besideStoreOf+" stays") {
		t.Fatalf("a failed beside records its store and says it stays: %+v", s)
	}
	run.reconcile()
	if _, err := besideStore(t, e); err != nil {
		t.Fatalf("a failed beside keeps its new store: %v", err)
	}
}

// A new store whose connection is not ready within the step deadline fails the beside as a timeout; the store stays.
func TestARestoreBesideWhoseStoreNeverConnectsTimesOut(t *testing.T) {
	e, restore, cat := besideEnv(t)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	run.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	run.reconcile()
	run.reconcile()
	if s := run.status(); s.Phase != api.Running {
		t.Fatalf("a store being provisioned keeps the beside waiting: %+v", s)
	}
	e.now = e.now.Add(2 * time.Hour)
	run.reconcile()
	s := run.status()
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Failed || c == nil || c.Reason != string(failure.Timeout) || stepState(s, BesideStoreStep) != api.Failed {
		t.Fatalf("a store that never connects fails the beside as a timeout: %+v", s)
	}
	if _, err := besideStore(t, e); err != nil {
		t.Fatalf("the store stays: %v", err)
	}
}

// A provisioner may write a new store's connection before its user may use the store, such as a database whose owner is
// granted it last: the into steps wait until a store that reports a Ready condition is Ready.
func TestARestoreBesideWaitsUntilItsStoreIsReady(t *testing.T) {
	e, restore, cat := besideEnv(t)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	ready := func(status, message string) {
		t.Helper()
		store, err := besideStore(t, e)
		if err != nil {
			t.Fatal(err)
		}
		store.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status, "reason": "Creating", "message": message}}}
		if _, err := e.platform.Resource(databases).Namespace("shop").Update(t.Context(), store, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	run.reconcile()
	run.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	run.reconcile()
	connect(t, e, besideStoreOf)
	ready("False", "Unready resources: privilege")
	run.reconcile()
	into := shortName(uid, "i1")
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), into, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("an into step ran before the new store was Ready: %v", err)
	}
	if s := run.status(); s.Phase != api.Running || stepState(s, BesideStoreStep) != api.Running {
		t.Fatalf("a store that is not Ready keeps the beside waiting: %+v", s)
	}
	ready("True", "")
	run.reconcile()
	if s := run.status(); stepState(s, BesideStoreStep) != api.Succeeded {
		t.Fatalf("the store step ends once the store is Ready: %+v", s.Steps)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), into, metav1.GetOptions{}); err != nil {
		t.Fatalf("the into step runs once the store is Ready: %v", err)
	}
}

// A new store may connect before its controller first reports a condition. If the live store reports a Ready condition,
// the new one of its kind will too: the into steps wait for it. If the live store reports none, there is none to wait for.
func TestARestoreBesideWaitsForTheConditionItsLiveStoreReports(t *testing.T) {
	for _, reports := range []bool{true, false} {
		t.Run(fmt.Sprintf("the live store reports Ready: %t", reports), func(t *testing.T) {
			e, restore, cat := besideEnv(t)
			if reports {
				e.reg.subject.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
			}
			run := intoRun{t: t, e: e, restore: restore, cat: cat}
			uid := string(restore.GetUID())
			run.reconcile()
			run.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
			run.reconcile()
			connect(t, e, besideStoreOf)
			run.reconcile()
			want := api.Succeeded
			if reports {
				want = api.Running
			}
			if s := run.status(); stepState(s, BesideStoreStep) != want {
				t.Fatalf("the store step of a new store without a condition is %s: %+v", want, s.Steps)
			}
			_, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "i1"), metav1.GetOptions{})
			if apierrors.IsNotFound(err) != reports {
				t.Fatalf("the into step before the new store reports a condition: %v", err)
			}
		})
	}
}

// A new store that connects but never becomes Ready fails the beside as a timeout that says why it is not Ready.
func TestARestoreBesideWhoseStoreNeverBecomesReadyTimesOut(t *testing.T) {
	e, restore, cat := besideEnv(t)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	run.finish(shortName(string(restore.GetUID()), "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	run.reconcile()
	connect(t, e, besideStoreOf)
	store, err := besideStore(t, e)
	if err != nil {
		t.Fatal(err)
	}
	store.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "message": "Unready resources: privilege"}}}
	if _, err := e.platform.Resource(databases).Namespace("shop").Update(t.Context(), store, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(2 * time.Hour)
	run.reconcile()
	s := run.status()
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Failed || c == nil || c.Reason != string(failure.Timeout) || !strings.Contains(s.cause(), "Unready resources: privilege") {
		t.Fatalf("a store that never becomes Ready fails the beside as a timeout: %+v", s)
	}
}

// A store of the new store's name that the Restore did not create is someone else's: the beside fails and leaves it.
func TestARestoreBesideNeverTakesOverAStoreItDidNotCreate(t *testing.T) {
	e, restore, cat := besideEnv(t)
	other := object("platform.example/v1", "Database", "shop", besideStoreOf, map[string]any{"size": "1Gi"})
	if _, err := e.platform.Resource(databases).Namespace("shop").Create(t.Context(), other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	run.finish(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	run.reconcile()
	s := run.status()
	if s.Phase != api.Failed || s.Target != nil || !strings.Contains(s.cause(), "not this Restore's") {
		t.Fatalf("a beside never restores into a store it did not create: %+v", s)
	}
	got, err := besideStore(t, e)
	if err != nil || got.Object["spec"].(map[string]any)["size"] != "1Gi" {
		t.Fatalf("the other store is untouched: %v", err)
	}
}

// The new store's name is the subject's, shortened so that the whole stays a DNS label, then -restore- and the first 8
// characters of the Restore's UID.
func TestABesideStoreIsNamedAfterTheSubjectAndTheRestore(t *testing.T) {
	long := strings.Repeat("a", 45) + "-b" + strings.Repeat("c", 20)
	for subject, want := range map[string]string{
		"orders": "orders-restore-0123abcd",
		long:     strings.Repeat("a", 45) + "-restore-0123abcd",
	} {
		if got := besideStoreName(subject, "0123abcd-ef01-2345-6789-abcdefabcdef"); got != want || len(got) > 63 {
			t.Errorf("%s: got %s, want %s", subject, got, want)
		}
	}
}
