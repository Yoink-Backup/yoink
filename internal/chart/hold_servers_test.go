package chart

import (
	"os"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// switchover.holdStoreServers renders into the hold's parameter object, one entry per declared store server.
func TestTheHoldListsTheDeclaredStoreServers(t *testing.T) {
	objects := render(t, "switchover.holdNamespaces={shop}", "switchover.holdStoreServers={shop/store/StatefulSet/db,shop/store/Deployment/api}")
	params := named(t, objects, "ConfigMap", "yoink-restore-hold")
	if dig(params, "data", "storeServers") != "shop/store/StatefulSet/db,shop/store/Deployment/api" {
		t.Fatalf("the parameters %v", params["data"])
	}
	if dig(named(t, render(t, "switchover.holdNamespaces={shop}"), "ConfigMap", "yoink-restore-hold"), "data", "storeServers") != "" {
		t.Fatal("a hold without declared store servers lists some")
	}
}

// TestAHeldNamespaceAdmitsOnlyItsDeclaredStoreServers: a held namespace still refuses every workload, except a store
// server that a DataSet declares and that carries the label naming that DataSet: the workload itself, the ReplicaSet
// of a declared Deployment and the Pods of either. A new workload without the label is refused, and so is a labelled
// one no DataSet declares and a declared one without its label, each refusal saying which half is missing. Skipped
// without the binaries.
func TestAHeldNamespaceAdmitsOnlyItsDeclaredStoreServers(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	objects := render(t, "switchover.holdNamespaces={shop}", "switchover.holdStoreServers={shop/store/StatefulSet/db,shop/store/Deployment/api}")
	config := apiServerConfig(t, assets)
	admin := as(t, config, "")
	ctx := t.Context()
	for _, ns := range []string{"yoink", "shop"} {
		if _, err := admin.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}).Create(ctx,
			&unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": ns}}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	resources := map[string]schema.GroupVersionResource{
		"ValidatingAdmissionPolicy":        {Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"},
		"ValidatingAdmissionPolicyBinding": {Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"},
		"ConfigMap":                        {Version: "v1", Resource: "configmaps"},
	}
	for _, h := range holdObjects {
		o := named(t, objects, h.kind, h.name)
		var r dynamic.ResourceInterface = admin.Resource(resources[h.kind])
		if ns, _ := dig(o, "metadata", "namespace").(string); ns != "" {
			r = admin.Resource(resources[h.kind]).Namespace(ns)
		}
		if _, err := r.Create(ctx, &unstructured.Unstructured{Object: o}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("the API server refuses %s: %v", h.kind, err)
		}
	}
	const (
		app         = "system:serviceaccount:argocd:argocd-application-controller"
		deployments = "system:serviceaccount:kube-system:deployment-controller"
		replicas    = "system:serviceaccount:kube-system:replicaset-controller"
		sets        = "system:serviceaccount:kube-system:statefulset-controller"
		label       = "yoink-backup.org/store-server"
	)
	gvr := map[string]schema.GroupVersionResource{
		"Deployment":  {Group: "apps", Version: "v1", Resource: "deployments"},
		"StatefulSet": {Group: "apps", Version: "v1", Resource: "statefulsets"},
		"ReplicaSet":  {Group: "apps", Version: "v1", Resource: "replicasets"},
		"Pod":         {Version: "v1", Resource: "pods"},
	}
	pod := object{"containers": []any{object{"name": "c", "image": "registry.example.com/app@sha256:" + strings.Repeat("1", 64)}}}
	build := func(kind, name, store string, owner object) *unstructured.Unstructured {
		// the label is on the pod template (a workload) or on the Pod itself, as every chart can set it; a workload's
		// own metadata carries only what its chart gives it
		labels := object{"app": name}
		if store != "" {
			labels[label] = store
		}
		meta := object{"name": name, "namespace": "shop", "labels": object{"app": name}}
		if kind == "Pod" {
			meta["labels"] = labels
		}
		if owner != nil {
			meta["ownerReferences"] = []any{owner}
		}
		template := object{"metadata": object{"labels": labels}, "spec": pod}
		selector := object{"matchLabels": object{"app": name}}
		switch kind {
		case "Deployment", "ReplicaSet":
			return &unstructured.Unstructured{Object: object{"apiVersion": "apps/v1", "kind": kind, "metadata": meta, "spec": object{"selector": selector, "template": template}}}
		case "StatefulSet":
			return &unstructured.Unstructured{Object: object{"apiVersion": "apps/v1", "kind": kind, "metadata": meta, "spec": object{"selector": selector, "serviceName": name, "template": template}}}
		}
		return &unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": pod}}
	}
	ownedBy := func(kind, name string) object {
		return object{"apiVersion": "apps/v1", "kind": kind, "name": name, "uid": "00000000-0000-0000-0000-000000000001", "controller": true}
	}
	create := func(user string, o *unstructured.Unstructured) error {
		_, err := as(t, config, user).Resource(gvr[o.GetKind()]).Namespace("shop").Create(ctx, o, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for create(app, build("Deployment", "w", "", nil)) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the hold refused no app Deployment")
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Kubernetes identifies the managing workload by controller=true, independent of reference order.
	multiOwnerPod := build("Pod", "db-0", "store", ownedBy("StatefulSet", "db"))
	controller := multiOwnerPod.GetOwnerReferences()[0]
	multiOwnerPod.SetOwnerReferences([]metav1.OwnerReference{
		{APIVersion: "v1", Kind: "ConfigMap", Name: "inventory", UID: "00000000-0000-0000-0000-000000000002"},
		controller,
	})
	for _, c := range []struct {
		name string
		user string
		o    *unstructured.Unstructured
		want string // the refusal's words, empty when admitted
	}{
		{"a new workload without the label", app, build("Deployment", "w", "", nil), "is held"},
		{"a labelled workload no DataSet declares", app, build("Deployment", "cache", "store", nil), "declares no store server Deployment cache"},
		{"a declared store server without its label", app, build("Deployment", "api", "", nil), "lacks the label yoink-backup.org/store-server"},
		{"a declared store server labelled for another DataSet", app, build("Deployment", "api", "other", nil), "declares no store server Deployment api"},
		{"a declared, labelled Deployment", app, build("Deployment", "api", "store", nil), ""},
		{"a declared, labelled StatefulSet", app, build("StatefulSet", "db", "store", nil), ""},
		{"the ReplicaSet of a declared Deployment", deployments, build("ReplicaSet", "api-7d9f", "store", ownedBy("Deployment", "api")), ""},
		{"a Pod of a declared Deployment", replicas, build("Pod", "api-7d9f-x2", "store", ownedBy("ReplicaSet", "api-7d9f")), ""},
		{"a store Pod with another owner before its controller", sets, multiOwnerPod, ""},
		{"a Pod of a declared StatefulSet", sets, build("Pod", "db-0", "store", ownedBy("StatefulSet", "db")), ""},
		{"a labelled Pod of another workload", replicas, build("Pod", "cache-5c-x1", "store", ownedBy("ReplicaSet", "cache-5c")), "is held"},
	} {
		err := create(c.user, c.o)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && err == nil:
			t.Errorf("%s: admitted", c.name)
		case c.want != "" && !strings.Contains(err.Error(), c.want):
			t.Errorf("%s: the refusal does not say %q: %v", c.name, c.want, err)
		}
	}
}

// switchover.holdWaitingDataSets renders into the hold's parameter object: the data sets whose store servers wait for
// the data step's release.
func TestTheHoldListsTheWaitingDataSets(t *testing.T) {
	objects := render(t, "switchover.holdNamespaces={shop}", "switchover.holdStoreServers={shop/states/Deployment/web}",
		"switchover.holdWaitingDataSets={shop/states}")
	if got := dig(named(t, objects, "ConfigMap", "yoink-restore-hold"), "data", "waitingDataSets"); got != "shop/states" {
		t.Fatalf("the waiting data sets %v", got)
	}
	if got := dig(named(t, render(t, "switchover.holdNamespaces={shop}"), "ConfigMap", "yoink-restore-hold"), "data", "waitingDataSets"); got != "" {
		t.Fatalf("a hold without waiting data sets lists %v", got)
	}
}

// TestAWaitingStoreServerStartsOnlyOnceReleased: the store server of a waiting data set is admitted with its
// ReplicaSet, so that its controllers keep trying, but its Pods are refused until the namespace's annotation
// yoink-backup.org/store-servers-released names the data set, which a data step sets once the pairs the data set's pair
// comes after are restored. Another data set's store server starts at once. Skipped without the binaries.
func TestAWaitingStoreServerStartsOnlyOnceReleased(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	objects := render(t, "switchover.holdNamespaces={shop}",
		"switchover.holdStoreServers={shop/states/Deployment/web,shop/store/StatefulSet/db}", "switchover.holdWaitingDataSets={shop/states}")
	config := apiServerConfig(t, assets)
	admin := as(t, config, "")
	ctx := t.Context()
	namespaces := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	for _, ns := range []string{"yoink", "shop"} {
		if _, err := admin.Resource(namespaces).Create(ctx,
			&unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": ns}}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	resources := map[string]schema.GroupVersionResource{
		"ValidatingAdmissionPolicy":        {Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"},
		"ValidatingAdmissionPolicyBinding": {Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"},
		"ConfigMap":                        {Version: "v1", Resource: "configmaps"},
	}
	for _, h := range holdObjects {
		o := named(t, objects, h.kind, h.name)
		var r dynamic.ResourceInterface = admin.Resource(resources[h.kind])
		if ns, _ := dig(o, "metadata", "namespace").(string); ns != "" {
			r = admin.Resource(resources[h.kind]).Namespace(ns)
		}
		if _, err := r.Create(ctx, &unstructured.Unstructured{Object: o}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("the API server refuses %s: %v", h.kind, err)
		}
	}
	const (
		app      = "system:serviceaccount:argocd:argocd-application-controller"
		replicas = "system:serviceaccount:kube-system:replicaset-controller"
		sets     = "system:serviceaccount:kube-system:statefulset-controller"
		label    = "yoink-backup.org/store-server"
	)
	gvr := map[string]schema.GroupVersionResource{
		"Deployment": {Group: "apps", Version: "v1", Resource: "deployments"},
		"ReplicaSet": {Group: "apps", Version: "v1", Resource: "replicasets"},
		"Pod":        {Version: "v1", Resource: "pods"},
	}
	pod := object{"containers": []any{object{"name": "c", "image": "registry.example.com/app@sha256:" + strings.Repeat("1", 64)}}}
	ownedBy := func(kind, name string) []any {
		return []any{object{"apiVersion": "apps/v1", "kind": kind, "name": name, "uid": "00000000-0000-0000-0000-000000000001", "controller": true}}
	}
	labels := object{"app": "web", label: "states"}
	web := &unstructured.Unstructured{Object: object{"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": object{"name": "web", "namespace": "shop"},
		"spec":     object{"selector": object{"matchLabels": object{"app": "web"}}, "template": object{"metadata": object{"labels": labels}, "spec": pod}}}}
	webSet := &unstructured.Unstructured{Object: object{"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"metadata": object{"name": "web-7d9f", "namespace": "shop", "ownerReferences": ownedBy("Deployment", "web")},
		"spec":     object{"selector": object{"matchLabels": object{"app": "web"}}, "template": object{"metadata": object{"labels": labels}, "spec": pod}}}}
	webPod := &unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": "web-7d9f-x2", "namespace": "shop", "labels": labels, "ownerReferences": ownedBy("ReplicaSet", "web-7d9f")}, "spec": pod}}
	dbPod := &unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": "db-0", "namespace": "shop", "labels": object{"app": "db", label: "store"}, "ownerReferences": ownedBy("StatefulSet", "db")}, "spec": pod}}
	create := func(user string, o *unstructured.Unstructured) error {
		_, err := as(t, config, user).Resource(gvr[o.GetKind()]).Namespace("shop").Create(ctx, o, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for create(replicas, webPod) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the hold refused no Pod of the waiting store server")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := create(replicas, webPod); err == nil || !strings.Contains(err.Error(), "waits") ||
		!strings.Contains(err.Error(), "yoink-backup.org/store-servers-released") {
		t.Fatalf("the waiting store server's Pod: %v", err)
	}
	for _, c := range []struct {
		user string
		o    *unstructured.Unstructured
	}{{app, web}, {"system:serviceaccount:kube-system:deployment-controller", webSet}, {sets, dbPod}} {
		if err := create(c.user, c.o); err != nil {
			t.Fatalf("%s %s: refused: %v", c.o.GetKind(), c.o.GetName(), err)
		}
	}
	shop, err := admin.Resource(namespaces).Get(ctx, "shop", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	shop.SetAnnotations(map[string]string{"yoink-backup.org/store-servers-released": "other,states"})
	if _, err := admin.Resource(namespaces).Update(ctx, shop, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for err := create(replicas, webPod); err != nil; err = create(replicas, webPod) {
		if time.Now().After(deadline) {
			t.Fatalf("the released store server's Pod: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
