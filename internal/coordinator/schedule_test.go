package coordinator

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	dynfake "k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
)

func registered(name, tier, state string) *unstructured.Unstructured {
	ds := object(g, "DataSet", "shop", name, map[string]any{"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "postgres"}})
	ds.Object["status"] = map[string]any{"enrollment": map[string]any{"state": state, "tier": tier}}
	ds.SetUID(types.UID("ds-" + name))
	return ds
}

// ownedByDataSet reports whether a run is its DataSet's child, as Argo CD's resource tree shows it.
func ownedByDataSet(o *unstructured.Unstructured, dataSet string) bool {
	refs := o.GetOwnerReferences()
	return len(refs) == 1 && refs[0].Kind == "DataSet" && refs[0].APIVersion == g && refs[0].Name == dataSet &&
		refs[0].UID == types.UID("ds-"+dataSet) && refs[0].Controller != nil && *refs[0].Controller
}

func TestSchedulerCreatesOneBackupPerSlotAndNeverOverlapsRuns(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	legacy := object(g, "DataSet", "shop", "legacy", map[string]any{})
	legacy.Object["status"] = map[string]any{"enrollment": map[string]any{"state": "Registered", "tier": "t1"}}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, registered("orders", "t1", "Registered"), registered("held", "t1", "Held"), registered("untiered", "t9", "Registered"), legacy)
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	list := func() []unstructured.Unstructured {
		l, err := platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return l.Items
	}
	for range 2 {
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	runs := list()
	if len(runs) != 1 || runs[0].GetName() != "orders-20261127t1200z" {
		t.Fatalf("want exactly the 12:00 slot of the registered DataSet, got %d runs", len(runs))
	}
	now = now.Add(6 * time.Hour) // next slot while the first run still runs
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(list()) != 1 {
		t.Fatal("a new run must not start while the DataSet's previous run is unfinished")
	}
	first := runs[0]
	first.Object["status"] = map[string]any{"phase": PhaseSucceeded}
	if _, err := platform.Resource(Backups).Namespace("shop").UpdateStatus(t.Context(), &first, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(list()) != 2 {
		t.Fatal("the next slot must run once the previous run ended")
	}
}

// An External DataSet's points are someone else's: the scheduler starts no Backup and no restore test for it, and
// records no next run, while a Sealed one beside it runs as ever.
func TestTheSchedulerNeverCapturesAnExternalDataSet(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h", "restoreTests": []any{map[string]any{"every": "24h", "select": []any{"latest"}}}})
	external := registered("orders-snapshots", "t1", "Registered")
	if err := unstructured.SetNestedField(external.Object, "External", "spec", "points"); err != nil {
		t.Fatal(err)
	}
	sealed := registered("orders", "t1", "Registered")
	if err := unstructured.SetNestedField(sealed.Object, "Sealed", "spec", "points"); err != nil {
		t.Fatal(err)
	}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, external, sealed)
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	runs, err := platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs.Items) != 1 || runs.Items[0].GetName() != "orders-20261127t1200z" {
		t.Fatalf("want only the sealed DataSet's run, got %d runs", len(runs.Items))
	}
	tests, err := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tests.Items) != 0 {
		t.Fatalf("an External DataSet got %d restore tests", len(tests.Items))
	}
	got, err := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-snapshots", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if next, found, _ := unstructured.NestedMap(got.Object, "status", "nextBackup"); found {
		t.Fatalf("an External DataSet has a next backup: %v", next)
	}
}

func TestCadences(t *testing.T) {
	for in, want := range map[string]time.Duration{"30m": 30 * time.Minute, "6h": 6 * time.Hour, "1d": 24 * time.Hour} {
		if got, err := api.ParseCadence(in); err != nil || got != want {
			t.Fatal(in, got, err)
		}
	}
	for _, bad := range []string{"", "h", "0h", "5s", "-1d", "999999999999d", "367d"} {
		if _, err := api.ParseCadence(bad); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestAFailedPruneDoesNotStopScheduling(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	var objs []kruntime.Object
	objs = append(objs, tier, registered("orders", "t1", "Registered"))
	for i := range 5 {
		objs = append(objs, run(fmt.Sprintf("old-%d", i), PhaseSucceeded, time.Now().Add(-time.Duration(i+1)*24*time.Hour)))
	}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, objs...)
	platform.PrependReactor("delete", "backups", func(kt.Action) (bool, kruntime.Object, error) {
		return true, nil, errors.New("admission webhook unavailable")
	})
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: time.Now}
	if err := s.Pass(t.Context()); err == nil {
		t.Fatal("the failed prune must be reported")
	}
	list, _ := platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if len(list.Items) != 6 {
		t.Fatalf("the current slot must still be scheduled, found %d Backups", len(list.Items))
	}
}

