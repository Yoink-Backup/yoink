package coordinator

import (
	"fmt"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"

	coord "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

func run(name, phase string, created time.Time) *unstructured.Unstructured {
	b := object(g, "Backup", "shop", name, map[string]any{"dataSetRef": map[string]any{"name": "orders"}})
	b.SetCreationTimestamp(metav1.NewTime(created))
	if phase != "" {
		b.Object["status"] = map[string]any{"phase": phase}
	}
	return b
}

func TestTheJournalKeepsOnlyWhatLiveRunsNeed(t *testing.T) {
	live := run("orders-live", PhaseRunning, time.Now())
	drill := object(g, "Restore", "shop", "orders-drill", map[string]any{"mode": "drill"})
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{Backups: "BackupList", Restores: "RestoreList"}, live, drill)
	label := func(uid string) map[string]string { return map[string]string{api.Key("run"): uid} }
	kube := fake.NewClientset(
		&core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "yoink-journal", Name: "live-catalog", Labels: label(string(live.GetUID()))}},
		&core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "yoink-journal", Name: "gone-catalog", Labels: label("gone")}},
		&core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "yoink-journal", Name: "drill-approval", Labels: label(string(drill.GetUID()))}},
		&core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "yoink-journal", Name: "unrelated"}},
		&coord.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "yoink-journal", Name: "gone-ticket", Labels: label("gone")}},
		&coord.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "yoink-journal", Name: "yoink-coordinator"}},
	)
	r := &Runner{Kube: coordinatorAPI.Kube(kube), Platform: coordinatorAPI.Dynamic(platform), Journal: "yoink-journal"}
	if err := r.CollectJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	secrets, _ := kube.CoreV1().Secrets("yoink-journal").List(t.Context(), metav1.ListOptions{})
	leases, _ := kube.CoordinationV1().Leases("yoink-journal").List(t.Context(), metav1.ListOptions{})
	var names []string
	for _, s := range secrets.Items {
		names = append(names, s.Name)
	}
	for _, l := range leases.Items {
		names = append(names, l.Name)
	}
	if fmt.Sprint(names) != "[drill-approval live-catalog unrelated yoink-coordinator]" {
		t.Fatalf("journal keeps %v", names)
	}
}

func TestTheSchedulerKeepsAShortHistoryOfFinishedRuns(t *testing.T) {
	now := time.Now()
	var objs []kruntime.Object
	for i := range 5 {
		objs = append(objs, run(fmt.Sprintf("ok-%d", i), PhaseSucceeded, now.Add(time.Duration(i)*time.Hour)))
		objs = append(objs, run(fmt.Sprintf("bad-%d", i), PhaseFailed, now.Add(time.Duration(i)*time.Hour)))
	}
	objs = append(objs, run("running", PhaseRunning, now.Add(-24*time.Hour)))
	for i := range 5 {
		drill := object(g, "Restore", "shop", fmt.Sprintf("orders-test-%d", i), map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}})
		drill.SetLabels(map[string]string{api.Key("scheduled"): "restore-test"})
		drill.SetCreationTimestamp(metav1.NewTime(now.Add(time.Duration(i) * time.Hour)))
		drill.Object["status"] = map[string]any{"phase": api.Succeeded}
		objs = append(objs, drill)
	}
	persons := object(g, "Restore", "shop", "a-persons-drill", map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}})
	persons.Object["status"] = map[string]any{"phase": api.Succeeded}
	objs = append(objs, persons)
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, objs...)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: time.Now}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	list, _ := platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	kept := map[string]bool{}
	for _, b := range list.Items {
		kept[b.GetName()] = true
	}
	for _, want := range []string{"ok-4", "ok-3", "ok-2", "bad-4", "bad-3", "bad-2", "running"} {
		if !kept[want] {
			t.Fatalf("pruned %s; kept %v", want, kept)
		}
	}
	if len(kept) != 7 {
		t.Fatalf("kept %v", kept)
	}
	drills, _ := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	var drillNames []string
	for _, d := range drills.Items {
		drillNames = append(drillNames, d.GetName())
	}
	if fmt.Sprint(drillNames) != "[a-persons-drill orders-test-2 orders-test-3 orders-test-4]" {
		t.Fatalf("scheduled restore tests kept %v; a person's restore test must stay", drillNames)
	}
}

