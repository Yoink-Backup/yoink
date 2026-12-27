package coordinator

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// The Restores that ended before the coordinator kept a record of every restore get theirs when it starts: each with
// the time its outcome was recorded, in the order they ended, so the DataSet's status says how the newest went
// without waiting for the next restore. A Restore that still runs gets none, one that has its record no second, and
// the Runner looks only once.
func TestTheRestoresThatEndedEarlierGetTheirRecords(t *testing.T) {
	e, restore, _ := restoreEnv(t)
	ended := func(name, uid, phase string, asked, outcome time.Time, schedule map[string]any) *unstructured.Unstructured {
		t.Helper()
		o := restore.DeepCopy()
		o.SetName(name)
		o.SetUID(types.UID("00000000-0000-0000-0000-" + uid))
		o.SetResourceVersion("")
		o.SetCreationTimestamp(metav1.NewTime(asked))
		if schedule != nil {
			_ = unstructured.SetNestedMap(o.Object, schedule, "spec", "schedule")
		}
		status := restoreStatus{Phase: phase, Backup: "20261127t120000z"}
		switch phase {
		case api.Succeeded:
			status.outcome(metav1.ConditionTrue, "Verified", "restored and verified in a private target, which was removed", 1, outcome)
		case api.Failed:
			status.outcome(metav1.ConditionFalse, "PlatformError", "verify-1: 2 rows differ", 1, outcome)
		default:
			status.outcome(metav1.ConditionUnknown, "Running", "fetching the point", 1, outcome)
		}
		raw, _ := kruntimeMap(status)
		o.Object["status"] = raw
		created, err := e.platform.Resource(Restores).Namespace("shop").Create(t.Context(), o, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	day := time.Date(2026, 11, 30, 5, 0, 0, 0, time.UTC)
	// listed newest first, as nothing orders a listing by the restores' ends
	later := ended("orders-test-latest-20261130t0500z", "0000000000b2", api.Succeeded, day, day.Add(2*time.Minute),
		map[string]any{"slot": "2026-11-30T05:00:00Z", "tier": "t0", "every": "1d", "rule": int64(1), "select": "latest"})
	earlier := ended("orders-copy", "0000000000a1", api.Failed, day.Add(-24*time.Hour), day.Add(-23*time.Hour), nil)
	running := ended("orders-running", "0000000000c3", api.Running, day.Add(time.Hour), day.Add(time.Hour), nil)
	all := []unstructured.Unstructured{*later, *earlier, *running, *restore}
	runner := e.runner()
	if err := runner.RecordFinished(t.Context(), all); err != nil {
		t.Fatal(err)
	}
	records, err := RestoreRecords(t.Context(), e.kube, testJournal, "shop", "orders")
	if err != nil || len(records) != 2 {
		t.Fatalf("records: %+v, %v", records, err)
	}
	first, second := records[0], records[1]
	if first.Restore != "orders-copy" || first.Phase != api.Failed || first.Class != "PlatformError" || first.Tier != "t1" || first.Finished != "2026-11-29T06:00:00Z" || first.Seconds != 3600 {
		t.Fatalf("the earlier restore's record: %+v", first)
	}
	if second.Restore != later.GetName() || !second.Passed() || second.Tier != "t0" || second.Finished != "2026-11-30T05:02:00Z" || second.Seconds != 120 ||
		second.DataAgeSeconds == nil || *second.DataAgeSeconds != day.Sub(time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)).Seconds() {
		t.Fatalf("the later restore's record: %+v", second)
	}
	ds, _ := e.platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
	if shown, _, _ := unstructured.NestedSlice(ds.Object, "status", "restores"); len(shown) != 2 || shown[1].(map[string]any)["restore"] != later.GetName() {
		t.Fatalf("the DataSet's status: %v", shown)
	}
	// the Runner looks once: a Restore that ends later is recorded as it ends
	if err := e.kube.CoreV1().ConfigMaps(testJournal).Delete(t.Context(), RestoreRecordsName("shop", "orders"), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := runner.RecordFinished(t.Context(), all); err != nil {
		t.Fatal(err)
	}
	if records, _ := RestoreRecords(t.Context(), e.kube, testJournal, "shop", "orders"); len(records) != 0 {
		t.Fatalf("the Runner looked again: %+v", records)
	}
	// another coordinator, as after a restart: the records are there once, whatever it is given again
	for range 2 {
		if err := e.runner().RecordFinished(t.Context(), all); err != nil {
			t.Fatal(err)
		}
	}
	if records, _ := RestoreRecords(t.Context(), e.kube, testJournal, "shop", "orders"); len(records) != 2 || records[0].Restore != "orders-copy" {
		t.Fatalf("records after a restart: %+v", records)
	}
}

// kruntimeMap is a value as the unstructured object holds it.
func kruntimeMap(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(raw, &m)
}

// A DataSet's status shows the newest finished restores and always the newest restore test and the newest restore a
// person asked for, so many of the one kind never push the other's last outcome out.
func TestTheStatusKeepsTheNewestRestoreTestAndTheNewestRestoreOfAPerson(t *testing.T) {
	var records []RestoreRecord
	records = append(records, RestoreRecord{Restore: "test-old", Mode: api.ModeDrill}, RestoreRecord{Restore: "test-newest", Mode: api.ModeDrill},
		RestoreRecord{Restore: "copy-old", Mode: api.ModeBeside})
	for i := range shownRestores + 2 {
		records = append(records, RestoreRecord{Restore: fmt.Sprintf("copy-%d", i), Mode: api.ModeBeside})
	}
	shown := shownRecords(records)
	if len(shown) != shownRestores+1 || shown[0].Restore != "test-newest" || shown[1].Restore != "copy-2" || shown[len(shown)-1].Restore != fmt.Sprintf("copy-%d", shownRestores+1) {
		t.Fatalf("shown: %+v", shown)
	}
	// the other way round: restore tests only among the newest, and one restore of a person before them
	records = []RestoreRecord{{Restore: "into", Mode: api.ModeInto}}
	for i := range shownRestores {
		records = append(records, RestoreRecord{Restore: fmt.Sprintf("test-%d", i), Mode: api.ModeDrill})
	}
	if shown := shownRecords(records); len(shown) != shownRestores+1 || shown[0].Restore != "into" {
		t.Fatalf("shown: %+v", shown)
	}
	if shown := shownRecords(records[1:4]); len(shown) != 3 {
		t.Fatalf("shown: %+v", shown)
	}
}

// The DataSet's status says each restore's outcome class, so that whoever may read it tells a verified restore test
// from one that restored nothing, after the Restore is gone.
func TestTheStatusShowsEachRestoresClass(t *testing.T) {
	e, _, _ := restoreEnv(t)
	records := []RestoreRecord{
		{Restore: "verified", Mode: api.ModeDrill, Phase: api.Succeeded, Class: "Verified"},
		{Restore: "nothing", Mode: api.ModeDrill, Phase: api.Succeeded, Class: api.RestoredNothing},
		{Restore: "failed", Mode: api.ModeDrill, Phase: api.Failed, Class: "PlatformError"},
	}
	if err := e.runner().showRestores(t.Context(), "shop", "orders", records); err != nil {
		t.Fatal(err)
	}
	ds, err := e.platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	shown, _, _ := unstructured.NestedSlice(ds.Object, "status", "restores")
	if len(shown) != len(records) {
		t.Fatalf("the DataSet's status: %v", shown)
	}
	for i, rec := range records {
		if got := shown[i].(map[string]any)["class"]; got != rec.Class {
			t.Errorf("%s: class %v, want %s", rec.Restore, got, rec.Class)
		}
	}
}
