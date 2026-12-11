package chart

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// holdObjects are what switchover.holdNamespaces renders: the static policy, its binding and its parameter object.
var holdObjects = []struct{ kind, name string }{
	{"ValidatingAdmissionPolicy", "yoink-restore-hold"},
	{"ValidatingAdmissionPolicyBinding", "yoink-restore-hold"},
	{"ConfigMap", "yoink-restore-hold"},
}

// The chart holds the writers of switchover.holdNamespaces with the static policy files/policies/restore-hold.yaml,
// unchanged, and its parameter object, which names the namespaces and the coordinator's accounts; without the value
// it renders none of them.
func TestTheHoldRendersThePolicyItsBindingAndItsParameters(t *testing.T) {
	for _, o := range render(t) {
		if dig(o, "metadata", "name") == "yoink-restore-hold" {
			t.Fatalf("the chart renders %s yoink-restore-hold without held namespaces", o["kind"])
		}
	}
	objects := render(t, "switchover.holdNamespaces={shop,billing}")
	for _, h := range holdObjects {
		named(t, objects, h.kind, h.name)
	}
	params := named(t, objects, "ConfigMap", "yoink-restore-hold")
	if dig(params, "metadata", "namespace") != "yoink" || dig(params, "data", "namespaces") != "shop,billing" ||
		dig(params, "data", "workloadWriters") != "system:serviceaccount:yoink:yoink-coordinator,system:serviceaccount:kube-system:job-controller,system:serviceaccount:kube-system:generic-garbage-collector" ||
		dig(params, "data", "podAccounts") != "yoink-step,yoink-prepare,yoink-seal,yoink-fetch,yoink-target" {
		t.Fatalf("the parameters %v", params["data"])
	}
	binding := named(t, objects, "ValidatingAdmissionPolicyBinding", "yoink-restore-hold")
	if dig(binding, "spec", "paramRef", "namespace") != "yoink" || dig(binding, "spec", "paramRef", "parameterNotFoundAction") != "Allow" {
		t.Fatalf("the binding %v", binding["spec"])
	}
	raw, err := os.ReadFile(chartDir + "/files/policies/restore-hold.yaml")
	if err != nil || !strings.Contains(string(raw), "name: yoink-restore-hold") || strings.Contains(string(raw), "{{") {
		t.Fatalf("the static policy file: %v", err)
	}
}

