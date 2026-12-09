package enrollment

import (
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// A restore-only runtime override belongs to the recovery dependencies of the capture.
func TestFreezeCatalogKeepsBothRuntimeScopesAndDiscardsUnrelatedObjectData(t *testing.T) {
	cluster := sets.GroupVersion()
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	makeObj := func(resource, kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": cluster.String(), "kind": kind,
			"metadata": map[string]any{"name": name, "uid": "uid-" + kind, "generation": int64(1), "annotations": map[string]any{"free-text": "unneeded-metadata"}},
			"spec":     spec, "status": map[string]any{"message": "unneeded-status"},
		}}
		o.SetNamespace(namespace)
		got, err := client.Resource(cluster.WithResource(resource)).Namespace(namespace).Create(t.Context(), o, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	ref := func(kind, name string) map[string]any { return map[string]any{"kind": kind, "name": name} }
	ds := makeObj("datasets", "DataSet", "shop", "db", map[string]any{"procedureRef": ref("BackupProcedure", "sql"), "subjectRef": map[string]any{"apiVersion": "example.org/v1", "kind": "Database", "name": "orders"}})
	makeObj("backupprocedures", "BackupProcedure", "shop", "sql", map[string]any{
		"subjectTypes": []any{map[string]any{"apiVersion": "example.org/v1", "kind": "Database"}}, "runtimeRef": ref("ClusterBackupRuntime", "db"), "targetProfileRef": "scratch",
		"actions": map[string]any{"capture": []any{map[string]any{"exec": []any{"capture"}}}, "restore": []any{map[string]any{"exec": []any{"restore"}, "runtimeRef": ref("BackupRuntime", "db")}}, "verify": []any{map[string]any{"exec": []any{"verify"}}}},
	})
	makeObj("recoverytargetprofiles", "RecoveryTargetProfile", "shop", "scratch", map[string]any{"isolation": "private"})
	makeObj("clusterbackupruntimes", "ClusterBackupRuntime", "", "db", map[string]any{"image": map[string]any{"digest": "pinned"}})
	makeObj("backupruntimes", "BackupRuntime", "shop", "db", map[string]any{"image": map[string]any{"digest": "other"}})
	c := Controller{Platform: client, Cluster: "cell"}
	reg, err := readRegistration(ds)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Runtimes) != 2 || catalog.Runtimes[0].GetKind() != "BackupRuntime" || catalog.Runtimes[1].GetKind() != "ClusterBackupRuntime" || catalog.Profile.GetNamespace() != "shop" {
		t.Fatal("wrong runtime scope, ordering or target")
	}
	raw, err := json.Marshal(catalog)
	if err != nil || strings.Contains(string(raw), "unneeded-") || !strings.Contains(string(raw), "uid-BackupProcedure") {
		t.Fatal("frozen catalog metadata projection", err)
	}
	if err := client.Resource(cluster.WithResource("backupruntimes")).Namespace("shop").Delete(t.Context(), "db", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg); err == nil {
		t.Fatal("missing restore-only dependency accepted")
	}
}

