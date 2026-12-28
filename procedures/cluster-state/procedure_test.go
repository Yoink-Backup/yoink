// Package clusterstate_test runs the procedure cluster-state (the chart's recipe cluster-state) in the images its runtimes declare: two
// throwaway API servers, each the upstream kube-apiserver with the upstream etcd in its network namespace as the
// procedure's recovery service runs them, and cluster_state.py in the upstream Python image restoring a seed into the
// first, capturing it, restoring that point into the second, verifying it there and taking its pauses back. It runs only
// with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another docker-compatible CLI, such as
// podman. The check that the recipe embeds the script runs always.
package clusterstate_test

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

type document struct {
	Kind     string
	Metadata struct {
		Name string
	}
	Spec json.RawMessage
}

// manifests are the objects of the chart's recipe cluster-state.
func manifests(t *testing.T) []document {
	t.Helper()
	var docs []document
	for _, o := range recipe.Objects(t, "cluster-state") {
		spec, err := json.Marshal(o.Object["spec"])
		if err != nil {
			t.Fatal(err)
		}
		d := document{Kind: o.GetKind(), Spec: spec}
		d.Metadata.Name = o.GetName()
		docs = append(docs, d)
	}
	return docs
}

type runtimeSpec struct {
	Image struct {
		Digest  string `json:"digest"`
		Sources []struct {
			Registry string `json:"registry"`
		} `json:"sources"`
	} `json:"image"`
	Files struct {
		Items map[string]string `json:"items"`
	} `json:"files"`
	Capabilities []string `json:"capabilities"`
}

func runtime(t *testing.T, name string) runtimeSpec {
	t.Helper()
	for _, d := range manifests(t) {
		if d.Kind == "ClusterBackupRuntime" && d.Metadata.Name == name {
			var spec runtimeSpec
			if err := json.Unmarshal(d.Spec, &spec); err != nil {
				t.Fatal(err)
			}
			return spec
		}
	}
	t.Fatalf("the recipe cluster-state has no runtime %s", name)
	return runtimeSpec{}
}

func (r runtimeSpec) ref() string { return r.Image.Sources[0].Registry + "@" + r.Image.Digest }

func TestTheRecipeEmbedsTheScriptAndThePolicies(t *testing.T) {
	items := runtime(t, "cluster-state").Files.Items
	script, err := os.ReadFile("cluster_state.py")
	if err != nil {
		t.Fatal(err)
	}
	if items["cluster_state.py"] != string(script) {
		t.Fatal("the recipe cluster-state embeds another cluster_state.py: copy the script into the runtime cluster-state's files")
	}
	policies, err := filepath.Glob("policies/*.json")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"cluster_state.py": true}
	for _, path := range policies {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name := "policy-" + filepath.Base(path)
		want[name] = true
		if items[name] != string(data) {
			t.Fatalf("the recipe cluster-state embeds another %s: copy %s into the runtime cluster-state's files", name, path)
		}
	}
	for name := range items {
		if !want[name] {
			t.Fatalf("the runtime cluster-state's file %s has no source in this directory", name)
		}
	}
}

