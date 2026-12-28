package coordinator

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/reader"
)

// sealedBackup is a Backup of shop/orders that sealed a point at the given time.
func sealedBackup(t *testing.T, e *env, name, id string, sealed time.Time) {
	t.Helper()
	b := object(g, "Backup", "shop", name, map[string]any{"dataSetRef": map[string]any{"name": "orders"}})
	b.SetCreationTimestamp(metav1.NewTime(sealed.Add(-time.Minute).Truncate(time.Second)))
	b.Object["status"] = map[string]any{"phase": api.RunSucceeded, "finishedAt": sealed.UTC().Format(time.RFC3339), "point": map[string]any{"id": id}}
	if _, err := e.platform.Resource(Backups).Namespace("shop").Create(t.Context(), b, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// drillBesideFailedTest runs the fixture's restore test, asked for a minute ago, to its end after the given changes of its spec,
// beside a scheduled test of the newest point that failed before, and returns what the age reader serves of it.
func drillBesideFailedTest(t *testing.T, newerPointSealed time.Duration, spec map[string]any) (plain []reader.Restored, last RestoreRecord, shown map[string]any) {
	t.Helper()
	e, restore, cat := restoreEnv(t)
	age := 60.0
	scheduled := RestoreRecord{Restore: "orders-test-latest", UID: "scheduled", Namespace: "shop", DataSet: "orders", Mode: api.ModeDrill,
		Schedule: map[string]any{"tier": "t1", "select": api.SelectLatest}, Tier: "t1", Phase: api.Failed, DataAgeSeconds: &age,
		Finished: stamp(e.now.Add(-time.Hour))}
	if err := e.runner().keepAndShow(t.Context(), "shop", "orders", scheduled); err != nil {
		t.Fatal(err)
	}
	asked := e.now.Add(-time.Minute).Truncate(time.Second)
	sealedBackup(t, e, "orders-old", point, asked.Add(-14*24*time.Hour))
	sealedBackup(t, e, "orders-new", "sha256:"+strings.Repeat("6", 64), asked.Add(newerPointSealed))
	restore.SetCreationTimestamp(metav1.NewTime(asked))
	for k, v := range spec {
		if err := unstructured.SetNestedField(restore.Object, v, "spec", k); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), restore, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	d := drillRun{t, e, restore, cat}
	if _, stopped := spec["stop"]; stopped {
		d.reconcile()
	} else {
		d.pass()
	}
	records, err := RestoreRecords(t.Context(), e.kube, testJournal, "shop", "orders")
	if err != nil || len(records) != 2 {
		t.Fatalf("records: %+v, %v; status %+v", records, err, d.status())
	}
	observed, err := reader.Sources(t.Context(), e.platform)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range observed.Restored {
		if r.Type == "drill" && r.Select == "" {
			plain = append(plain, r)
		}
	}
	ds, err := e.platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	all, _, _ := unstructured.NestedSlice(ds.Object, "status", "restores")
	for _, s := range all {
		if m := s.(map[string]any); m["restore"] == restore.GetName() {
			shown = m
		}
	}
	return plain, records[len(records)-1], shown
}

// A person's restore test of an older point is none of the newest point's: it must neither make the data look old, nor
// hide that the newest point's restore test failed, nor raise an alarm by failing.
func TestAPersonsDrillOfAnOlderPointIsNoneOfTheNewestPoints(t *testing.T) {
	for name, spec := range map[string]map[string]any{
		"passed":     nil,
		"not passed": {"stop": map[string]any{"reason": "enough"}},
	} {
		t.Run(name, func(t *testing.T) {
			plain, last, shown := drillBesideFailedTest(t, -time.Hour, spec)
			if len(plain) != 1 || plain[0].Passed || plain[0].DataAgeSeconds == nil || *plain[0].DataAgeSeconds != 60 {
				t.Errorf("the plain restore test series: %+v", plain)
			}
			if last.Check != "olderPoint" || shown == nil || shown["check"] != "olderPoint" {
				t.Errorf("the record %+v, in the DataSet's status %v", last, shown)
			}
		})
	}
}

// The newest point is the newest one at the request: a point sealed afterwards takes nothing from a person's test of
// it. A change test is the coordinator's and counts whatever it restores.
func TestAPersonsDrillOfTheNewestPointAndAChangeTestCount(t *testing.T) {
	for name, c := range map[string]struct {
		newer time.Duration
		spec  map[string]any
	}{
		"newest at the request": {newer: time.Second},
		"change test":           {newer: -time.Hour, spec: map[string]any{"changeTest": map[string]any{"digest": "sha256:" + strings.Repeat("a", 64)}}},
	} {
		t.Run(name, func(t *testing.T) {
			plain, last, _ := drillBesideFailedTest(t, c.newer, c.spec)
			if len(plain) != 1 || !plain[0].Passed || last.Check != "" {
				t.Errorf("the plain restore test series: %+v; the record %+v", plain, last)
			}
		})
	}
}
