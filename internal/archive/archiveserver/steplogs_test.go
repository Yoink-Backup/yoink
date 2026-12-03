package archiveserver

import (
	"context"
	"strings"
	"testing"

	"filippo.io/age"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/archive/archivetest"
)

func in(ns string) context.Context {
	return genericapirequest.WithNamespace(context.Background(), ns)
}

// The REST storage serves what the namespace controller and kubectl ask of a namespaced resource: create, get, a
// list by label, delete and delete of a collection, the namespace taken from the request and never from the body.
func TestTheStorageServesStepLogsPerNamespace(t *testing.T) {
	store, _ := archivetest.Store(t)
	r := &StepLogREST{Store: store}
	var _ interface {
		rest.Creater
		rest.Getter
		rest.Lister
		rest.GracefulDeleter
		rest.CollectionDeleter
		rest.Scoper
		rest.SingularNameProvider
		rest.TableConvertor
	} = r
	create := func(ns string, log *archive.StepLog) error {
		_, err := r.Create(in(ns), log, rest.ValidateAllObjectFunc, &metav1.CreateOptions{})
		return err
	}
	if err := create("shop", archivetest.StepLog("", "uid-1", "capture-1", "yk-uid-1-c1-a1-x", "first")); err != nil {
		t.Fatal(err)
	}
	if err := create("shop", archivetest.StepLog("", "uid-1", "capture-2", "yk-uid-1-c2-a1-x", "second")); err != nil {
		t.Fatal(err)
	}
	if err := create("shop", archivetest.StepLog("", "uid-2", "verify-1", "yk-uid-2-v1-x", "other run")); err != nil {
		t.Fatal(err)
	}
	if err := create("shop", archivetest.StepLog("web", "uid-3", "target", "p", "x")); !apierrors.IsBadRequest(err) {
		t.Fatalf("a body naming another namespace: %v", err)
	}
	if err := create("shop", archivetest.StepLog("", "uid-1", "capture-1", "yk-uid-1-c1-a1-x", "again")); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("a kept log twice: %v", err)
	}
	big := archivetest.StepLog("", "uid-4", "capture-1", "p", strings.Repeat("x", archive.MaxLog+4096))
	if err := create("shop", big); !apierrors.IsBadRequest(err) {
		t.Fatalf("a log above the limit: %v", err)
	}
	refused := func(context.Context, runtime.Object) error { return apierrors.NewForbidden(r.resource(), "x", nil) }
	if _, err := r.Create(in("shop"), archivetest.StepLog("", "uid-5", "capture-1", "p", "x"), refused, &metav1.CreateOptions{}); !apierrors.IsForbidden(err) {
		t.Fatalf("the create validation decides: %v", err)
	}
	got, err := r.Get(in("shop"), archive.Name("uid-1", "capture-1", "yk-uid-1-c1-a1-x"), &metav1.GetOptions{})
	if err != nil || got.(*archive.StepLog).Log != "first" {
		t.Fatalf("get: %+v %v", got, err)
	}
	if _, err := r.Get(in("web"), archive.Name("uid-1", "capture-1", "yk-uid-1-c1-a1-x"), &metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("another namespace: %v", err)
	}
	run1, _ := labels.Parse(archive.LabelRun + "=uid-1")
	list, err := r.List(in("shop"), &metainternalversion.ListOptions{LabelSelector: run1})
	if err != nil || len(list.(*archive.StepLogList).Items) != 2 {
		t.Fatalf("list by run: %+v %v", list, err)
	}
	table, err := r.ConvertToTable(in("shop"), list, nil)
	if err != nil || len(table.Rows) != 2 || len(table.ColumnDefinitions) < 4 {
		t.Fatalf("table: %+v %v", table, err)
	}
	if _, immediate, err := r.Delete(in("shop"), archive.Name("uid-2", "verify-1", "yk-uid-2-v1-x"), rest.ValidateAllObjectFunc, &metav1.DeleteOptions{}); err != nil || !immediate {
		t.Fatalf("delete: %v", err)
	}
	if _, err := r.DeleteCollection(in("shop"), rest.ValidateAllObjectFunc, &metav1.DeleteOptions{}, &metainternalversion.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	left, err := r.List(in("shop"), &metainternalversion.ListOptions{})
	if err != nil || len(left.(*archive.StepLogList).Items) != 0 {
		t.Fatalf("a namespace's logs all go with deletecollection, as the namespace controller deletes them: %+v %v", left, err)
	}
}

