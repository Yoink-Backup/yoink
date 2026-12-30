package broker

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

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

// A capture's stream server stores the artifacts while the steps write them, and the seal writes the point after the
// capture: a Backup that is capturing or captured is sealable, one that ended is not.
func TestOnlyACapturingOrCapturedRunOfARegisteredBoundDataSetIsSealable(t *testing.T) {
	ds := obj("DataSet", "shop", "orders", map[string]any{"procedureRef": map[string]any{"name": "postgres"}}, map[string]any{"enrollment": map[string]any{"state": "Registered", "tier": "t1"}})
	held := obj("DataSet", "shop", "held", map[string]any{"procedureRef": map[string]any{"name": "postgres"}}, map[string]any{"enrollment": map[string]any{"state": "Held", "tier": "t1"}})
	captured := obj("Backup", "shop", "orders-1", map[string]any{"dataSetRef": map[string]any{"name": "orders"}}, map[string]any{"phase": api.RunCaptured})
	running := obj("Backup", "shop", "orders-2", map[string]any{"dataSetRef": map[string]any{"name": "orders"}}, map[string]any{"phase": api.RunRunning})
	failed := obj("Backup", "shop", "orders-3", map[string]any{"dataSetRef": map[string]any{"name": "orders"}}, map[string]any{"phase": "Failed"})
	heldRun := obj("Backup", "shop", "held-1", map[string]any{"dataSetRef": map[string]any{"name": "held"}}, map[string]any{"phase": api.RunCaptured})
	tier := obj("BackupTier", "", "t1", map[string]any{"captureEvery": "6h"}, nil)
	k := KubeSealable{Dyn: sealAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		api.DataSets: "DataSetList", api.Backups: "BackupList", api.BackupTiers: "BackupTierList",
	}, ds, held, captured, running, failed, heldRun, tier))}
	for _, backup := range []string{"orders-1", "orders-2", ""} {
		if err := k.Sealable(t.Context(), "shop", "orders", backup); err != nil {
			t.Fatalf("captured run %q: %v", backup, err)
		}
	}
	for _, c := range []struct{ ds, backup string }{{"orders", "orders-3"}, {"orders", "missing"}, {"held", "held-1"}, {"held", ""}} {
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
	if _, err := k.Fetchable(t.Context(), "shop", "orders", point, ""); err != nil {
		t.Fatal(err)
	}
	// a stopped Restore has finished as well: the coordinator never runs it again
	for _, p := range []string{"sha256:" + strings.Repeat("b", 64), "sha256:" + strings.Repeat("c", 64), "sha256:" + strings.Repeat("d", 64)} {
		if _, err := k.Fetchable(t.Context(), "shop", "orders", p, ""); err == nil {
			t.Fatalf("fetched %s, which no unfinished Restore asks for", p)
		}
	}
}

// Two unfinished restore tests of one point can name different copies: each site's copy is fetchable only while a test
// whose schedule names that site is unfinished, and a Restore that names none fetches at no site but the capture site.
func TestACopyIsFetchableOnlyForATestWhoseScheduleNamesItsSite(t *testing.T) {
	point := "sha256:" + strings.Repeat("a", 64)
	ds := obj("DataSet", "shop", "orders", map[string]any{"procedureRef": map[string]any{"name": "postgres"}}, map[string]any{"enrollment": map[string]any{"state": "Registered"}})
	test := func(name, site, phase string) *unstructured.Unstructured {
		spec := map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}, "recoveryPointRef": map[string]any{"id": point}}
		if name != "persons" {
			spec["schedule"] = map[string]any{"slot": "2026-11-27T00:00:00Z", "tier": "t1", "every": "7d", "rule": int64(1), "select": "latest"}
		}
		if site != "" {
			spec["schedule"].(map[string]any)["site"] = site
		}
		return obj("Restore", "shop", name, spec, map[string]any{"phase": phase})
	}
	for name, tc := range map[string]struct {
		restores []*unstructured.Unstructured
		sites    []string
	}{
		"a test that names site-b":      {[]*unstructured.Unstructured{test("b", "site-b", "Running")}, []string{"site-b"}},
		"a test that names no site":     {[]*unstructured.Unstructured{test("plain", "", "Running")}, []string{""}},
		"a person's":                    {[]*unstructured.Unstructured{test("persons", "", "Running")}, []string{""}},
		"both":                          {[]*unstructured.Unstructured{test("plain", "", "Running"), test("b", "site-b", "Running")}, []string{"", "site-b"}},
		"the one of site-b is finished": {[]*unstructured.Unstructured{test("plain", "", "Running"), test("b", "site-b", api.Succeeded)}, []string{""}},
	} {
		t.Run(name, func(t *testing.T) {
			objects := []runtime.Object{ds}
			for _, r := range tc.restores {
				objects = append(objects, r)
			}
			k := KubeFetchable{Dyn: sealAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				api.DataSets: "DataSetList", api.DataSets.GroupVersion().WithResource("restores"): "RestoreList",
			}, objects...))}
			for _, site := range []string{"", "site-b", "site-c"} {
				if _, err := k.Fetchable(t.Context(), "shop", "orders", point, site); (err == nil) != slices.Contains(tc.sites, site) {
					t.Errorf("site %q: %v", site, err)
				}
			}
		})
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
	if _, err := k.Fetchable(t.Context(), "shop", "orders", final, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Fetchable(t.Context(), "shop", "orders", other, ""); err == nil {
		t.Fatal("fetched a point the Restore did not take")
	}
	// only an into names its point in its status; a finished one hands out nothing
	for _, r := range []*unstructured.Unstructured{into("drill", api.ModeDrill, "Running"), into("moved", api.ModeInto, api.Succeeded)} {
		k := KubeFetchable{Dyn: sealAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			api.DataSets: "DataSetList", api.DataSets.GroupVersion().WithResource("restores"): "RestoreList",
		}, ds, r))}
		if _, err := k.Fetchable(t.Context(), "shop", "orders", final, ""); err == nil {
			t.Fatalf("%s: fetched a point no unfinished into took", r.GetName())
		}
	}
}

