package coordinator

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// observedSet is an External DataSet that names a source instead of a procedure.
func observedSet(name string) *unstructured.Unstructured {
	return object(g, "DataSet", "shop", name, map[string]any{"points": "External", "source": map[string]any{"objectPrefix": map[string]any{
		"siteRef": "site-a", "prefix": "events/%Y/%m/%d/", "expectedEvery": "30m",
		"backend": map[string]any{"driver": "s3", "endpoint": "https://s3.site-a.example.com", "region": "site-a", "bucket": "events"}}}})
}

func (e *storageEnv) externalOf(name string) map[string]any {
	e.t.Helper()
	ds, err := e.platform.Resource(BoundSets).Namespace("shop").Get(e.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	external, _, _ := unstructured.NestedMap(ds.Object, "status", "external")
	return external
}

func (e *storageEnv) statusWrites(name string) int {
	n := 0
	for _, a := range e.platform.Actions() {
		if a.GetVerb() == "patch" && a.GetSubresource() == "status" && strings.Contains(a.GetResource().Resource, "datasets") {
			if p, ok := a.(interface{ GetName() string }); ok && p.GetName() == name {
				n++
			}
		}
	}
	return n
}

// The reader observes an External data set's source and cannot write: the coordinator records what the reader found
// in the DataSet's status.external, and writes again only when it changed.
func TestTheCoordinatorRecordsWhatTheReaderObservedOfAnExternalDataSet(t *testing.T) {
	e := newStorageEnv(t, observedSet("events"), registered("orders", "t1", "Registered"))
	newest, listed := e.now.Add(-20*time.Minute), e.now
	e.findings.External = map[string]api.ExternalFinding{"shop/events": {Location: "site-a", Newest: newest, Listed: listed}}
	e.pass()
	want := map[string]any{"resource": map[string]any{"location": "site-a"}, "newest": stamp(newest), "lastListed": stamp(listed)}
	if got := e.externalOf("events"); !reflect.DeepEqual(got, want) {
		t.Fatalf("status.external %v, want %v", got, want)
	}
	if got := e.externalOf("orders"); got != nil {
		t.Fatalf("a Sealed DataSet got status.external %v", got)
	}
	// a later listing that found the same newest object is no change worth a write
	e.findings.External["shop/events"] = api.ExternalFinding{Location: "site-a", Newest: newest, Listed: listed.Add(5 * time.Minute)}
	before := e.statusWrites("events")
	e.pass()
	if n := e.statusWrites("events") - before; n != 0 {
		t.Fatalf("%d writes for an unchanged finding", n)
	}
	// a failed listing is recorded with what the last one found, and leaves when the next succeeds
	e.findings.External["shop/events"] = api.ExternalFinding{Location: "site-a", Newest: newest, Listed: listed, Error: "403 Forbidden"}
	e.pass()
	if got := e.externalOf("events"); got["listError"] != "403 Forbidden" || got["newest"] != stamp(newest) {
		t.Fatalf("after a failed listing: %v", got)
	}
	newer := e.now
	e.findings.External["shop/events"] = api.ExternalFinding{Location: "site-a", Newest: newer, Listed: e.now}
	e.pass()
	if got := e.externalOf("events"); got["listError"] != nil || got["newest"] != stamp(newer) || got["lastListed"] != stamp(e.now.Add(-time.Minute)) {
		t.Fatalf("after the listing came back: %v", got)
	}
}

// A data set the reader does not observe keeps the status.external whoever lists its points wrote, and an observed one
// without an object yet says only where and when the reader looked.
func TestOnlyWhatTheReaderObservesIsRecorded(t *testing.T) {
	snapshots := registered("orders-snapshots", "", "Registered")
	_ = unstructured.SetNestedField(snapshots.Object, "External", "spec", "points")
	listed := map[string]any{"storedBytes": 900 * gib, "points": int64(336), "resource": map[string]any{"id": "abc", "location": "region-a"}}
	_ = unstructured.SetNestedMap(snapshots.Object, listed, "status", "external")
	e := newStorageEnv(t, snapshots, observedSet("events"))
	e.findings.External = map[string]api.ExternalFinding{"shop/events": {Location: "site-a", Listed: e.now}}
	e.pass()
	if got := e.externalOf("orders-snapshots"); !reflect.DeepEqual(got, listed) {
		t.Fatalf("another lister's status.external changed: %v", got)
	}
	if got := e.externalOf("events"); !reflect.DeepEqual(got, map[string]any{"resource": map[string]any{"location": "site-a"}, "lastListed": stamp(e.now.Add(-time.Minute))}) {
		t.Fatalf("status.external %v", got)
	}
}