// A point restores with the script it froze unless the runtime declares that image replaced, so a fix of the script,
// such as of what a restore leaves out, reaches the points taken before it only through the recipe's replaces.
func TestAPointFrozenWithAnEarlierScriptRestoresWithTodays(t *testing.T) {
	var current *unstructured.Unstructured
	for _, o := range recipe.Objects(t, "cluster-state") {
		if o.GetKind() == "ClusterBackupRuntime" && o.GetName() == "cluster-state" {
			current = o
		}
	}
	// as the cluster's object has them
	current.SetUID("live")
	current.SetGeneration(1)
	earlier := current.DeepCopy()
	unstructured.RemoveNestedField(earlier.Object, "spec", "replaces")
	if err := unstructured.SetNestedField(earlier.Object, "an earlier script", "spec", "files", "items", "cluster_state.py"); err != nil {
		t.Fatal(err)
	}
	found, err := procedure.RuntimeReplacements(t.Context(), enrollment.CaptureCatalog{Runtimes: []*unstructured.Unstructured{earlier}},
		func(context.Context, string, string, string) (*unstructured.Unstructured, error) { return current, nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 {
		t.Fatalf("the earlier script would run again: %v", found)
	}
}

// credentials writes what the recovery service's generated credentials hold, as the coordinator generates them
// (coordinator.GenerateCertificates): a self-signed certificate for the API servers' names, its key in PKCS 8 (also
// the service accounts' signing key) and the token file.
func credentials(t *testing.T, dir, token string, hosts ...string) {
	t.Helper()
	certs, err := coordinator.GenerateCertificates([]string{"tls"}, hosts, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"tls.crt":    certs["tls.crt"],
		"tls.key":    certs["tls.key"],
		"ca.crt":     certs["tls.crt"],
		"tokens.csv": []byte(token + ",yoink-restore,yoink-restore,system:masters\n"),
		"token":      []byte(token),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// apiServer starts one throwaway API server as the coordinator starts the recovery service empty-kubernetes-api:
// kube-apiserver with the service's arguments and its etcd in its network namespace, each container with the
// platform's security context and its runtime's capabilities (containertest). It returns the address the steps reach.
func apiServer(t *testing.T, p *containertest.Platform, network, name, dir string) string {
	t.Helper()
	var svc struct {
		Args       []string `json:"args"`
		Containers []struct {
			Args []string `json:"args"`
		} `json:"containers"`
	}
	for _, d := range manifests(t) {
		if d.Kind == "ClusterRecoveryService" {
			if err := json.Unmarshal(d.Spec, &svc); err != nil {
				t.Fatal(err)
			}
		}
	}
	api, etcd := runtime(t, "cluster-state-apiserver"), runtime(t, "cluster-state-etcd")
	server := p.Start(replay.Container{Name: name, Image: api.ref(), Network: network, Alias: name, Args: svc.Args,
		Mounts:   []replay.Mount{{Source: dir, Target: "/credentials", ReadOnly: true}},
		Security: coordinator.ContainerSecurity(0, api.Capabilities)})
	p.Start(replay.Container{Name: name + "-etcd", Image: etcd.ref(), Join: server, Args: svc.Containers[0].Args, Tmpfs: []string{"/var/lib/etcd"},
		Security: coordinator.ContainerSecurity(0, etcd.Capabilities)})
	return "https://" + name + ":6443"
}

// seed is an archive in the procedure's format: a definition with a managed kind, a namespace, a Secret, a managed
// resource and the connection Secret it owns, an Application with an automated sync, a Deployment and a webhook that
// would refuse every later object if it came first.
func seed(t *testing.T) []byte {
	t.Helper()
	objects := []map[string]any{
		{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "metadata": map[string]any{"name": "buckets.example.org", "uid": "u-crd"},
			"spec": map[string]any{"group": "example.org", "scope": "Namespaced", "names": map[string]any{"plural": "buckets", "singular": "bucket", "kind": "Bucket", "listKind": "BucketList", "categories": []any{"managed"}},
				"versions": []any{map[string]any{"name": "v1", "served": true, "storage": true, "schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}}}}}},
		{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "app", "uid": "u-ns"}},
		{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": "db", "namespace": "app", "uid": "u-db"}, "type": "Opaque", "data": map[string]any{"password": "c2VjcmV0"}},
		{"apiVersion": "example.org/v1", "kind": "Bucket", "metadata": map[string]any{"name": "data", "namespace": "app", "uid": "u-bucket", "annotations": map[string]any{"crossplane.io/external-name": "bucket-123"}},
			"spec": map[string]any{"forProvider": map[string]any{"region": "region-a"}}},
		{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": "data-conn", "namespace": "app", "uid": "u-conn",
			"ownerReferences": []any{map[string]any{"apiVersion": "example.org/v1", "kind": "Bucket", "name": "data", "uid": "u-bucket", "controller": true}}},
			"type": "Opaque", "data": map[string]any{"key": "aw=="}},
		{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "web", "namespace": "app", "uid": "u-web"},
			"spec": map[string]any{"replicas": 2, "selector": map[string]any{"matchLabels": map[string]any{"app": "web"}},
				"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": "web"}}, "spec": map[string]any{"containers": []any{map[string]any{"name": "web", "image": "example.org/web@sha256:" + strings.Repeat("0", 64)}}}}}},
		{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "web", "namespace": "app", "uid": "u-svc"},
			"spec": map[string]any{"clusterIP": "198.18.9.9", "clusterIPs": []any{"198.18.9.9"}, "selector": map[string]any{"app": "web"}, "ports": []any{map[string]any{"port": 80}}}},
		{"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingWebhookConfiguration", "metadata": map[string]any{"name": "guard", "uid": "u-guard"},
			"webhooks": []any{map[string]any{"name": "guard.example.org", "admissionReviewVersions": []any{"v1"}, "sideEffects": "None", "failurePolicy": "Fail",
				"clientConfig": map[string]any{"service": map[string]any{"name": "absent", "namespace": "app"}},
				"rules":        []any{map[string]any{"apiGroups": []any{"*"}, "apiVersions": []any{"*"}, "operations": []any{"CREATE"}, "resources": []any{"*"}}}}}},
	}
	resources := []map[string]any{
		{"group": "apiextensions.k8s.io", "version": "v1", "resource": "customresourcedefinitions", "kind": "CustomResourceDefinition", "namespaced": false, "categories": []any{}, "count": 1},
		{"group": "", "version": "v1", "resource": "namespaces", "kind": "Namespace", "namespaced": false, "categories": []any{}, "count": 1},
		{"group": "", "version": "v1", "resource": "secrets", "kind": "Secret", "namespaced": true, "categories": []any{}, "count": 2},
		{"group": "example.org", "version": "v1", "resource": "buckets", "kind": "Bucket", "namespaced": true, "categories": []any{"managed"}, "count": 1},
		{"group": "apps", "version": "v1", "resource": "deployments", "kind": "Deployment", "namespaced": true, "categories": []any{"all"}, "count": 1},
		{"group": "", "version": "v1", "resource": "services", "kind": "Service", "namespaced": true, "categories": []any{"all"}, "count": 1},
		{"group": "admissionregistration.k8s.io", "version": "v1", "resource": "validatingwebhookconfigurations", "kind": "ValidatingWebhookConfiguration", "namespaced": false, "categories": []any{}, "count": 1},
	}
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	add := func(name string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	var entries []map[string]any
	for _, o := range objects {
		meta := o["metadata"].(map[string]any)
		group, _, found := strings.Cut(o["apiVersion"].(string), "/")
		if !found {
			group = "core"
		}
		resource := map[string]string{"CustomResourceDefinition": "customresourcedefinitions", "Namespace": "namespaces", "Secret": "secrets",
			"Bucket": "buckets", "Deployment": "deployments", "Service": "services", "ValidatingWebhookConfiguration": "validatingwebhookconfigurations"}[o["kind"].(string)]
		ns, _ := meta["namespace"].(string)
		path := "objects/" + group + "/" + resource + "/" + cmp.Or(ns, "_cluster") + "/" + meta["name"].(string) + ".json"
		data, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		entries = append(entries, map[string]any{"path": path, "size": len(data), "sha256": hex.EncodeToString(sum[:])})
		add(path, data)
	}
	index, err := json.Marshal(map[string]any{"format": "cluster-state/v1", "capturedAt": 0, "server": "seed", "resources": resources, "excluded": map[string]any{}, "objects": entries})
	if err != nil {
		t.Fatal(err)
	}
	add("index.json", index)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestAPointRestoresIntoAThrowawayAPIServerInTheUpstreamImages(t *testing.T) {
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to run the procedure in its images")
	}
	python := runtime(t, "cluster-state").ref()
	script, err := filepath.Abs("cluster_state.py")
	if err != nil {
		t.Fatal(err)
	}
	p := containertest.New(t)
	network := p.Network(false)
	suffix := strings.ToLower(rand.Text()[:8])
	dir := t.TempDir()
	source, target := "source-"+suffix, "target-"+suffix
	credentials(t, dir, "token-"+suffix, source, target)
	sourceURL, targetURL := apiServer(t, p, network, source, dir), apiServer(t, p, network, target, dir)
	// the steps' root is read-only, as the platform runs them: /work is where a step writes
	work := t.TempDir()
	if err := os.Chmod(work, 0o777); err != nil {
		t.Fatal(err)
	}
	mounts := []replay.Mount{{Source: script, Target: "/procedure/cluster_state.py", ReadOnly: true}, {Source: dir, Target: "/bindings/api", ReadOnly: true},
		{Source: work, Target: "/work"}}
	policies, err := filepath.Glob("policies/*.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range policies {
		source, err := filepath.Abs(path)
		if err != nil {
			t.Fatal(err)
		}
		mounts = append(mounts, replay.Mount{Source: source, Target: "/procedure/policy-" + filepath.Base(path), ReadOnly: true})
	}
	run := func(stdin []byte, argv ...string) string {
		t.Helper()
		out, err := p.Run(replay.Container{Image: python, Network: network, Entrypoint: "python3", Args: append([]string{"/procedure/cluster_state.py"}, argv...), Mounts: mounts}, stdin)
		if err != nil {
			t.Fatalf("cluster_state.py %s: %v", argv[0], err)
		}
		return out
	}
	step := func(stdin []byte, server string, args ...string) string {
		t.Helper()
		return run(stdin, append([]string{args[0], "--server", server, "--credentials", "/bindings/api", "--ready-timeout", "120"}, args[1:]...)...)
	}
	// the procedure's default policy: managed resources paused
	holds := []string{"--policy", "/procedure/policy-base.json", "--policy", "/procedure/policy-crossplane.json"}
	// the seed, restored into the source, which a webhook restored before the rest would have refused
	var seeded map[string]any
	if err := json.Unmarshal([]byte(step(seed(t), sourceURL, append([]string{"restore"}, holds...)...)), &seeded); err != nil {
		t.Fatal(err)
	}
	point := []byte(step(nil, sourceURL, "capture", "--exclude", "flowcontrol.apiserver.k8s.io/flowschemas"))
	index := pointIndex(t, point)
	if !strings.Contains(string(index), `"objects/core/secrets/app/data-conn.json"`) || !strings.Contains(string(index), `"flowcontrol.apiserver.k8s.io/flowschemas"`) {
		t.Fatalf("the point lacks the connection Secret or the record of its exclusions:\n%s", index)
	}
	// the dry run, which signs in nowhere: the bucket binds a cloud resource, its connection Secret derives from it
	var classes struct {
		Classes map[string]map[string]int `json:"classes"`
	}
	if err := json.Unmarshal([]byte(run(point, append([]string{"classify", "--mode", "fresh"}, holds...)...)), &classes); err != nil {
		t.Fatal(err)
	}
	if classes.Classes["binding"]["example.org/buckets"] != 1 || classes.Classes["derived"]["core/secrets"] != 1 {
		t.Fatalf("classify: %v", classes.Classes)
	}
	// a fresh restore of the point into the empty target first: only the carried Secret arrives, in the namespace it moved
	// to, stamped with the run's ID, and the declared and binding objects stay out
	fresh := `{"format": "cluster-state-policy/v1",
	 "classes": [{"name": "carried", "match": [{"resource": "core/secrets", "namespace": "app", "name": "db"}]}],
	 "fresh": {"restore": ["carried"], "transforms": [{"match": {"namespace": "app"}, "namespace": "fresh"}]},
	 "stamp": {"label": "example.org/run"}}`
	freshArgs := append([]string{"--policy-json", fresh, "--mode", "fresh", "--unmatched", "skip", "--run-id", "run-1"}, holds...)
	freshJSON := step(point, targetURL, append([]string{"restore"}, freshArgs...)...)
	var freshReport struct {
		Created     []string            `json:"created"`
		Transformed map[string][]string `json:"transformed"`
	}
	if err := json.Unmarshal([]byte(freshJSON), &freshReport); err != nil {
		t.Fatal(err)
	}
	if strings.Join(freshReport.Created, ",") != "core/namespaces fresh,core/secrets fresh/db" || len(freshReport.Transformed["core/secrets fresh/db"]) != 1 {
		t.Fatalf("the fresh restore: %s", freshJSON)
	}
	if err := os.WriteFile(filepath.Join(dir, "fresh.json"), []byte(freshJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	// verify checks the stamp and the namespace the Secret moved to
	step(point, targetURL, append([]string{"verify", "--report", "/bindings/api/fresh.json"}, freshArgs...)...)

	// a reconcile of the same point finds what the run stamped as it should be, and the external names of the
	// target's objects (none) are not the point's
	var reconciled struct {
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal([]byte(step(point, targetURL, append([]string{"reconcile"}, freshArgs...)...)), &reconciled); err != nil {
		t.Fatal(err)
	}
	if reconciled.Counts["unchanged"] != 2 || reconciled.Counts["created"]+reconciled.Counts["updated"]+reconciled.Counts["deleted"] != 0 {
		t.Fatalf("reconcile: %v", reconciled.Counts)
	}
	step(point, targetURL, append([]string{"compare", "--expect", "disjoint"}, holds...)...)

	// then the adopt restore, which takes every object
	reportJSON := step(point, targetURL, append([]string{"restore"}, holds...)...)
	var report struct {
		Created  []string          `json:"created"`
		Existing []string          `json:"existing"`
		Failed   map[string]string `json:"failed"`
	}
	if err := json.Unmarshal([]byte(reportJSON), &report); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"example.org/buckets app/data", "core/secrets app/data-conn", "apps/deployments app/web", "admissionregistration.k8s.io/validatingwebhookconfigurations guard"} {
		if !strings.Contains(reportJSON, `"`+want+`"`) {
			t.Fatalf("the restore did not create %s:\n%s", want, reportJSON)
		}
	}
	if len(report.Failed) != 0 {
		t.Fatalf("objects failed: %v", report.Failed)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), []byte(reportJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	step(point, targetURL, append([]string{"verify", "--report", "/bindings/api/report.json"}, holds...)...)
	step(point, targetURL, append([]string{"unpause"}, holds...)...)

	// a freeze of the restored, live target makes its workloads dormant and pauses its bindings; the release returns
	// every object to what it held before, as a capture shows it
	waves := append([]string{"--policy-json", `{"format": "cluster-state-policy/v1",
	 "adopt": {"dormant": {"workloads": "all"}, "release": [{"name": "stores", "pause": ["managed"]}, {"name": "apps", "dormant": "rest"}]}}`}, holds...)
	before := pointObjects(t, []byte(step(nil, targetURL, "capture")))
	step(nil, targetURL, append([]string{"freeze", "--record", "/work/record.json"}, waves...)...)
	frozen := pointObjects(t, []byte(step(nil, targetURL, "capture")))
	if !strings.Contains(frozen["objects/apps/deployments/app/web.json"], `"replicas": 0`) || !strings.Contains(frozen["objects/example.org/buckets/app/data.json"], `"crossplane.io/paused": "true"`) {
		t.Fatalf("the freeze left the workload or the binding as it was:\n%s\n%s", frozen["objects/apps/deployments/app/web.json"], frozen["objects/example.org/buckets/app/data.json"])
	}
	step(nil, targetURL, append([]string{"release", "--wave", "stores"}, waves...)...)
	step(nil, targetURL, append([]string{"release"}, waves...)...)
	after := pointObjects(t, []byte(step(nil, targetURL, "capture")))
	for path, content := range before {
		if after[path] != content {
			t.Fatalf("the release left %s changed:\nbefore %s\nafter %s", path, content, after[path])
		}
	}

}

// pointObjects are the object files of a point, by path.
func pointObjects(t *testing.T, point []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(point))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(h.Name, "objects/") {
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			out[h.Name] = string(data)
		}
	}
}

func pointIndex(t *testing.T, point []byte) []byte {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(point))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			t.Fatal("the point holds no index")
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "index.json" {
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
	}
}