// The catalog freezes the recovery services its target profile names, so a restore test or restore of the point starts
// them at the declaration (its resources included) that the capture saw, not at a later edit; a missing one freezes
// nothing.
func TestFreezeCatalogKeepsTheTargetsRecoveryServices(t *testing.T) {
	gv := sets.GroupVersion()
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	create := func(resource, kind, namespace, name string, spec map[string]any) {
		o := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": gv.String(), "kind": kind, "metadata": map[string]any{"name": name, "uid": "uid-" + name, "generation": int64(1)}, "spec": spec,
		}}
		o.SetNamespace(namespace)
		if _, err := client.Resource(gv.WithResource(resource)).Namespace(namespace).Create(t.Context(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	ref := func(kind, name string) map[string]any { return map[string]any{"kind": kind, "name": name} }
	ds := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gv.String(), "kind": "DataSet", "metadata": map[string]any{"name": "db", "namespace": "shop", "uid": "uid-db", "generation": int64(1)},
		"spec": map[string]any{"procedureRef": ref("ClusterBackupProcedure", "sql"), "subjectRef": map[string]any{"apiVersion": "example.org/v1", "kind": "Database", "name": "orders"}},
	}}
	create("clusterbackupprocedures", "ClusterBackupProcedure", "", "sql", map[string]any{
		"subjectTypes": []any{map[string]any{"apiVersion": "example.org/v1", "kind": "Database"}}, "runtimeRef": ref("ClusterBackupRuntime", "db"), "targetProfileRef": "scratch",
		"actions": map[string]any{"capture": []any{map[string]any{"exec": []any{"capture"}}}, "restore": []any{map[string]any{"exec": []any{"restore"}}}, "verify": []any{map[string]any{"exec": []any{"verify"}}}},
	})
	create("clusterrecoverytargetprofiles", "ClusterRecoveryTargetProfile", "", "scratch", map[string]any{
		"isolation": "private", "services": map[string]any{"primary": map[string]any{"imageRef": "server"}, "replica": map[string]any{"imageRef": "server"}},
	})
	create("clusterbackupruntimes", "ClusterBackupRuntime", "", "db", map[string]any{"image": map[string]any{"digest": "pinned"}})
	c := Controller{Platform: client, Cluster: "cell"}
	reg, err := readRegistration(ds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg); err == nil {
		t.Fatal("froze a catalog whose target's recovery service is missing")
	}
	create("clusterrecoveryservices", "ClusterRecoveryService", "", "server", map[string]any{
		"runtimeRef": ref("ClusterBackupRuntime", "db"), "port": int64(5432), "resources": map[string]any{"limits": map[string]any{"cpu": "1", "memory": "1Gi"}},
	})
	catalog, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.RecoveryServices) != 1 || catalog.RecoveryServices[0].GetName() != "server" || catalog.RecoveryServices[0].GetUID() != "uid-server" {
		t.Fatalf("frozen recovery services: %v", catalog.RecoveryServices)
	}
	memory, _, _ := unstructured.NestedString(catalog.RecoveryServices[0].Object, "spec", "resources", "limits", "memory")
	if memory != "1Gi" {
		t.Fatalf("the frozen recovery service lost its resources: %q", memory)
	}
}