func TestTheSchedulerDrillsTheNewestPointOnTheTiersCadence(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h", "restoreTests": []any{map[string]any{"every": "168h", "select": []any{"latest"}, "copies": "onlineOnly"}}})
	older := run("orders-old", PhaseSucceeded, time.Now().Add(-12*time.Hour))
	older.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "sha256:" + strings.Repeat("1", 64), "run": "a"}}
	newer := run("orders-new", PhaseSucceeded, time.Now().Add(-1*time.Hour))
	newer.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "sha256:" + strings.Repeat("2", 64), "run": "b"}}
	other := older.DeepCopy()
	other.SetNamespace("other")
	other.SetCreationTimestamp(metav1.Now())
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, registered("orders", "t1", "Registered"), older, newer, other)
	now := time.Date(2026, 11, 27, 13, 0, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	for range 2 {
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if len(list.Items) != 1 {
		t.Fatalf("want one restore test per slot, got %d", len(list.Items))
	}
	var spec restoreSpec
	_ = api.Decode(list.Items[0].Object, &spec, "spec")
	if spec.Mode != api.ModeDrill || spec.DataSetRef.Name != "orders" || spec.RecoveryPointRef.ID != "sha256:"+strings.Repeat("2", 64) || list.Items[0].GetLabels()[api.Key("scheduled")] != "restore-test" {
		t.Fatalf("the restore test must restore the newest point: %+v", list.Items[0].Object)
	}
}

// schedule is the part of a DataSet's status the scheduler writes.
func schedule(t *testing.T, platform *dynfake.FakeDynamicClient, name string) api.ScheduleStatus {
	t.Helper()
	ds, err := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var st api.ScheduleStatus
	if err := api.Decode(ds.Object, &st, "status"); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestTheSchedulerRecordsTheNextBackupAndRestoreTestWithTheirTierRule(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h", "restoreTests": []any{
		map[string]any{"every": "168h", "select": []any{"median"}},
		map[string]any{"every": "24h", "select": []any{"latest"}},
	}})
	sealed := run("orders-old", PhaseSucceeded, time.Now().Add(-1*time.Hour))
	sealed.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "sha256:" + strings.Repeat("2", 64), "run": "b"}}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, registered("orders", "t1", "Registered"), registered("held", "t1", "Held"), sealed)
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	st := schedule(t, platform, "orders")
	if st.NextBackup == nil || !st.NextBackup.At.Time.Equal(time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)) || st.NextBackup.Tier != "t1" || st.NextBackup.Every != "6h" {
		t.Fatalf("the next backup is the next 6h slot of tier t1: %+v", st.NextBackup)
	}
	want := api.NextRun{At: metav1.NewTime(time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)), Tier: "t1", Every: "24h", Rule: 2, Select: "latest"}
	if st.NextRestoreTest == nil || !st.NextRestoreTest.At.Time.Equal(want.At.Time) || st.NextRestoreTest.Rule != 2 || st.NextRestoreTest.Select != "latest" || st.NextRestoreTest.Every != "24h" {
		t.Fatalf("the next restore test is rule 2's next slot (the other rule selects what this build cannot run): %+v", st.NextRestoreTest)
	}
	if held := schedule(t, platform, "held"); held.NextBackup != nil || held.NextRestoreTest != nil {
		t.Fatalf("a data set the scheduler does not serve has no next run: %+v", held)
	}
}

func TestTheSchedulerForgetsTheNextRunOfADataSetItNoLongerServes(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	ds := registered("orders", "t1", "Registered")
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, ds)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: time.Now}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	live, _ := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
	_ = unstructured.SetNestedField(live.Object, "Held", "status", "enrollment", "state")
	if _, err := platform.Resource(BoundSets).Namespace("shop").UpdateStatus(t.Context(), live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st := schedule(t, platform, "orders"); st.NextBackup != nil {
		t.Fatalf("a held data set has no next backup: %+v", st.NextBackup)
	}
	if state, _, _ := unstructured.NestedString(statusOf(t, platform, "orders"), "enrollment", "state"); state != "Held" {
		t.Fatal("the scheduler must keep what the enrollment wrote")
	}
}

func statusOf(t *testing.T, platform *dynfake.FakeDynamicClient, name string) map[string]any {
	t.Helper()
	ds, _ := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
	st, _, _ := unstructured.NestedMap(ds.Object, "status")
	return st
}

