package chart

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// valuesFile writes values into a file of the test's own and returns the arguments that pass it to render.
func valuesFile(t *testing.T, values string) []string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(path, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{"-f", path}
}

func webObjects(objects []object) []object {
	var web []object
	for _, o := range objects {
		name, _ := dig(o, "metadata", "name").(string)
		if strings.HasPrefix(name, "backup-web") || name == "yoink-fleet" || name == "console" {
			web = append(web, o)
		}
	}
	return web
}

func strs(v any) []string {
	var out []string
	for _, s := range v.([]any) {
		out = append(out, s.(string))
	}
	return out
}

// TestTheConsoleRunsInANamespaceOfItsOwn: web.namespace puts every object of the console into a namespace the chart
// creates, apart from the platform's components; without it they stay in the release's namespace.
func TestTheConsoleRunsInANamespaceOfItsOwn(t *testing.T) {
	objects := render(t, "web.namespace=yoink-web")
	ns := named(t, objects, "Namespace", "yoink-web")
	if dig(ns, "metadata", "labels", "pod-security.kubernetes.io/enforce") != "restricted" {
		t.Fatalf("the console's namespace enforces no restricted Pod Security: %v", ns)
	}
	web := webObjects(objects)
	if len(web) < 5 {
		t.Fatalf("only %d objects of the console", len(web))
	}
	for _, o := range web {
		if dig(o, "metadata", "namespace") != "yoink-web" {
			t.Errorf("%s %s outside the console's namespace", o["kind"], dig(o, "metadata", "name"))
		}
	}

	for _, o := range webObjects(render(t)) {
		if ns := dig(o, "metadata", "namespace"); ns != nil {
			t.Errorf("%s %s in %v without web.namespace", o["kind"], dig(o, "metadata", "name"), ns)
		}
	}
	for _, o := range render(t) {
		if o["kind"] == "Namespace" && dig(o, "metadata", "name") != "yoink-journal" {
			t.Errorf("namespace %v without web.namespace", dig(o, "metadata", "name"))
		}
	}
}

// TestTheFleetConsoleReadsItsInventory: web.fleet serves several clusters from one console, whose inventory the chart
// writes from web.fleet.clusters with the fleet's kubeconfig context names and log exploration filled in where an entry
// has none of its own.
func TestTheFleetConsoleReadsItsInventory(t *testing.T) {
	objects := render(t, valuesFile(t, `web:
  fleet:
    enabled: true
    kubeContextFormat: ops-%s
    logExplore: {origin: https://grafana.example.com, dataSource: logs}
    clusters:
      - {name: alpha, server: "https://alpha.example.com:6443", caData: YWxwaGE=}
      - name: beta
        server: "https://beta.example.com:6443"
        caData: YmV0YQ==
        kubeContext: beta-admin
        logExplore: {origin: https://logs.example.com, dataSource: beta}
`)...)
	var inventory []map[string]any
	data := dig(named(t, objects, "ConfigMap", "yoink-fleet"), "data", "clusters.json").(string)
	if err := json.Unmarshal([]byte(data), &inventory); err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{
		{"name": "alpha", "server": "https://alpha.example.com:6443", "caData": "YWxwaGE=", "kubeContext": "ops-alpha",
			"logExplore": map[string]any{"origin": "https://grafana.example.com", "dataSource": "logs"}},
		{"name": "beta", "server": "https://beta.example.com:6443", "caData": "YmV0YQ==", "kubeContext": "beta-admin",
			"logExplore": map[string]any{"origin": "https://logs.example.com", "dataSource": "beta"}},
	}
	got, _ := json.Marshal(inventory)
	wanted, _ := json.Marshal(want)
	if string(got) != string(wanted) {
		t.Fatalf("inventory\n%s\nwant\n%s", got, wanted)
	}

	deployment := named(t, objects, "Deployment", "backup-web")
	pod := dig(deployment, "spec", "template", "spec")
	args := strs(dig(pod, "containers", 0, "args"))
	if !slices.Contains(args, "--fleet=/etc/yoink/clusters.json") || slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--cluster") }) {
		t.Fatalf("fleet console args %q", args)
	}
	if dig(deployment, "spec", "template", "metadata", "annotations", "checksum/fleet") == nil {
		t.Fatal("a changed inventory restarts no console")
	}
	var mounts []string
	for _, m := range dig(pod, "containers", 0, "volumeMounts").([]any) {
		mounts = append(mounts, dig(m, "name").(string)+"="+dig(m, "mountPath").(string))
	}
	if !slices.Contains(mounts, "fleet=/etc/yoink") || slices.Contains(mounts, "kube-ca=/etc/yoink/kubernetes") {
		t.Fatalf("fleet console mounts %q", mounts)
	}
}

// TestAFleetWithoutClustersFails: a fleet console without an inventory serves nothing, so it fails the render.
func TestAFleetWithoutClustersFails(t *testing.T) {
	args := append([]string{"template", "yoink", chartDir, "--kube-version", kubeVersion, "-f", chartDir + "/ci/example-values.yaml"},
		valuesFile(t, "web: {fleet: {enabled: true, clusters: []}}")...)
	out, err := exec.Command(helm(t), args...).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "web.fleet.clusters") {
		t.Fatalf("rendered a fleet without clusters: %v %s", err, out)
	}
}

// TestTheConsolesServiceAndIngressNames: web.service.name names the Service the ingress and other proxies reach, and
// web.ingress.name the Ingress, so a hosting can put a further ingress of its own beside it.
func TestTheConsolesServiceAndIngressNames(t *testing.T) {
	objects := render(t, "web.service.name=console", "web.ingress.enabled=true", "web.ingress.name=console-browser",
		"web.ingress.host=console.example.com")
	named(t, objects, "Service", "console")
	ingress := named(t, objects, "Ingress", "console-browser")
	if backend := dig(ingress, "spec", "rules", 0, "http", "paths", 0, "backend", "service", "name"); backend != "console" {
		t.Fatalf("the ingress reaches %v", backend)
	}
	objects = render(t, "web.ingress.enabled=true", "web.ingress.host=console.example.com")
	named(t, objects, "Service", "backup-web")
	named(t, objects, "Ingress", "backup-web")
}

// TestTheConsoleReadsItsConfirmationKey: web.confirmationKeySecret mounts the hosting's Secret, whose key every replica
// signs the confirmations of the actions of two calls with; without it the chart mounts none.
func TestTheConsoleReadsItsConfirmationKey(t *testing.T) {
	deployment := func(objects []object) (args []string, secrets []string) {
		d := named(t, objects, "Deployment", "backup-web")
		container := dig(d, "spec", "template", "spec", "containers").([]any)[0]
		args = strs(dig(container, "args"))
		for _, v := range dig(d, "spec", "template", "spec", "volumes").([]any) {
			if name, ok := dig(v, "secret", "secretName").(string); ok {
				secrets = append(secrets, name)
			}
		}
		return args, secrets
	}
	args, secrets := deployment(render(t, "web.enableJobs=true", "web.confirmationKeySecret=console-confirmations"))
	if !slices.Contains(args, "--confirmation-key=/etc/yoink-confirmation/key") || !slices.Equal(secrets, []string{"console-confirmations"}) {
		t.Errorf("%v %v", args, secrets)
	}
	args, secrets = deployment(render(t, "web.enableJobs=true"))
	if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--confirmation-key") }) || len(secrets) != 0 {
		t.Errorf("%v %v", args, secrets)
	}
}