// A namespaced target profile may name a RecoveryService of the DataSet's namespace: the catalog freezes it beside the
// cluster services, and the runtime it runs, a BackupRuntime of the namespace, beside the procedure's. The declaration
// names the Secret and ConfigMap it mounts and their keys only. A cluster profile cannot name one, a cluster service
// cannot run a namespace's runtime, and a missing service runtime freezes nothing.
func TestFreezeCatalogKeepsANamespacedRecoveryServiceAndItsRuntime(t *testing.T) {
	gv := sets.GroupVersion()
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	put := func(resource, kind, namespace, name string, spec map[string]any) {
		o := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": gv.String(), "kind": kind, "metadata": map[string]any{"name": name, "uid": "uid-" + kind + "-" + name, "generation": int64(1)}, "spec": spec,
		}}
		o.SetNamespace(namespace)
		r := client.Resource(gv.WithResource(resource)).Namespace(namespace)
		if _, err := r.Create(t.Context(), o, metav1.CreateOptions{}); err != nil {
			if _, err := r.Update(t.Context(), o, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	ref := func(kind, name string) map[string]any { return map[string]any{"kind": kind, "name": name} }
	ds := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gv.String(), "kind": "DataSet", "metadata": map[string]any{"name": "store", "namespace": "keys", "uid": "uid-store", "generation": int64(1)},
		"spec": map[string]any{"procedureRef": ref("BackupProcedure", "store"), "subjectRef": map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet", "name": "keys"}},
	}}
	put("backupprocedures", "BackupProcedure", "keys", "store", map[string]any{
		"subjectTypes": []any{map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet"}}, "runtimeRef": ref("BackupRuntime", "tools"), "targetProfileRef": "drill",
		"actions": map[string]any{"capture": []any{map[string]any{"exec": []any{"capture"}}}, "restore": []any{map[string]any{"exec": []any{"restore"}}}, "verify": []any{map[string]any{"exec": []any{"verify"}}}},
	})
	profile := map[string]any{"isolation": "private", "services": map[string]any{"store": map[string]any{"imageRef": "server", "kind": "RecoveryService"}}}
	put("recoverytargetprofiles", "RecoveryTargetProfile", "keys", "drill", profile)
	put("backupruntimes", "BackupRuntime", "keys", "tools", map[string]any{"image": map[string]any{"digest": "tools"}})
	service := map[string]any{
		"runtimeRef": ref("BackupRuntime", "server"), "port": int64(8200), "args": []any{"server", "-config=/config/server.conf"},
		"files": []any{map[string]any{"path": "/seal", "secret": map[string]any{"name": "seal-key", "keys": []any{"key"}}}},
	}
	put("recoveryservices", "RecoveryService", "keys", "server", service)
	c := Controller{Platform: client, Cluster: "cell"}
	reg, err := readRegistration(ds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg); err == nil || !strings.Contains(err.Error(), "server") {
		t.Fatalf("froze a catalog whose recovery service's runtime is missing: %v", err)
	}
	put("backupruntimes", "BackupRuntime", "keys", "server", map[string]any{"image": map[string]any{"digest": "server"}})
	catalog, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.RecoveryServices) != 1 || catalog.RecoveryServices[0].GetKind() != "RecoveryService" || catalog.RecoveryServices[0].GetNamespace() != "keys" {
		t.Fatalf("frozen recovery services: %v", catalog.RecoveryServices)
	}
	var runtimes []string
	for _, rt := range catalog.Runtimes {
		runtimes = append(runtimes, rt.GetKind()+"/"+rt.GetNamespace()+"/"+rt.GetName())
	}
	if strings.Join(runtimes, ",") != "BackupRuntime/keys/server,BackupRuntime/keys/tools" {
		t.Fatalf("frozen runtimes: %v", runtimes)
	}
	files, _, _ := unstructured.NestedSlice(catalog.RecoveryServices[0].Object, "spec", "files")
	if len(files) != 1 {
		t.Fatalf("the frozen service lost its files: %v", files)
	}

	// a cluster service cannot run a namespace's runtime
	put("clusterrecoveryservices", "ClusterRecoveryService", "", "server", service)
	profile["services"] = map[string]any{"store": map[string]any{"imageRef": "server"}}
	put("recoverytargetprofiles", "RecoveryTargetProfile", "keys", "drill", profile)
	if _, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg); err == nil || !strings.Contains(err.Error(), "runs a ClusterBackupRuntime") {
		t.Fatalf("a cluster service ran a namespace's runtime: %v", err)
	}
	// a cluster profile names no namespaced service
	if _, err := profileServices(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gv.String(), "kind": "ClusterRecoveryTargetProfile",
		"spec": map[string]any{"services": map[string]any{"store": map[string]any{"imageRef": "server", "kind": "RecoveryService"}}},
	}}); err == nil {
		t.Fatal("a cluster profile named a namespaced recovery service")
	}
}

// A RecoveryService's further containers run runtimes of their own: the catalog freezes each beside the server's, and
// one that is missing freezes nothing.
func TestFreezeCatalogKeepsTheRuntimesOfARecoveryServicesFurtherContainers(t *testing.T) {
	gv := sets.GroupVersion()
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	put := func(resource, kind, namespace, name string, spec map[string]any) {
		o := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": gv.String(), "kind": kind, "metadata": map[string]any{"name": name, "uid": "uid-" + kind + "-" + name, "generation": int64(1)}, "spec": spec,
		}}
		o.SetNamespace(namespace)
		if _, err := client.Resource(gv.WithResource(resource)).Namespace(namespace).Create(t.Context(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	ref := func(kind, name string) map[string]any { return map[string]any{"kind": kind, "name": name} }
	ds := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gv.String(), "kind": "DataSet", "metadata": map[string]any{"name": "state", "namespace": "keys", "uid": "uid-state", "generation": int64(1)},
		"spec": map[string]any{"procedureRef": ref("BackupProcedure", "state"), "subjectRef": map[string]any{"apiVersion": "v1", "kind": "ServiceAccount", "name": "reader"}},
	}}
	put("backupprocedures", "BackupProcedure", "keys", "state", map[string]any{
		"subjectTypes": []any{map[string]any{"apiVersion": "v1", "kind": "ServiceAccount"}}, "runtimeRef": ref("BackupRuntime", "tools"), "targetProfileRef": "drill",
		"actions": map[string]any{"capture": []any{map[string]any{"exec": []any{"capture"}}}, "restore": []any{map[string]any{"exec": []any{"restore"}}}, "verify": []any{map[string]any{"exec": []any{"verify"}}}},
	})
	put("recoverytargetprofiles", "RecoveryTargetProfile", "keys", "drill", map[string]any{"isolation": "private", "services": map[string]any{"api": map[string]any{"imageRef": "api", "kind": "RecoveryService"}}})
	put("backupruntimes", "BackupRuntime", "keys", "tools", map[string]any{"image": map[string]any{"digest": "tools"}})
	put("backupruntimes", "BackupRuntime", "keys", "api", map[string]any{"image": map[string]any{"digest": "api"}})
	put("recoveryservices", "RecoveryService", "keys", "api", map[string]any{
		"runtimeRef": ref("BackupRuntime", "api"), "port": int64(6443),
		"containers": []any{map[string]any{"name": "store", "runtimeRef": ref("ClusterBackupRuntime", "store")}},
	})
	c := Controller{Platform: client, Cluster: "cell"}
	reg, err := readRegistration(ds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg); err == nil || !strings.Contains(err.Error(), "store") {
		t.Fatalf("froze a catalog whose further container's runtime is missing: %v", err)
	}
	put("clusterbackupruntimes", "ClusterBackupRuntime", "", "store", map[string]any{"image": map[string]any{"digest": "store"}})
	catalog, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg)
	if err != nil {
		t.Fatal(err)
	}
	var runtimes []string
	for _, rt := range catalog.Runtimes {
		runtimes = append(runtimes, rt.GetKind()+"/"+rt.GetNamespace()+"/"+rt.GetName())
	}
	if strings.Join(runtimes, ",") != "BackupRuntime/keys/api,BackupRuntime/keys/tools,ClusterBackupRuntime//store" {
		t.Fatalf("frozen runtimes: %v", runtimes)
	}
}