func TestStoppedRunsAreKeptWithTheFailedOnes(t *testing.T) {
	now := time.Now()
	var objs []kruntime.Object
	for i := range 3 {
		objs = append(objs, run(fmt.Sprintf("ok-%d", i), PhaseSucceeded, now.Add(time.Duration(i)*time.Hour)))
	}
	objs = append(objs, run("bad-0", PhaseFailed, now), run("stopped-1", PhaseStopped, now.Add(time.Hour)),
		run("bad-2", PhaseFailed, now.Add(2*time.Hour)), run("stopped-3", PhaseStopped, now.Add(3*time.Hour)))
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, objs...)
	if err := (&Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: time.Now}).Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	list, _ := platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	var names []string
	for _, b := range list.Items {
		names = append(names, b.GetName())
	}
	if fmt.Sprint(names) != "[bad-2 ok-0 ok-1 ok-2 stopped-1 stopped-3]" {
		t.Fatalf("the newest three failed or stopped runs stay beside the newest three succeeded: %v", names)
	}
}

// A pruned run takes its StepLogs with it: one deletecollection by the run's label in its namespace. A failed one is
// logged and never holds up the prune; an archive API that is not there has none to delete.
func TestAPrunedRunTakesItsStepLogs(t *testing.T) {
	now := time.Now()
	var objs []kruntime.Object
	for i := range 4 {
		objs = append(objs, run(fmt.Sprintf("ok-%d", i), PhaseSucceeded, now.Add(time.Duration(i)*time.Hour)))
	}
	drill := object(g, "Restore", "shop", "orders-test-0", map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}})
	drill.SetLabels(map[string]string{api.Key("scheduled"): "restore-test"})
	drill.Object["status"] = map[string]any{"phase": api.Failed}
	objs = append(objs, drill)
	for i := 1; i <= 3; i++ {
		newer := drill.DeepCopy()
		newer.SetName(fmt.Sprintf("orders-test-%d", i))
		newer.SetUID(types.UID(fmt.Sprintf("drill-%d", i)))
		newer.SetCreationTimestamp(metav1.NewTime(now.Add(time.Duration(i) * time.Hour)))
		objs = append(objs, newer)
	}
	for _, answer := range []error{nil, apierrors.NewServiceUnavailable("down"), apierrors.NewNotFound(archive.StepLogs.GroupResource(), "")} {
		platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
			Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
		}, objs...)
		platform.PrependReactor("delete-collection", archive.StepLogResource, func(kt.Action) (bool, kruntime.Object, error) { return answer != nil, nil, answer })
		if err := (&Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Pass(t.Context()); err != nil {
			t.Fatalf("%v: %v", answer, err)
		}
		var selectors []string
		for _, a := range platform.Actions() {
			if a.GetResource() == archive.StepLogs {
				d, ok := a.(kt.DeleteCollectionAction)
				if !ok || a.GetNamespace() != "shop" {
					t.Fatalf("%v: the coordinator only deletes StepLogs, in the run's namespace: %#v", answer, a)
				}
				selectors = append(selectors, d.GetListRestrictions().Labels.String())
			}
		}
		pruned := []string{archive.LabelRun + "=" + string(objs[0].(*unstructured.Unstructured).GetUID()), archive.LabelRun + "=" + string(drill.GetUID())}
		slices.Sort(selectors)
		slices.Sort(pruned)
		if fmt.Sprint(selectors) != fmt.Sprint(pruned) {
			t.Fatalf("%v: deleted StepLogs %v, want %v", answer, selectors, pruned)
		}
		if _, err := platform.Resource(Backups).Namespace("shop").Get(t.Context(), "ok-0", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("%v: the run itself is pruned: %v", answer, err)
		}
	}
}