func TestASlotBlockedByAnUnfinishedRunWaitsAndIsRecordedSkippedWhenItPasses(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, registered("orders", "t1", "Registered"))
	events := record.NewFakeRecorder(16)
	now := time.Date(2026, 11, 27, 13, 0, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Events: events}
	pass := func() {
		t.Helper()
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	pass() // the 12:00 run starts and keeps running
	if st := schedule(t, platform, "orders"); st.WaitingSlot != nil || st.SkippedSlot != nil {
		t.Fatalf("a slot whose own run runs waits for nothing: %+v", st)
	}
	now = time.Date(2026, 11, 27, 18, 5, 0, 0, time.UTC)
	pass()
	pass() // a second pass in the same slot reports nothing new
	st := schedule(t, platform, "orders")
	if st.WaitingSlot == nil || !st.WaitingSlot.Slot.Time.Equal(time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)) || st.WaitingSlot.BlockedBy != "orders-20261127t1200z" {
		t.Fatalf("the 18:00 slot waits for the 12:00 run: %+v", st.WaitingSlot)
	}
	now = time.Date(2026, 11, 28, 0, 5, 0, 0, time.UTC)
	pass()
	st = schedule(t, platform, "orders")
	if st.SkippedSlot == nil || !st.SkippedSlot.Slot.Time.Equal(time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)) || st.SkippedSlot.BlockedBy != "orders-20261127t1200z" {
		t.Fatalf("the 18:00 slot passed without its backup: %+v", st.SkippedSlot)
	}
	if st.WaitingSlot == nil || !st.WaitingSlot.Slot.Time.Equal(time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("the 00:00 slot waits now: %+v", st.WaitingSlot)
	}
	close(events.Events)
	var got []string
	for e := range events.Events {
		got = append(got, e)
	}
	if len(got) != 3 || !strings.HasPrefix(got[0], "Normal BackupSlotWaiting") || !strings.Contains(got[0], "orders-20261127t1200z") ||
		!strings.HasPrefix(got[1], "Warning BackupSlotSkipped") || !strings.Contains(got[1], "2026-11-27T18:00:00Z") || !strings.Contains(got[1], "orders-20261127t1200z") ||
		!strings.HasPrefix(got[2], "Normal BackupSlotWaiting") {
		t.Fatalf("want one Event per waiting and per skipped slot, naming the blocking run: %q", got)
	}
}

func TestASlotWhoseRunStartsLateIsNotSkipped(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 0, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	_ = s.Pass(t.Context())
	now = time.Date(2026, 11, 27, 18, 5, 0, 0, time.UTC)
	_ = s.Pass(t.Context())
	first, _ := platform.Resource(Backups).Namespace("shop").Get(t.Context(), "orders-20261127t1200z", metav1.GetOptions{})
	first.Object["status"] = map[string]any{"phase": PhaseSucceeded}
	if _, err := platform.Resource(Backups).Namespace("shop").UpdateStatus(t.Context(), first, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	now = time.Date(2026, 11, 27, 19, 0, 0, 0, time.UTC)
	_ = s.Pass(t.Context()) // the 18:00 run starts late
	if st := schedule(t, platform, "orders"); st.WaitingSlot != nil {
		t.Fatalf("a slot whose run started waits no longer: %+v", st.WaitingSlot)
	}
	now = time.Date(2026, 11, 28, 0, 5, 0, 0, time.UTC)
	_ = s.Pass(t.Context())
	if st := schedule(t, platform, "orders"); st.SkippedSlot != nil {
		t.Fatalf("a slot that got its run late was not skipped: %+v", st.SkippedSlot)
	}
}

func TestAnUnchangedScheduleIsNotWrittenAgain(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 0, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	for range 3 {
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	patches := 0
	for _, a := range platform.Actions() {
		if a.GetVerb() == "patch" && a.GetResource().Resource == "datasets" {
			patches++
		}
	}
	if patches != 1 {
		t.Fatalf("the schedule is written once while it stays the same, not %d times", patches)
	}
}

func TestAScheduledRunRecordsTheTierRuleThatStartedIt(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h", "restoreTests": []any{
		map[string]any{"every": "168h", "select": []any{"median"}},
		map[string]any{"every": "24h", "select": []any{"latest"}},
	}})
	sealed := run("orders-old", PhaseSucceeded, time.Now().Add(-1*time.Hour))
	sealed.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "sha256:" + strings.Repeat("2", 64), "run": "b"}}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, registered("orders", "t1", "Registered"), sealed)
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, err := platform.Resource(Backups).Namespace("shop").Get(t.Context(), "orders-20261127t1200z", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var backup struct {
		Schedule api.RunSchedule `json:"schedule"`
	}
	_ = api.Decode(b.Object, &backup, "spec")
	if !backup.Schedule.Slot.Time.Equal(time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)) || backup.Schedule.Tier != "t1" || backup.Schedule.Every != "6h" || backup.Schedule.Rule != 0 {
		t.Fatalf("a scheduled Backup records its tier's slot: %+v", backup.Schedule)
	}
	if !ownedByDataSet(b, "orders") {
		t.Fatalf("a scheduled Backup is its DataSet's child: %+v", b.GetOwnerReferences())
	}
	list, _ := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if len(list.Items) != 1 {
		t.Fatalf("want the latest rule's restore test, got %d", len(list.Items))
	}
	var drill struct {
		Schedule api.RunSchedule `json:"schedule"`
	}
	_ = api.Decode(list.Items[0].Object, &drill, "spec")
	if !drill.Schedule.Slot.Time.Equal(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)) || drill.Schedule.Tier != "t1" || drill.Schedule.Rule != 2 ||
		drill.Schedule.Every != "24h" || drill.Schedule.Select != "latest" {
		t.Fatalf("a scheduled restore test records its tier rule: %+v", drill.Schedule)
	}
	if !ownedByDataSet(&list.Items[0], "orders") {
		t.Fatalf("a scheduled restore test is its DataSet's child: %+v", list.Items[0].GetOwnerReferences())
	}
}

