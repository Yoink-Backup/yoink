package broker

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/Yoink-Backup/yoink/internal/api"
)

func obj(kind, ns, name string, spec, status map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/" + api.Version, "kind": kind,
		"metadata": map[string]any{"name": name}, "spec": spec, "status": status}}
	if ns != "" {
		u.SetNamespace(ns)
	}
	return u
}

func TestOnlyACapturedRunOfARegisteredBoundDataSetIsSealable(t *testing.T) {
	ds := obj("DataSet", "shop", "orders", map[string]any{"procedureRef": map[string]any{"name": "postgres"}}, map[string]any{"enrollment": map[string]any{"state": "Registered", "tier": "t1"}})
	held := obj("DataSet", "shop", "held", map[string]any{"procedureRef": map[string]any{"name": "postgres"}}, map[string]any{"enrollment": map[string]any{"state": "Held", "tier": "t1"}})
	captured := obj("Backup", "shop", "orders-1", map[string]any{"dataSetRef": map[string]any{"name": "orders"}}, map[string]any{"phase": api.RunCaptured})
	running := obj("Backup", "shop", "orders-2", map[string]any{"dataSetRef": map[string]any{"name": "orders"}}, map[string]any{"phase": api.RunRunning})
	heldRun := obj("Backup", "shop", "held-1", map[string]any{"dataSetRef": map[string]any{"name": "held"}}, map[string]any{"phase": api.RunCaptured})
	tier := obj("BackupTier", "", "t1", map[string]any{"captureEvery": "6h"}, nil)
	k := KubeSealable{Dyn: sealAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		api.DataSets: "DataSetList", api.Backups: "BackupList", api.BackupTiers: "BackupTierList",
	}, ds, held, captured, running, heldRun, tier))}
	for _, backup := range []string{"orders-1", ""} {
		if err := k.Sealable(t.Context(), "shop", "orders", backup); err != nil {
			t.Fatalf("captured run %q: %v", backup, err)
		}
	}
	for _, c := range []struct{ ds, backup string }{{"orders", "orders-2"}, {"orders", "missing"}, {"held", "held-1"}, {"held", ""}} {
		if err := k.Sealable(t.Context(), "shop", c.ds, c.backup); err == nil {
			t.Fatalf("sealed %s/%s", c.ds, c.backup)
		}
	}
}

func TestOnlyThePointOfAnUnfinishedRestoreIsFetchable(t *testing.T) {
	point := "sha256:" + strings.Repeat("a", 64)
	ds := obj("DataSet", "shop", "orders", map[string]any{"procedureRef": map[string]any{"name": "postgres"}}, map[string]any{"enrollment": map[string]any{"state": "Registered"}})
	restore := func(name, p, phase string) *unstructured.Unstructured {
		return obj("Restore", "shop", name, map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}, "recoveryPointRef": map[string]any{"id": p}}, map[string]any{"phase": phase})
	}
	k := KubeFetchable{Dyn: sealAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		api.DataSets: "DataSetList", api.DataSets.GroupVersion().WithResource("restores"): "RestoreList",
	}, ds, restore("open", point, "Running"), restore("done", "sha256:"+strings.Repeat("b", 64), api.Succeeded),
		restore("stopped", "sha256:"+strings.Repeat("d", 64), api.RunStopped)))}
	if err := k.Fetchable(t.Context(), "shop", "orders", point); err != nil {
		t.Fatal(err)
	}
	// a stopped Restore has finished as well: the coordinator never runs it again
	for _, p := range []string{"sha256:" + strings.Repeat("b", 64), "sha256:" + strings.Repeat("c", 64), "sha256:" + strings.Repeat("d", 64)} {
		if err := k.Fetchable(t.Context(), "shop", "orders", p); err == nil {
			t.Fatalf("fetched %s, which no unfinished Restore asks for", p)
		}
	}
}

// A Restore into another store names no point: the coordinator takes the final one and records it in the Restore's
// status, which only it writes; the broker hands out that point while the Restore is unfinished.
func TestTheFinalPointOfAnUnfinishedRestoreIntoAnotherStoreIsFetchable(t *testing.T) {
	final, other := "sha256:"+strings.Repeat("e", 64), "sha256:"+strings.Repeat("f", 64)
	ds := obj("DataSet", "shop", "orders", map[string]any{"procedureRef": map[string]any{"name": "postgres"}}, map[string]any{"enrollment": map[string]any{"state": "Registered"}})
	into := func(name, mode, phase string) *unstructured.Unstructured {
		return obj("Restore", "shop", name, map[string]any{"mode": mode, "dataSetRef": map[string]any{"name": "orders"},
			"target": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders-new"}}, map[string]any{"phase": phase, "finalPoint": final})
	}
	k := KubeFetchable{Dyn: sealAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		api.DataSets: "DataSetList", api.DataSets.GroupVersion().WithResource("restores"): "RestoreList",
	}, ds, into("moving", api.ModeInto, "Running")))}
	if err := k.Fetchable(t.Context(), "shop", "orders", final); err != nil {
		t.Fatal(err)
	}
	if err := k.Fetchable(t.Context(), "shop", "orders", other); err == nil {
		t.Fatal("fetched a point the Restore did not take")
	}
	// only an into names its point in its status; a finished one hands out nothing
	for _, r := range []*unstructured.Unstructured{into("drill", api.ModeDrill, "Running"), into("moved", api.ModeInto, api.Succeeded)} {
		k := KubeFetchable{Dyn: sealAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			api.DataSets: "DataSetList", api.DataSets.GroupVersion().WithResource("restores"): "RestoreList",
		}, ds, r))}
		if err := k.Fetchable(t.Context(), "shop", "orders", final); err == nil {
			t.Fatalf("%s: fetched a point no unfinished into took", r.GetName())
		}
	}
}