// A prepare step's runtime is a recovery dependency of the capture like the restore steps' runtimes: the catalog freezes
// it, and a missing one freezes nothing.
func TestFreezeCatalogKeepsThePrepareStepsRuntime(t *testing.T) {
	gv := sets.GroupVersion()
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	create := func(resource, kind, namespace, name string, spec map[string]any) {
		o := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": gv.String(), "kind": kind, "metadata": map[string]any{"name": name, "uid": "uid-" + name, "generation": int64(1)}, "spec": spec,
		}}
		o.SetNamespace(namespace)
		if _, err := client.Resource(gv.WithResource(resource)).Namespace(namespace).Create(t.Context(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	ref := func(kind, name string) map[string]any { return map[string]any{"kind": kind, "name": name} }
	ds := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gv.String(), "kind": "DataSet", "metadata": map[string]any{"name": "raft", "namespace": "keys", "uid": "uid-raft", "generation": int64(1)},
		"spec": map[string]any{"procedureRef": ref("BackupProcedure", "raft"), "subjectRef": map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet", "name": "keys"}},
	}}
	create("backupprocedures", "BackupProcedure", "keys", "raft", map[string]any{
		"subjectTypes": []any{map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet"}}, "runtimeRef": ref("BackupRuntime", "server"), "targetProfileRef": "drill",
		"actions": map[string]any{
			"prepare": []any{map[string]any{"exec": []any{"unseal"}, "runtimeRef": ref("BackupRuntime", "unseal")}},
			"capture": []any{map[string]any{"exec": []any{"capture"}}}, "restore": []any{map[string]any{"exec": []any{"restore"}}}, "verify": []any{map[string]any{"exec": []any{"verify"}}},
		},
	})
	create("recoverytargetprofiles", "RecoveryTargetProfile", "keys", "drill", map[string]any{"isolation": "private"})
	create("backupruntimes", "BackupRuntime", "keys", "server", map[string]any{"image": map[string]any{"digest": "server"}})
	c := Controller{Platform: client, Cluster: "cell"}
	reg, err := readRegistration(ds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg); err == nil {
		t.Fatal("froze a catalog whose prepare step's runtime is missing")
	}
	create("backupruntimes", "BackupRuntime", "keys", "unseal", map[string]any{"image": map[string]any{"digest": "unseal"}})
	catalog, err := as(c, captureAPI).freezeCatalog(t.Context(), ds, reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Runtimes) != 2 || catalog.Runtimes[1].GetName() != "unseal" {
		t.Fatalf("frozen runtimes: %v", catalog.Runtimes)
	}
}