// A restore test the admission refuses (its reviewer, a policy) is that DataSet's problem, not the pass's: the scheduler
// records the refusal on the DataSet with its class and the reviewer's message, reports it as a Warning and a series of
// yoink_restore_test_refused, and goes on, so every other DataSet's Backups run and the pass completes. Once the cluster
// admits the test again, the refusal and its series go.
func TestARefusedRestoreTestIsTheDataSetsAndThePassCompletes(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h", "restoreTests": []any{map[string]any{"every": "24h", "select": []any{"latest"}}}})
	sealed := run("orders-old", PhaseSucceeded, time.Now().Add(-1*time.Hour))
	sealed.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "sha256:" + strings.Repeat("2", 64), "run": "b"}}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, registered("orders", "t1", "Registered"), registered("cart", "t1", "Registered"), sealed)
	refuse := true
	const message = `admission webhook "bind-restore.example.org" denied the request: Restore requires a current, unambiguous DataSet`
	platform.PrependReactor("create", "restores", func(kt.Action) (bool, kruntime.Object, error) {
		if !refuse {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: g, Resource: "restores"}, "orders-test-latest", errors.New(message))
	})
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	events := record.NewFakeRecorder(10)
	refused := (&metrics.Registry{}).New("yoink_restore_test_refused", "gauge", "")
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Events: events, Refused: refused}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatalf("a refused restore test must not fail the pass: %v", err)
	}
	for _, name := range []string{"orders-20261127t1200z", "cart-20261127t1200z"} {
		if _, err := platform.Resource(Backups).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{}); err != nil {
			t.Fatalf("every DataSet's Backup still runs: %v", err)
		}
	}
	got := schedule(t, platform, "orders").RefusedRestoreTest
	if got == nil || got.Class != failure.AdmissionRefused || !strings.Contains(got.Message, "unambiguous DataSet") || got.Rule != 1 ||
		!got.Slot.Time.Equal(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("the refusal is recorded on the DataSet with its class and message: %+v", got)
	}
	if v, ok := refused.Value(map[string]string{"namespace": "shop", "data_set": "orders"}); !ok || v != 1 {
		t.Fatal("the refusal is served for its alert")
	}
	select {
	case e := <-events.Events:
		if !strings.Contains(e, "Warning RestoreTestRefused") {
			t.Fatalf("the refusal is a Warning on the DataSet: %s", e)
		}
	default:
		t.Fatal("the refusal is reported as an Event")
	}
	refuse = false
	now = now.Add(time.Minute)
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := schedule(t, platform, "orders").RefusedRestoreTest; got != nil {
		t.Fatalf("an admitted test clears the refusal: %+v", got)
	}
	if _, ok := refused.Value(map[string]string{"namespace": "shop", "data_set": "orders"}); ok {
		t.Fatal("an admitted test drops the refusal's series")
	}
}

// A long refusal is cut to what the status keeps on a character's boundary, so the message the status holds is the one
// the next pass makes again and the unchanged refusal is not written, nor reported, twice.
func TestALongRefusalIsCutOnACharacterBoundary(t *testing.T) {
	long := strings.Repeat("a", maxRefusal-1) + "é and more"
	got := refusalMessage(errors.New(long))
	if !utf8.ValidString(got) || got != strings.Repeat("a", maxRefusal-1) {
		t.Fatalf("cut within a character: %q", got[len(got)-4:])
	}
}

