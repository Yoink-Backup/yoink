package web

import (
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/statusview"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRelatedRecordsUseSourceIdentityAndCreationTime(t *testing.T) {
	start := metav1.NewTime(time.Now().UTC())
	later := metav1.NewTime(start.Add(time.Hour))
	sets := []statusview.DataSet{
		{Namespace: "shop", Name: "db", UID: "current", Created: start, Binding: &statusview.ProcedureBinding{}},
		{Namespace: "other", Name: "db", UID: "other", Created: start, Binding: &statusview.ProcedureBinding{}},
	}
	requests := []statusview.Restore{
		{Namespace: "shop", Name: "replacement", DataSet: "db", SourceUID: "old", Created: later},
		{Namespace: "shop", Name: "latest", DataSet: "db", SourceUID: "current", Created: later},
		{Namespace: "shop", Name: "older", DataSet: "db", SourceUID: "current", Created: start},
		{Namespace: "other", Name: "wrong", DataSet: "db", SourceUID: "current", Created: later},
		{Namespace: "shop", Name: "unbound", DataSet: "db", Created: later},
	}
	for i := range requests {
		requests[i].UID = requests[i].Name + "-uid"
	}
	d := newDashboard(Status{DataSets: sets, Restores: requests}, nil, place{})
	if len(d.LatestRequest) != 1 || d.LatestRequest["shop/db"] != (recordLink{"latest-uid", "latest"}) {
		t.Fatal(d.LatestRequest)
	}
	if len(d.CurrentSource) != 2 || d.CurrentSource["shop/latest"] != "current" || d.CurrentSource["shop/older"] != "current" {
		t.Fatal(d.CurrentSource)
	}
}