// A scheduled run of the current slot is what keeps the scheduler from starting that slot again: the scheduler starts a
// slot's Backup under the slot's name and takes an existing one as started. So the history never prunes a run of a slot
// still current, however many runs ended after it; a stopped slot run does not come back.
func TestTheHistoryKeepsTheRunOfTheCurrentSlot(t *testing.T) {
	now := time.Now()
	slot := Slot(now, 24*time.Hour)
	current := run(BackupName("orders", slot), PhaseStopped, now.Add(-4*time.Hour))
	current.Object["spec"].(map[string]any)["trigger"] = "schedule"
	current.Object["spec"].(map[string]any)["schedule"] = map[string]any{"slot": slot.UTC().Format(time.RFC3339), "tier": "t2", "every": "24h"}
	objs := []kruntime.Object{current}
	for i := range 3 {
		objs = append(objs, run(fmt.Sprintf("orders-r%d", i), PhaseStopped, now.Add(-time.Duration(3-i)*time.Hour)))
	}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, objs...)
	if err := (&Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: time.Now}).Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := platform.Resource(Backups).Namespace("shop").Get(t.Context(), current.GetName(), metav1.GetOptions{}); err != nil {
		t.Fatalf("the current slot's stopped run was pruned, so the scheduler would start the slot again: %v", err)
	}
}

// A Backup counts for the history like any other, a change test's capture too, but while a change test's restore test
// of its sealed point has not finished, the history keeps it: the restore test proves that point, and the change test
// reads its outcome beside it. Once the restore test finished, the Backup is pruned as usual.
func TestTheHistoryKeepsABackupWhileAChangeTestDrillsItsPoint(t *testing.T) {
	now := time.Now()
	var objs []kruntime.Object
	for i := range 5 {
		b := run(fmt.Sprintf("ok-%d", i), PhaseSucceeded, now.Add(time.Duration(i)*time.Hour))
		b.Object["status"].(map[string]any)["point"] = map[string]any{"id": fmt.Sprintf("p-%d", i)}
		objs = append(objs, b)
	}
	drill := func(name, point, phase string) *unstructured.Unstructured {
		d := object(g, "Restore", "shop", name, map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"},
			"recoveryPointRef": map[string]any{"id": point}})
		d.SetLabels(map[string]string{api.Key("scheduled"): "change-test"})
		d.Object["status"] = map[string]any{"phase": phase}
		return d
	}
	objs = append(objs, drill("ok-0", "p-0", api.Running), drill("ok-1", "p-1", api.Succeeded))
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, objs...)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: time.Now}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	names := func() string {
		list, _ := platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
		var out []string
		for _, b := range list.Items {
			out = append(out, b.GetName())
		}
		return fmt.Sprint(out)
	}
	if got := names(); got != "[ok-0 ok-2 ok-3 ok-4]" {
		t.Fatalf("kept %s: the Backup whose point a change test's running restore test names stays, a finished restore test pins nothing", got)
	}
	d, _ := platform.Resource(Restores).Namespace("shop").Get(t.Context(), "ok-0", metav1.GetOptions{})
	d.Object["status"] = map[string]any{"phase": api.Failed}
	if _, err := platform.Resource(Restores).Namespace("shop").UpdateStatus(t.Context(), d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := names(); got != "[ok-2 ok-3 ok-4]" {
		t.Fatalf("kept %s: once the restore test finished, the Backup is pruned like any other", got)
	}
}