// A tier's externalPoints.restoreTests schedule restore tests of the newest listed point of an External DataSet whose
// store is registered with that tier. A store without a tier, one opted out on purpose, gets none: its points are
// observed only. A tier's own restoreTests never apply to external points.
func TestATiersExternalRulesDrillTheNewestListedPointOfARegisteredStore(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h", "restoreTests": []any{map[string]any{"every": "24h", "select": []any{"latest"}}},
		"externalPoints": map[string]any{"restoreTests": []any{map[string]any{"every": "7d", "select": []any{"latest"}}}}})
	plain := object(g, "BackupTier", "", "t2", map[string]any{"captureEvery": "6h", "restoreTests": []any{map[string]any{"every": "24h", "select": []any{"latest"}}}})
	external := func(store, newest string) *unstructured.Unstructured {
		ds := object(g, "DataSet", "shop", store+"-snapshots", map[string]any{"points": "External",
			"subjectRef":   map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": store},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "snapshots"}})
		ds.SetLabels(map[string]string{LabelExternalPolicy: "database-snapshots"})
		if newest != "" {
			_ = unstructured.SetNestedField(ds.Object, newest, "status", "external", "newestPoint")
		}
		return ds
	}
	sealed := func(store, tier, state string) *unstructured.Unstructured {
		ds := registered(store, tier, state)
		_ = unstructured.SetNestedMap(ds.Object, map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": store}, "spec", "subjectRef")
		return ds
	}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, plain,
		sealed("orders", "t1", "Registered"), external("orders", "snap-2"),
		external("metrics", "snap-5"),                                  // its store has no Sealed DataSet: opted out
		sealed("carts", "t1", "Disabled"), external("carts", "snap-6"), // its store is not registered
		sealed("users", "t2", "Registered"), external("users", "snap-7"), // its tier names no rule for external points
		sealed("stock", "t1", "Registered"), external("stock", ""), // no point listed yet
	)
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	for range 2 {
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	tests, err := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var drills []string
	for _, r := range tests.Items {
		set, _, _ := unstructured.NestedString(r.Object, "spec", "dataSetRef", "name")
		point, _, _ := unstructured.NestedString(r.Object, "spec", "recoveryPointRef", "id")
		every, _, _ := unstructured.NestedString(r.Object, "spec", "schedule", "every")
		if strings.HasSuffix(set, "-snapshots") {
			drills = append(drills, set+"="+point+"@"+every)
		}
	}
	if strings.Join(drills, " ") != "orders-snapshots=snap-2@7d" {
		t.Fatalf("restore tests of external points: %v", drills)
	}
	if next := schedule(t, platform, "orders-snapshots"); next.NextRestoreTest == nil || next.NextRestoreTest.Every != "7d" || next.NextBackup != nil {
		t.Fatalf("the next runs of an External DataSet: %+v", next)
	}
	if next := schedule(t, platform, "metrics-snapshots"); next.NextRestoreTest != nil {
		t.Fatalf("an observed-only data set has a next restore test: %+v", next.NextRestoreTest)
	}
}

// A scheduled restore test of an external point that left a copy at the points' maker is never pruned: it is the only
// record of that copy.
func TestADrillThatLeftACopyIsNotPruned(t *testing.T) {
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	var objs []kruntime.Object
	for i := range History + 3 {
		r := object(g, "Restore", "shop", fmt.Sprintf("old-%d", i), map[string]any{"mode": api.ModeDrill, "dataSetRef": map[string]any{"name": "orders-snapshots"}})
		r.SetLabels(map[string]string{api.Key("scheduled"): "restore-test"})
		r.SetCreationTimestamp(metav1.NewTime(now.Add(-time.Duration(i+1) * 24 * time.Hour)))
		status := map[string]any{"phase": api.Failed}
		if i == History+2 {
			status["external"] = map[string]any{"unreleased": "a copy named yoink-copy-0a1b2c3d4e5f may exist"}
		}
		r.Object["status"] = status
		objs = append(objs, r)
	}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, objs...)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	left, err := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range left.Items {
		names = append(names, r.GetName())
	}
	if len(names) != History+1 || !slices.Contains(names, fmt.Sprintf("old-%d", History+2)) || slices.Contains(names, fmt.Sprintf("old-%d", History+1)) {
		t.Fatalf("kept %v", names)
	}
}

// When two rules' next slots fall together, the next restore test is the more frequent rule's: the cadence the
// DataSet's status names is the one its restore tests are expected at, whichever rule the tier lists first.
func TestTheNextRestoreTestOfRulesDueTogetherIsTheMoreFrequentRules(t *testing.T) {
	// Monday 7 December 2026 starts a day's slot and a week's
	now := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
	rules := []tierTest{{Every: "7d", Select: []string{"latest"}}, {Every: "1d", Select: []string{"latest"}}}
	next := nextTest(now, "t1", rules, "sha256:aa")
	if next == nil || !next.At.Time.Equal(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) || next.Every != "1d" || next.Rule != 2 {
		t.Fatalf("the next restore test: %+v", next)
	}
}

// Slots are counted from midnight UTC, and a week's slot starts on a Monday, as the scheduler has always placed them.
func TestADaysSlotStartsAtMidnightAndAWeeksOnAMonday(t *testing.T) {
	now := time.Date(2026, 12, 3, 13, 47, 0, 0, time.UTC) // a Thursday
	for every, want := range map[time.Duration]time.Time{
		6 * time.Hour:      time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		24 * time.Hour:     time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
		7 * 24 * time.Hour: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
	} {
		if got := Slot(now, every); !got.Equal(want) || (every == 7*24*time.Hour && got.Weekday() != time.Monday) {
			t.Errorf("the slot of %s is %s, want %s", every, got, want)
		}
	}
}

// An External DataSet whose store no Sealed DataSet registers takes its tier from the tier its enrollment read off the
// store (the annotation yoink-backup.org/external-tier), and its points are tested on that tier's rules for external
// points. A Sealed registration's tier always wins, an absent tier leaves the points observed only, a tier that does
// not exist is a condition and a series and no test, and the schedule follows the tier when it changes.
func TestAnExternalDataSetOfAnUnregisteredStoreIsTestedOnTheTierItsStoreNames(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h",
		"externalPoints": map[string]any{"restoreTests": []any{map[string]any{"every": "7d", "select": []any{"latest"}}}}})
	plain := object(g, "BackupTier", "", "t2", map[string]any{"captureEvery": "6h"})
	external := func(store, tier string) *unstructured.Unstructured {
		ds := object(g, "DataSet", "shop", store+"-snapshots", map[string]any{"points": "External",
			"subjectRef":   map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": store},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "snapshots"}})
		ds.SetLabels(map[string]string{LabelExternalPolicy: "database-snapshots"})
		if tier != "" {
			ds.SetAnnotations(map[string]string{AnnotationExternalTier: tier})
		}
		_ = unstructured.SetNestedField(ds.Object, "snap-"+store, "status", "external", "newestPoint")
		return ds
	}
	sealed := registered("users", "t2", "Registered")
	_ = unstructured.SetNestedMap(sealed.Object, map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "users"}, "spec", "subjectRef")
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, plain,
		external("orders", "t1"),        // its store names t1
		external("metrics", ""),         // its store names no tier
		sealed, external("users", "t1"), // registered with t2, which wins
		external("carts", "t9"), // a tier that does not exist
	)
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	unknown := (&metrics.Registry{}).New("yoink_external_tier_unknown", "gauge", "")
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, UnknownTier: unknown}
	pass := func() string {
		t.Helper()
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		tests, err := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var drills []string
		for _, r := range tests.Items {
			set, _, _ := unstructured.NestedString(r.Object, "spec", "dataSetRef", "name")
			tier, _, _ := unstructured.NestedString(r.Object, "spec", "schedule", "tier")
			drills = append(drills, set+"@"+tier)
		}
		slices.Sort(drills)
		return strings.Join(drills, " ")
	}
	if got := pass(); got != "orders-snapshots@t1" {
		t.Fatalf("restore tests: %s", got)
	}
	if next := schedule(t, platform, "orders-snapshots"); next.NextRestoreTest == nil || next.NextRestoreTest.Tier != "t1" {
		t.Fatalf("the next restore test: %+v", next.NextRestoreTest)
	}
	for _, name := range []string{"metrics-snapshots", "users-snapshots", "carts-snapshots"} {
		if next := schedule(t, platform, name); next.NextRestoreTest != nil {
			t.Fatalf("%s has a next restore test: %+v", name, next.NextRestoreTest)
		}
	}
	condition := func(name string) map[string]any {
		ds, _ := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
		conditions, _, _ := unstructured.NestedSlice(ds.Object, "status", "conditions")
		for _, c := range conditions {
			if m := c.(map[string]any); m["type"] == ConditionTierKnown {
				return m
			}
		}
		return nil
	}
	if c := condition("carts-snapshots"); c == nil || c["status"] != "False" || c["reason"] != "UnknownTier" || !strings.Contains(c["message"].(string), "t9") {
		t.Fatalf("the condition of an unknown tier: %v", c)
	}
	if v, ok := unknown.Value(map[string]string{"namespace": "shop", "data_set": "carts-snapshots"}); !ok || v != 1 {
		t.Fatalf("the series of an unknown tier: %v %v", v, ok)
	}
	if c := condition("orders-snapshots"); c != nil {
		t.Fatalf("a data set whose tier always existed carries %v", c)
	}
	// the store names a tier that exists now: the condition clears, the series goes and its points are tested
	ds, _ := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "carts-snapshots", metav1.GetOptions{})
	ds.SetAnnotations(map[string]string{AnnotationExternalTier: "t1"})
	if _, err := platform.Resource(BoundSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := pass(); got != "carts-snapshots@t1 orders-snapshots@t1" {
		t.Fatalf("restore tests: %s", got)
	}
	if c := condition("carts-snapshots"); c == nil || c["status"] != "True" {
		t.Fatalf("the condition once the tier exists: %v", c)
	}
	if _, ok := unknown.Value(map[string]string{"namespace": "shop", "data_set": "carts-snapshots"}); ok {
		t.Fatal("the series of an unknown tier stayed")
	}
	// the store names no tier any more: no next restore test
	ds, _ = platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-snapshots", metav1.GetOptions{})
	ds.SetAnnotations(nil)
	if _, err := platform.Resource(BoundSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass()
	if next := schedule(t, platform, "orders-snapshots"); next.NextRestoreTest != nil {
		t.Fatalf("a data set whose store names no tier any more: %+v", next.NextRestoreTest)
	}
}

// A namespace labelled LabelHold is held, such as while a restore's writers wait for their stores: the scheduler starts
// no Backup and no restore test of its DataSets, whose Pods the hold would refuse, and the DataSet says why; once the
// label is gone, the slot's Backup starts.
func TestTheSchedulerStartsNothingInAHeldNamespace(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h", "restoreTests": []any{map[string]any{"every": "6h", "select": []any{"latest"}}}})
	shop := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
		"name": "shop", "labels": map[string]any{LabelHold: "true"}, "annotations": map[string]any{LabelHold: "a restore's data step has not restored the stores yet"},
	}}}
	done := object(g, "Backup", "shop", "orders-20261127t0600z", map[string]any{"dataSetRef": map[string]any{"name": "orders"}})
	done.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"digest": "sha256:aa"}}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList", Namespaces: "NamespaceList",
	}, tier, registered("orders", "t1", "Registered"), shop, done)
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	count := func(gvr schema.GroupVersionResource) int {
		l, err := platform.Resource(gvr).Namespace("shop").List(t.Context(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return len(l.Items)
	}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if count(Backups) != 1 || count(Restores) != 0 {
		t.Fatalf("a held namespace got %d Backups and %d restore tests", count(Backups)-1, count(Restores))
	}
	ds, err := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var status api.ScheduleStatus
	if err := api.Decode(ds.Object, &status, "status"); err != nil {
		t.Fatal(err)
	}
	if r := status.RefusedBackup; r == nil || r.Class != failure.NamespaceHeld || !strings.Contains(r.Message, "has not restored the stores yet") {
		t.Fatalf("the DataSet must say that its namespace is held: %+v", r)
	}
	delete(shop.Object["metadata"].(map[string]any), "labels")
	if _, err := platform.Resource(Namespaces).Update(t.Context(), shop, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if count(Backups) != 2 {
		t.Fatal("once the hold is gone, the slot's Backup starts")
	}
}

func TestLongDataSetNamesGetDistinctScheduledRuns(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	prefix := strings.Repeat(strings.Repeat("a", 59)+".", 4)
	const suffix = "-20261127t1200z"
	boundary := prefix[:253-len(suffix)]
	names := []string{prefix + "east", prefix + "west", boundary}
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h",
		"restoreTests": []any{map[string]any{"every": "6h", "select": []any{"latest"}}}})
	objs := []kruntime.Object{tier}
	for i, name := range names {
		sealed := object(g, "Backup", "shop", fmt.Sprintf("previous-%d", i), map[string]any{"dataSetRef": map[string]any{"name": name}})
		sealed.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "sha256:" + strings.Repeat("2", 64)}}
		objs = append(objs, registered(name, "t1", "Registered"), sealed)
	}
	// Also exercise an upgrade with both legacy slot objects already completed. Their original
	// names are exactly the names another, shorter data set would ordinarily use.
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%t", upgrade), func(t *testing.T) {
			objects := slices.Clone(objs)
			if upgrade {
				for _, kind := range []string{"Backup", "Restore"} {
					old := object(g, kind, "shop", boundary+suffix, map[string]any{"dataSetRef": map[string]any{"name": names[0]}})
					old.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(registered(names[0], "t1", "Registered"), BoundSets.GroupVersion().WithKind("DataSet"))})
					old.Object["status"] = map[string]any{"phase": PhaseSucceeded}
					objects = append(objects, old)
				}
			}
			platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
				Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
			}, objects...)
			s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
			for range 2 {
				if err := s.Pass(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			for _, resource := range []schema.GroupVersionResource{Backups, Restores} {
				list, err := platform.Resource(resource).Namespace("shop").List(t.Context(), metav1.ListOptions{})
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range names {
					count := 0
					for i := range list.Items {
						if ownedByDataSet(&list.Items[i], name) {
							if problems := validation.IsDNS1123Subdomain(list.Items[i].GetName()); len(problems) != 0 {
								t.Fatalf("invalid run name %q: %v", list.Items[i].GetName(), problems)
							}
							count++
						}
					}
					if count != 1 {
						t.Errorf("got %d scheduled %s for %s, want 1", count, resource.Resource, name)
					}
				}
			}
		})
	}
}