// A Restore into from another cluster's backups names its import's point: the broker reads it from the import's
// repositories (Source), and never a point of this cluster for it.
func TestTheImportsPointOfAnUnfinishedRestoreIsFetchableFromTheImport(t *testing.T) {
	point, other := "sha256:"+strings.Repeat("e", 64), "sha256:"+strings.Repeat("f", 64)
	ds := obj("DataSet", "shop", "orders", map[string]any{"procedureRef": map[string]any{"name": "postgres"}}, map[string]any{"enrollment": map[string]any{"state": "Registered"}})
	r := obj("Restore", "shop", "takeover", map[string]any{"mode": api.ModeInto, "dataSetRef": map[string]any{"name": "orders"},
		"import": map[string]any{"name": "sw-1", "dataSet": "app/orders", "point": point}}, map[string]any{"phase": "Running", "finalPoint": other})
	k := KubeFetchable{Dyn: sealAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		api.DataSets: "DataSetList", api.DataSets.GroupVersion().WithResource("restores"): "RestoreList",
	}, ds, r))}
	src, err := k.Fetchable(t.Context(), "shop", "orders", point, "")
	if err != nil || src != (Source{Import: "sw-1", DataSet: "app/orders", To: "shop/orders"}) {
		t.Fatalf("%+v %v", src, err)
	}
	if _, err := k.Fetchable(t.Context(), "shop", "orders", other, ""); err == nil {
		t.Fatal("an import's Restore fetched a point of this cluster")
	}
}

// The broker reads an import, its reader credential and its keys from the platform's namespace only.
func TestTheBrokerReadsAnImportAndItsSecrets(t *testing.T) {
	imp := obj("ClusterBackupImport", "", "sw-1", map[string]any{"sourceCluster": "old", "expires": "2030-01-01T00:00:00Z",
		"credentialsRef": map[string]any{"name": "sw-1-reader"}, "keysRef": map[string]any{"name": "sw-1-keys"},
		"dataSets": []any{map[string]any{"from": "app/orders", "to": "shop/orders"}}}, nil)
	dyn := importAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{api.Imports: "ClusterBackupImportList"}, imp))
	secrets := fake.NewClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sw-1-reader", Namespace: "backup"}, Data: map[string][]byte{"access_key": []byte("a\n"), "secret_key": []byte("s")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sw-1-keys", Namespace: "backup"}, Data: map[string][]byte{"app": []byte("AGE-SECRET-KEY-1X")}},
	)
	core := importAPI.Kube(secrets)
	place, err := KubeImports{Dyn: dyn, Core: core, Namespace: "backup"}.Place(t.Context(), "sw-1")
	if err != nil || place.Credentials.AccessKey != "a" || place.Identities["app"] != "AGE-SECRET-KEY-1X" || !place.Spec.Lists("app/orders", "shop/orders") {
		t.Fatalf("%+v %v", place, err)
	}
	// the Secrets of another namespace are none of the import's (that request would be outside the broker's Role)
	for _, k := range []KubeImports{{Dyn: dyn, Core: secrets, Namespace: "other"}, {Dyn: dyn, Core: core}} {
		if _, err := k.Place(t.Context(), "sw-1"); err == nil {
			t.Fatalf("read the import's Secrets from namespace %q", k.Namespace)
		}
	}
}