// TestAHeldNamespaceTakesOnlyYoinksWorkloads: in a namespace the hold names, an app's Deployment, Job and Pod are
// refused, naming the hold and its release, while the coordinator's Jobs and the job controller's Pods of its step
// accounts pass, and deletes stay allowed; another namespace is untouched, and so is every namespace without the
// parameter object. Skipped without the binaries.
func TestAHeldNamespaceTakesOnlyYoinksWorkloads(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	objects := render(t, "switchover.holdNamespaces={shop}")
	config := apiServerConfig(t, assets)
	admin := as(t, config, "")
	ctx := t.Context()
	namespaces := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	for _, ns := range []string{"yoink", "shop", "other"} {
		if _, err := admin.Resource(namespaces).Create(ctx, &unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Namespace",
			"metadata": object{"name": ns}}}, metav1.CreateOptions{}); err != nil {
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
	deployments := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	jobs := schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podSpec := func(account string) object {
		return object{"serviceAccountName": account, "restartPolicy": "OnFailure",
			"containers": []any{object{"name": "c", "image": "registry.example.com/app@sha256:" + strings.Repeat("1", 64)}}}
	}
	workload := func(gvr schema.GroupVersionResource, namespace, account string) *unstructured.Unstructured {
		meta := object{"name": "w", "namespace": namespace}
		template := object{"metadata": object{"labels": object{"app": "w"}}, "spec": podSpec(account)}
		switch gvr {
		case deployments:
			template["spec"].(object)["restartPolicy"] = "Always"
			return &unstructured.Unstructured{Object: object{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": meta,
				"spec": object{"selector": object{"matchLabels": object{"app": "w"}}, "template": template}}}
		case jobs:
			return &unstructured.Unstructured{Object: object{"apiVersion": "batch/v1", "kind": "Job", "metadata": meta, "spec": object{"template": template}}}
		}
		return &unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": podSpec(account)}}
	}
	const (
		app         = "system:serviceaccount:argocd:argocd-application-controller"
		coordinator = "system:serviceaccount:yoink:yoink-coordinator"
		jobs_       = "system:serviceaccount:kube-system:job-controller"
		replicas    = "system:serviceaccount:kube-system:replicaset-controller"
	)
	create := func(user string, gvr schema.GroupVersionResource, namespace, account string) error {
		_, err := as(t, config, user).Resource(gvr).Namespace(namespace).Create(ctx, workload(gvr, namespace, account), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}
	// the API server takes a new policy into effect within seconds
	deadline := time.Now().Add(30 * time.Second)
	for create(app, deployments, "shop", "default") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the hold refused no app Deployment")
		}
		time.Sleep(200 * time.Millisecond)
	}
	err := create(app, deployments, "shop", "default")
	if !strings.Contains(err.Error(), "shop is held") || !strings.Contains(err.Error(), "switchover.holdNamespaces") {
		t.Errorf("the refusal names neither the hold nor its release: %v", err)
	}
	for _, c := range []struct {
		name               string
		user               string
		gvr                schema.GroupVersionResource
		namespace, account string
		ok                 bool
	}{
		{"an app's Job", app, jobs, "shop", "default", false},
		{"an app's Pod", replicas, pods, "shop", "default", false},
		{"an app's Pod as a step account by a Deployment", app, deployments, "shop", "yoink-step", false},
		{"a Restore's Job", coordinator, jobs, "shop", "yoink-step", true},
		{"a fetch Job", coordinator, jobs, "shop", "yoink-fetch", true},
		{"a step's Pod", jobs_, pods, "shop", "yoink-step", true},
		{"an import's fetch Pod", jobs_, pods, "shop", "yoink-fetch", true},
		{"a target service's Pod", coordinator, pods, "shop", "yoink-target", true},
		{"an app's Deployment elsewhere", app, deployments, "other", "default", true},
		{"an app's Pod elsewhere", replicas, pods, "other", "default", true},
	} {
		err := create(c.user, c.gvr, c.namespace, c.account)
		if c.ok && err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: admitted", c.name)
		}
	}
	// without the parameter object the policy holds nothing
	if err := admin.Resource(resources["ConfigMap"]).Namespace("yoink").Delete(ctx, "yoink-restore-hold", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for create(app, deployments, "shop", "default") != nil {
		if time.Now().After(deadline) {
			t.Fatal("the hold refuses without its parameter object")
		}
		time.Sleep(200 * time.Millisecond)
	}
	// a delete stays allowed: an app's workload made before the hold goes while it holds
	if _, err := admin.Resource(deployments).Namespace("shop").Create(ctx, workload(deployments, "shop", "default"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Resource(resources["ConfigMap"]).Namespace("yoink").Create(ctx, &unstructured.Unstructured{Object: named(t, objects, "ConfigMap", "yoink-restore-hold")}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for create(app, deployments, "shop", "default") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the hold does not return with its parameter object")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := as(t, config, app).Resource(deployments).Namespace("shop").Delete(ctx, "w", metav1.DeleteOptions{}); err != nil {
		t.Errorf("a delete in a held namespace: %v", err)
	}
}

// as is a client that acts as user (the administrator when empty), as the API server's impersonation lets it.
func as(t *testing.T, config *rest.Config, user string) dynamic.Interface {
	t.Helper()
	c := rest.CopyConfig(config)
	if user != "" {
		// RBAC lets the impersonated user do anything; only admission tells them apart
		c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters", "system:authenticated"}}
	}
	client, err := dynamic.NewForConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// coordinatorArgs are the arguments of the coordinator's container.
func coordinatorArgs(t *testing.T, objects []object) []any {
	t.Helper()
	args, _ := dig(named(t, objects, "Deployment", "yoink-coordinator"), "spec", "template", "spec", "containers", 0, "args").([]any)
	return args
}

// The coordinator reads the restore hold's parameter object where the chart renders it, in the release's namespace,
// not in its journal's.
func TestTheCoordinatorReadsTheRestoreHoldWhereTheChartRendersIt(t *testing.T) {
	objects := render(t, "switchover.holdNamespaces={shop}")
	params := named(t, objects, "ConfigMap", "yoink-restore-hold")
	want := "--restore-hold-namespace=" + dig(params, "metadata", "namespace").(string)
	if args := coordinatorArgs(t, objects); !slices.Contains(args, any(want)) {
		t.Fatalf("the coordinator's arguments %v lack %s", args, want)
	}
}

// switchover.drillTarget declares the cluster a drill target: the ConfigMap yoink-drill-target in the release's
// namespace names the cluster, which a switchover rerun reads, and the coordinator runs with --drill-target, which lets
// an into replace what a held store holds. Without the value the chart renders neither.
func TestADrillTargetDeclaresItselfWithItsClusterName(t *testing.T) {
	objects := render(t)
	for _, o := range objects {
		if dig(o, "metadata", "name") == "yoink-drill-target" {
			t.Fatal("the chart declares a drill target without switchover.drillTarget")
		}
	}
	if slices.Contains(coordinatorArgs(t, objects), any("--drill-target")) {
		t.Fatal("the coordinator runs as a drill target without switchover.drillTarget")
	}
	objects = render(t, "switchover.drillTarget=true")
	declared := named(t, objects, "ConfigMap", "yoink-drill-target")
	if dig(declared, "metadata", "namespace") != "yoink" || dig(declared, "data", "cluster") != "lab" {
		t.Fatalf("the declaration %v", declared)
	}
	if !slices.Contains(coordinatorArgs(t, objects), any("--drill-target")) {
		t.Fatalf("the coordinator's arguments %v lack --drill-target", coordinatorArgs(t, objects))
	}
}