func TestOnlyAnUpdatedInputGetsOneFreshScheduledCapture(t *testing.T) {
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, registered("orders", "t1", "Registered"), registered("other", "t1", "Registered"))
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	pass := func(want int) []unstructured.Unstructured {
		t.Helper()
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		l, err := platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
		if err != nil || len(l.Items) != want {
			t.Fatalf("want %d backups, got %d: %v", want, len(l.Items), err)
		}
		return l.Items
	}
	fail := func(b unstructured.Unstructured, reason string) {
		b.Object["status"] = map[string]any{"phase": PhaseFailed, "reason": reason, "finishedAt": now.Format(time.RFC3339)}
		if _, err := platform.Resource(Backups).Namespace("shop").UpdateStatus(t.Context(), &b, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range pass(2) {
		if b.GetName() == "orders-20261127t1200z" {
			fail(b, "CaptureInputUpdated")
		} else {
			fail(b, "PlatformError")
		}
	}
	pass(2)
	now = now.Add(time.Minute)
	s.CaptureRefused = func(string, string) string { return "quota" }
	pass(2)
	s.CaptureRefused = nil
	found := false
	for _, b := range pass(3) {
		if b.GetName() == "orders-20261127t1200z-retry" {
			found = true
			slot, _, _ := unstructured.NestedString(b.Object, "spec", "schedule", "slot")
			if slot != "2026-11-27T12:00:00Z" {
				t.Fatal(slot)
			}
			fail(b, "CaptureInputUpdated")
		}
	}
	if !found {
		t.Fatal("missing retry of orders")
	}
	now = now.Add(time.Minute)
	pass(3)
	now = now.Add(6 * time.Hour)
	pass(5)
}

func TestDisablingPeriodicRunsClearsSchedulesAndPreservesEnrollment(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h",
		"externalPoints": map[string]any{"restoreTests": []any{map[string]any{"every": "7d", "select": []any{"latest"}}}}})
	store := map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}
	sealed := registered("orders", "t1", "Registered")
	if err := unstructured.SetNestedMap(sealed.Object, store, "spec", "subjectRef"); err != nil {
		t.Fatal(err)
	}
	external := object(g, "DataSet", "shop", "snapshots", map[string]any{"points": "External", "subjectRef": store,
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "snapshots"}})
	external.SetLabels(map[string]string{LabelExternalPolicy: "database-snapshots"})
	external.Object["status"] = map[string]any{"external": map[string]any{"newestPoint": "snap-2"}}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, sealed, external)
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }}
	pass := func(want bool) {
		t.Helper()
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		if (schedule(t, platform, "orders").NextBackup != nil) != want || (schedule(t, platform, "snapshots").NextRestoreTest != nil) != want {
			t.Fatalf("want scheduled runs: %t", want)
		}
		if schedule(t, platform, "orders").OnDemand == want || schedule(t, platform, "snapshots").OnDemand == want {
			t.Fatalf("want onDemand recorded: %t", !want)
		}
	}
	pass(true)
	now = now.Add(8 * 24 * time.Hour)
	s.DisablePeriodicRuns = true
	platform.ClearActions()
	pass(false)
	for _, action := range platform.Actions() {
		if action.GetVerb() == "create" || action.GetVerb() == "delete" {
			t.Fatalf("unexpected action while disabled: %v", action)
		}
	}
	platform.ClearActions()
	pass(false)
	for _, action := range platform.Actions() {
		if action.GetVerb() == "patch" {
			t.Fatalf("an unchanged schedule was written again: %v", action)
		}
	}
	s.DisablePeriodicRuns = false
	pass(true)
}
