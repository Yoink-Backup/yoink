package statusview

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
)

func TestRestoreViewLinksOnlyAnOriginalBoundSource(t *testing.T) {
	point := "sha256:" + strings.Repeat("a", 64)
	auth := map[string]any{"cluster": "steel", "dataSetUID": "source", "dataSetGeneration": int64(1), "subjectUID": "subject", "requestedBy": "operator"}
	o := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "shop", "name": "test", "uid": "request"},
		"spec":     map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}, "recoveryPointRef": map[string]any{"id": point}, "authorization": auth},
	}}
	for _, cluster := range []string{"steel", "other"} {
		r, ok, err := restoreView(o, cluster)
		if err != nil || !ok || r.DataSet != "orders" || r.RequestedPoint != point || r.Mode != "drill" {
			t.Fatal(r, err)
		}
		if cluster == "steel" && (r.SourceUID != "source" || r.ExportUID != "request") || cluster != "steel" && (r.SourceUID != "" || r.ExportUID != "") {
			t.Fatal(r)
		}
	}
	delete(auth, "subjectUID")
	r, _, err := restoreView(o, "steel")
	if err != nil || r.SourceUID != "" || r.ExportUID != "" {
		t.Fatal(r, err)
	}
}

func TestAProcedureDataSetCarriesItsSchedule(t *testing.T) {
	next := metav1.NewTime(time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC))
	o := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1alpha2", "kind": "DataSet",
		"metadata": map[string]any{"namespace": "shop", "name": "orders", "generation": int64(1)},
		"spec": map[string]any{"subjectRef": map[string]any{"apiVersion": "v1", "kind": "Secret", "name": "orders"},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "postgres"}},
		"status": map[string]any{
			"enrollment":      map[string]any{"state": "Registered", "observedGeneration": int64(1), "tier": "t1"},
			"nextBackup":      map[string]any{"at": next.UTC().Format(time.RFC3339), "tier": "t1", "every": "6h"},
			"waitingSlot":     map[string]any{"slot": "2026-11-27T12:00:00Z", "blockedBy": "orders-20261127t0600z"},
			"skippedSlot":     map[string]any{"slot": "2026-11-27T06:00:00Z", "blockedBy": "orders-20261127t0000z"},
			"nextRestoreTest": map[string]any{"at": "2026-11-28T00:00:00Z", "tier": "t1", "every": "24h", "rule": int64(2), "select": "latest"},
			"refusedRestoreTest": map[string]any{"slot": "2026-11-27T00:00:00Z", "rule": int64(2), "class": "AdmissionRefused",
				"message": "denied the request"},
		},
	}}
	d, ok, err := DataSetView(o)
	if err != nil || !ok {
		t.Fatal(err)
	}
	s := d.Schedule
	if s.NextBackup == nil || !s.NextBackup.At.Equal(&next) || s.NextRestoreTest == nil || s.NextRestoreTest.Rule != 2 ||
		s.WaitingSlot == nil || s.WaitingSlot.BlockedBy != "orders-20261127t0600z" || s.SkippedSlot == nil || s.SkippedSlot.BlockedBy != "orders-20261127t0000z" ||
		s.RefusedRestoreTest == nil || s.RefusedRestoreTest.Class != "AdmissionRefused" || s.RefusedRestoreTest.Message != "denied the request" {
		t.Fatalf("the view carries the scheduler's record: %+v", s)
	}
}

// A DataSet that names no procedure and a Restore that names no DataSet and no point are no part of the view: nothing
// backs the one up or runs the other.
func TestWhatNamesNoProcedureIsLeftOut(t *testing.T) {
	set := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "shop", "name": "orders"}, "spec": map[string]any{"kind": "postgres"},
	}}
	if _, ok, err := DataSetView(set); err != nil || ok {
		t.Fatalf("a DataSet without procedure: %v %v", ok, err)
	}
	restore := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "shop", "name": "orders-r"}, "spec": map[string]any{"dataSet": "orders", "mode": "drill"},
	}}
	if _, ok, err := restoreView(restore, "steel"); err != nil || ok {
		t.Fatalf("a Restore without DataSet and point: %v %v", ok, err)
	}
}

// A data set whose points someone else makes carries what the platform observes of them: who lists them and the
// coordinator's record of the newest listing. An observed data set, which binds no procedure, is part of the view
// too, with where its points are found.
func TestTheViewCarriesWhatIsObservedOfExternalPoints(t *testing.T) {
	listed := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "shop", "name": "orders-snapshots", "labels": map[string]any{"yoink-backup.org/external-point-policy": "database-snapshots"}},
		"spec": map[string]any{"points": "External", "subjectRef": map[string]any{"apiVersion": "example.com/v1", "kind": "Database", "name": "orders"},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "snapshots"}},
		"status": map[string]any{"external": map[string]any{"points": int64(336), "storedBytes": int64(900), "newest": "2026-12-01T11:36:09Z", "oldest": "2026-11-17T12:35:41Z",
			"lastListed": "2026-12-01T12:00:03Z", "removedEarly": int64(1), "listError": "the listing's report ends without its last line",
			"resource": map[string]any{"id": "db-1", "location": "region-a"}, "schedule": map[string]any{"every": "1h", "retention": "14d", "disabled": true}}},
	}}
	d, ok, err := DataSetView(listed)
	if err != nil || !ok || !d.External || d.ExternalPoints == nil {
		t.Fatalf("%+v %v %v", d, ok, err)
	}
	x := d.ExternalPoints
	if x.Policy != "database-snapshots" || x.ResourceID != "db-1" || x.Location != "region-a" || x.Points != 336 || x.StoredBytes != 900 || x.RemovedEarly != 1 ||
		x.Every != "1h" || x.Retention != "14d" || !x.ScheduleDisabled || x.Newest == nil || x.Newest.UTC().Hour() != 11 || x.LastListed == nil || x.ListError == "" {
		t.Fatalf("%+v", x)
	}
	observed := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": "logs", "name": "archive-ingest"},
		"spec": map[string]any{"points": "External", "source": map[string]any{"objectPrefix": map[string]any{"siteRef": "site-a", "prefix": "events/%Y/%m/%d/", "expectedEvery": "30m",
			"backend": map[string]any{"driver": "s3", "bucket": "events"}}}},
	}}
	d, ok, err = DataSetView(observed)
	if err != nil || !ok || d.ExternalPoints == nil || d.ExternalPoints.ExpectedEvery != "30m" || d.ExternalPoints.Source != "the objects under events/%Y/%m/%d/ in bucket events at site site-a" || d.Binding == nil {
		t.Fatalf("an observed data set: %+v %v %v", d, ok, err)
	}
}