// A finished run's journal records (its frozen catalog and its step approvals) and its steps' plans end with the run:
// nothing releases or reads them again, and a kept run (History, a person's restore tests) must not keep them in the
// cluster's store. A running run keeps everything.
func TestAFinishedRunsRecordsAndPlansEndWithIt(t *testing.T) {
	done := run("orders-done", PhaseSucceeded, time.Now())
	live := run("orders-live", PhaseRunning, time.Now())
	drill := object(g, "Restore", "shop", "orders-drill", map[string]any{"mode": "drill"})
	drill.Object["status"] = map[string]any{"phase": api.Failed}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{Backups: "BackupList", Restores: "RestoreList"}, done, live, drill)
	label := func(u *unstructured.Unstructured) map[string]string {
		return map[string]string{api.Key("run"): string(u.GetUID())}
	}
	secret := func(name string, u *unstructured.Unstructured) *core.Secret {
		return &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "yoink-journal", Name: name, Labels: label(u)}}
	}
	plan := func(name string, u *unstructured.Unstructured) *core.ConfigMap {
		return &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, Labels: label(u)}}
	}
	kube := fake.NewClientset(
		secret("done-catalog", done), secret("done-c1-a1-approval", done), secret("done-c2-a1-approval", done),
		secret("live-catalog", live), secret("live-c1-a1-approval", live),
		secret("drill-r1-approval", drill),
		plan("done-c1-a1", done), plan("done-c2-a1", done), plan(sealJobName(done), done),
		plan("live-c1-a1", live), plan("drill-r1", drill),
		&core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "the-apps-own"}},
	)
	r := &Runner{Kube: coordinatorAPI.Kube(kube), Platform: coordinatorAPI.Dynamic(platform), Journal: "yoink-journal"}
	if err := r.CollectJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	secrets, _ := kube.CoreV1().Secrets("yoink-journal").List(t.Context(), metav1.ListOptions{})
	var names []string
	for _, s := range secrets.Items {
		names = append(names, s.Name)
	}
	if fmt.Sprint(names) != "[live-c1-a1-approval live-catalog]" {
		t.Fatalf("journal keeps %v", names)
	}
	configMaps, _ := kube.CoreV1().ConfigMaps("shop").List(t.Context(), metav1.ListOptions{})
	names = nil
	for _, m := range configMaps.Items {
		names = append(names, m.Name)
	}
	if fmt.Sprint(names) != "[live-c1-a1 the-apps-own]" {
		t.Fatalf("namespace keeps %v", names)
	}
}

// The approvals tell the collection which plans a finished run left: a plan that cannot be removed keeps its
// approval, so a later pass removes both.
func TestAPlanThatStaysKeepsItsApproval(t *testing.T) {
	done := run("orders-done", PhaseFailed, time.Now())
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{Backups: "BackupList", Restores: "RestoreList"}, done)
	label := map[string]string{api.Key("run"): string(done.GetUID())}
	kube := fake.NewClientset(
		&core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "yoink-journal", Name: "done-c1-a1-approval", Labels: label}},
		&core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "done-c1-a1", Labels: label}},
	)
	fail := true
	kube.PrependReactor("delete", "configmaps", func(kt.Action) (bool, kruntime.Object, error) {
		if fail {
			return true, nil, apierrors.NewServiceUnavailable("the API server is busy")
		}
		return false, nil, nil
	})
	r := &Runner{Kube: coordinatorAPI.Kube(kube), Platform: coordinatorAPI.Dynamic(platform), Journal: "yoink-journal"}
	if err := r.CollectJournal(t.Context()); err == nil {
		t.Fatal("a plan that could not be removed is an error of the pass")
	}
	if _, err := kube.CoreV1().Secrets("yoink-journal").Get(t.Context(), "done-c1-a1-approval", metav1.GetOptions{}); err != nil {
		t.Fatalf("the approval of a plan that stayed is gone: %v", err)
	}
	fail = false
	if err := r.CollectJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.CoreV1().ConfigMaps("shop").Get(t.Context(), "done-c1-a1", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the plan stays: %v", err)
	}
	if _, err := kube.CoreV1().Secrets("yoink-journal").Get(t.Context(), "done-c1-a1-approval", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the approval stays: %v", err)
	}
}