// A dry run (kubectl --dry-run=server, a validating client) answers as the request would but keeps and removes nothing.
func TestADryRunChangesNoKeptLog(t *testing.T) {
	store, srv := archivetest.Store(t)
	r := &StepLogREST{Store: store}
	dry := []string{metav1.DryRunAll}
	if _, err := r.Create(in("shop"), archivetest.StepLog("", "uid-1", "capture-1", "p", "x"), nil, &metav1.CreateOptions{DryRun: dry}); err != nil {
		t.Fatal(err)
	}
	if keys := srv.Keys(archivetest.Bucket); len(keys) != 0 {
		t.Fatalf("a dry-run create wrote %v", keys)
	}
	if _, err := r.Create(in("shop"), archivetest.StepLog("", "uid-1", "capture-1", "p", "x"), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Create(in("shop"), archivetest.StepLog("", "uid-1", "capture-1", "p", "x"), nil, &metav1.CreateOptions{DryRun: dry}); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("a dry run of a kept log's create answers as the create would: %v", err)
	}
	name := archive.Name("uid-1", "capture-1", "p")
	if _, _, err := r.Delete(in("shop"), name, nil, &metav1.DeleteOptions{DryRun: dry}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.DeleteCollection(in("shop"), nil, &metav1.DeleteOptions{DryRun: dry}, &metainternalversion.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	if keys := srv.Keys(archivetest.Bucket); len(keys) != 2 {
		t.Fatalf("a dry-run delete removed objects: %v", keys)
	}
}

// Deleting needs only a log's clear object: a log the server can no longer decrypt (another identity) or whose
// encrypted half is gone still goes, or the namespace that holds it could never go.
func TestALogGoesWithoutBeingRead(t *testing.T) {
	store, srv := archivetest.Store(t)
	var log *archive.StepLog
	for _, pod := range []string{"a", "b"} {
		log = archivetest.StepLog("shop", "uid-1", "capture-1", pod, "x")
		if err := store.Put(context.Background(), log); err != nil {
			t.Fatal(err)
		}
	}
	other, _ := age.GenerateX25519Identity()
	r := &StepLogREST{Store: archive.Store{Open: store.Open, Identity: other}}
	if _, _, err := r.Delete(in("shop"), archive.Name("uid-1", "capture-1", "a"), nil, &metav1.DeleteOptions{}); err != nil {
		t.Fatalf("a log of another identity: %v", err)
	}
	if err := srv.Client("region-a", "logs").Delete(context.Background(), archivetest.Bucket, "logs/shop/uid-1/capture-1/b."+string(log.UID)+".age"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.DeleteCollection(in("shop"), nil, &metav1.DeleteOptions{}, &metainternalversion.ListOptions{}); err != nil {
		t.Fatalf("a log without its encrypted half: %v", err)
	}
	if keys := srv.Keys(archivetest.Bucket); len(keys) != 0 {
		t.Fatalf("left %v", keys)
	}
}

func TestStepLogWithLargeAnnotationsRoundTrips(t *testing.T) {
	store, _ := archivetest.Store(t)
	r := &StepLogREST{Store: store}
	log := archivetest.StepLog("shop", "run", "capture", "pod", "kept")
	log.Annotations = map[string]string{"details": strings.Repeat("x", 70<<10)}
	want := log.DeepCopy()
	if _, err := r.Create(in("shop"), log, nil, nil); err != nil {
		t.Fatal(err)
	}
	got, err := r.Get(in("shop"), log.Name, nil)
	if err != nil {
		t.Fatal(err)
	}
	item := got.(*archive.StepLog)
	if item.Annotations["details"] != want.Annotations["details"] || item.Log != want.Log {
		t.Fatal("reading the log lost its annotation or text")
	}
	listed, err := r.List(in("shop"), nil)
	if err != nil || len(listed.(*archive.StepLogList).Items) != 1 {
		t.Fatalf("list: %v", err)
	}
	if _, _, err := r.Delete(in("shop"), log.Name, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestCreateChecksEncodedStepLogMetadataSizeBeforeWriting(t *testing.T) {
	store, srv := archivetest.Store(t)
	r := &StepLogREST{Store: store}
	log := archivetest.StepLog("shop", "run", "capture", "pod", "kept")
	// The API accepts '<' literally, but encoding the stored JSON escapes each one.
	log.Annotations = map[string]string{"details": strings.Repeat("<", archive.MaxRequestBytes/6)}
	for _, dry := range [][]string{{metav1.DryRunAll}, nil} {
		_, err := r.Create(in("shop"), log.DeepCopy(), nil, &metav1.CreateOptions{DryRun: dry})
		if !apierrors.IsRequestEntityTooLargeError(err) {
			t.Errorf("dryRun=%v: got %v, want request entity too large", dry, err)
		}
	}
	if keys := srv.Keys(archivetest.Bucket); len(keys) != 0 {
		t.Fatalf("oversize metadata left objects: %v", keys)
	}
}
