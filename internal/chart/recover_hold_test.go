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
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// The chart always ships the static policy files/policies/recover-hold.yaml, unchanged, and its binding, which selects
// the coordinator's parameter objects in its journal namespace by the label the coordinator writes
// (coordinator.LabelRecoverHold, api.Key("recover-hold")).
func TestTheRecoverHoldRendersThePolicyAndItsBinding(t *testing.T) {
	objects := render(t)
	named(t, objects, "ValidatingAdmissionPolicy", "yoink-recover-hold")
	binding := named(t, objects, "ValidatingAdmissionPolicyBinding", "yoink-recover-hold")
	if dig(binding, "spec", "paramRef", "namespace") != "yoink-journal" || dig(binding, "spec", "paramRef", "parameterNotFoundAction") != "Allow" ||
		dig(binding, "spec", "paramRef", "selector", "matchLabels", api.Key("recover-hold")) != "true" {
		t.Fatalf("the binding %v", binding["spec"])
	}
	raw, err := os.ReadFile(chartDir + "/files/policies/recover-hold.yaml")
	if err != nil || !strings.Contains(string(raw), "name: yoink-recover-hold") || strings.Contains(string(raw), "{{") {
		t.Fatalf("the static policy file: %v", err)
	}
}

// TestARecoverHoldKeepsItsStoppedWorkloadsStopped: while a recover's parameter object exists, scaling a stopped
// workload above 0 (through the workload or its scale subresource) or changing its Pod template is refused, naming the
// Restore, while scaling it to 0, other workloads and other namespaces stay as they were, and so does everything once
// the parameter object is gone. Skipped without the binaries.
func TestARecoverHoldKeepsItsStoppedWorkloadsStopped(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	objects := render(t)
	config := apiServerConfig(t, assets)
	admin := as(t, config, "")
	ctx := t.Context()
	namespaces := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	for _, ns := range []string{"yoink-journal", "shop", "other"} {
		if _, err := admin.Resource(namespaces).Create(ctx, &unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "Namespace",
			"metadata": object{"name": ns}}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	policies := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}
	bindings := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}
	configMaps := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	deployments := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	for gvr, kind := range map[schema.GroupVersionResource]string{policies: "ValidatingAdmissionPolicy", bindings: "ValidatingAdmissionPolicyBinding"} {
		if _, err := admin.Resource(gvr).Create(ctx, &unstructured.Unstructured{Object: named(t, objects, kind, "yoink-recover-hold")}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("the API server refuses %s: %v", kind, err)
		}
	}
	workload := func(namespace, name string, replicas int64) {
		t.Helper()
		d := &unstructured.Unstructured{Object: object{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": object{"name": name, "namespace": namespace},
			"spec": object{"replicas": replicas, "selector": object{"matchLabels": object{"app": name}}, "template": object{"metadata": object{"labels": object{"app": name}},
				"spec": object{"containers": []any{object{"name": "c", "image": "registry.example.com/app@sha256:" + strings.Repeat("1", 64)}}}}}}}
		if _, err := admin.Resource(deployments).Namespace(namespace).Create(ctx, d, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	workload("shop", "writer", 0)
	workload("shop", "reader", 0)
	workload("other", "writer", 0)
	hold := &unstructured.Unstructured{Object: object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": "yk-recover-hold", "namespace": "yoink-journal", "labels": object{"yoink-backup.org/recover-hold": "true"}},
		"data":     object{"namespace": "shop", "workloads": "Deployment/writer,Deployment/gone", "restore": "shop/orders-recover"}}}
	if _, err := admin.Resource(configMaps).Namespace("yoink-journal").Create(ctx, hold, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	scale := func(namespace, name string, replicas int64) error {
		d, err := admin.Resource(deployments).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		_ = unstructured.SetNestedField(d.Object, replicas, "spec", "replicas")
		_, err = admin.Resource(deployments).Namespace(namespace).Update(ctx, d, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}
	scaleSub := func(namespace, name string, replicas int64) error {
		s, err := admin.Resource(deployments).Namespace(namespace).Get(ctx, name, metav1.GetOptions{}, "scale")
		if err != nil {
			return err
		}
		_ = unstructured.SetNestedField(s.Object, replicas, "spec", "replicas")
		_, err = admin.Resource(deployments).Namespace(namespace).Update(ctx, s, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}, "scale")
		return err
	}
	rollout := func(namespace, name string) error {
		d, err := admin.Resource(deployments).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		_ = unstructured.SetNestedField(d.Object, "now", "spec", "template", "metadata", "annotations", "kubectl.kubernetes.io/restartedAt")
		_, err = admin.Resource(deployments).Namespace(namespace).Update(ctx, d, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}
	// a held workload that was deleted, created again, as Argo CD's self-heal or a sync with replace does (dry run)
	recreate := func(namespace, name string, replicas int64) error {
		d := &unstructured.Unstructured{Object: object{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": object{"name": name, "namespace": namespace},
			"spec": object{"replicas": replicas, "selector": object{"matchLabels": object{"app": name}}, "template": object{"metadata": object{"labels": object{"app": name}},
				"spec": object{"containers": []any{object{"name": "c", "image": "registry.example.com/app@sha256:" + strings.Repeat("1", 64)}}}}}}}
		_, err := admin.Resource(deployments).Namespace(namespace).Create(ctx, d, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}
	// the API server takes a new policy into effect within seconds
	deadline := time.Now().Add(30 * time.Second)
	for scale("shop", "writer", 2) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the hold refused no scale-up of the stopped writer")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := scale("shop", "writer", 2); !strings.Contains(err.Error(), "Restore shop/orders-recover") || !strings.Contains(err.Error(), "Deployment writer") {
		t.Errorf("the refusal names neither the Restore nor the workload: %v", err)
	}
	if err := rollout("shop", "writer"); err == nil || !strings.Contains(err.Error(), "Restore shop/orders-recover") || !strings.Contains(err.Error(), "its Pod template does not change until the recover ends") {
		t.Errorf("a rollout refusal must identify the hold: %v", err)
	}
	for _, c := range []struct {
		name string
		err  error
		ok   bool
	}{
		{"a scale-up through the scale subresource", scaleSub("shop", "writer", 1), false},
		{"keeping it at 0", scale("shop", "writer", 0), true},
		{"scaling it to 0 through the subresource", scaleSub("shop", "writer", 0), true},
		{"another workload of the namespace", scale("shop", "reader", 2), true},
		{"a writer of the same name elsewhere", scale("other", "writer", 2), true},
		// a stopped writer that was deleted, created again
		{"a deleted stopped writer created again above 0", recreate("shop", "gone", 2), false},
		{"a deleted stopped writer created again at 0", recreate("shop", "gone", 0), true},
	} {
		if c.ok && c.err != nil {
			t.Errorf("%s: refused: %v", c.name, c.err)
		}
		if !c.ok && c.err == nil {
			t.Errorf("%s: admitted", c.name)
		}
	}
	// once the recover ended, its parameter object is gone and the writer starts again
	if err := admin.Resource(configMaps).Namespace("yoink-journal").Delete(ctx, "yk-recover-hold", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for scale("shop", "writer", 2) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the hold refuses without its parameter object")
		}
		time.Sleep(200 * time.Millisecond)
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
