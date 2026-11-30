// Package clusterstate_test runs the procedure cluster-state (manifests.yaml) in the images its runtimes declare: two
// throwaway API servers, each the upstream kube-apiserver with the upstream etcd in its network namespace as the
// procedure's recovery service runs them, and cluster_state.py in the upstream Python image restoring a seed into the
// first, capturing it, restoring that point into the second, verifying it there and taking its pauses back. It runs only
// with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another docker-compatible CLI, such as
// podman. The check that the manifests embed the script runs always.
package clusterstate_test

import (
	"archive/tar"
	"bytes"
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

type document struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec json.RawMessage `json:"spec"`
}

func manifests(t *testing.T) []document {
	t.Helper()
	raw, err := os.ReadFile("manifests.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var docs []document
	for _, part := range strings.Split(string(raw), "\n---\n") {
		var d document
		// the separator's newline ends the document before it
		if err := yaml.Unmarshal([]byte(part+"\n"), &d); err != nil {
			t.Fatal(err)
		}
		if d.Kind != "" {
			docs = append(docs, d)
		}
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
}

func runtime(t *testing.T, name string) runtimeSpec {
	t.Helper()
	for _, d := range manifests(t) {
		if d.Kind == "BackupRuntime" && d.Metadata.Name == name {
			var spec runtimeSpec
			if err := json.Unmarshal(d.Spec, &spec); err != nil {
				t.Fatal(err)
			}
			return spec
		}
	}
	t.Fatalf("manifests.yaml has no BackupRuntime %s", name)
	return runtimeSpec{}
}

func (r runtimeSpec) ref() string { return r.Image.Sources[0].Registry + "@" + r.Image.Digest }

func TestTheManifestsEmbedTheScript(t *testing.T) {
	script, err := os.ReadFile("cluster_state.py")
	if err != nil {
		t.Fatal(err)
	}
	if runtime(t, "cluster-state").Files.Items["cluster_state.py"] != string(script) {
		t.Fatal("manifests.yaml embeds another cluster_state.py: copy the script into the runtime cluster-state's files")
	}
}

func docker(stdin []byte, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(cmp.Or(os.Getenv("DOCKER"), "docker"), args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), &exec.ExitError{ProcessState: cmd.ProcessState, Stderr: stderr.Bytes()}
	}
	return stdout.String(), nil
}

func must(t *testing.T, stdin []byte, args ...string) string {
	t.Helper()
	out, err := docker(stdin, args...)
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, err.(*exec.ExitError).Stderr)
	}
	return out
}

// credentials writes what the recovery service's generated credentials hold: a self-signed certificate for the API
// servers' names, its key (also the service accounts' signing key) and the token file.
func credentials(t *testing.T, dir, token string, hosts ...string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: hosts[0]}, DNSNames: hosts,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"tls.crt":    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		"tls.key":    pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		"tokens.csv": []byte(token + ",yoink-restore,yoink-restore,system:masters\n"),
		"token":      []byte(token),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files["ca.crt"] = files["tls.crt"]
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), files["tls.crt"], 0o644); err != nil {
		t.Fatal(err)
	}
}

// apiServer starts one throwaway API server as the recovery service empty-kubernetes-api does: etcd on 127.0.0.1 and
// kube-apiserver in its network namespace with the service's arguments. It returns the address the steps reach.
func apiServer(t *testing.T, network, name, dir string) string {
	t.Helper()
	var svc struct {
		Args       []string `json:"args"`
		Containers []struct {
			Args []string `json:"args"`
		} `json:"containers"`
	}
	for _, d := range manifests(t) {
		if d.Kind == "RecoveryService" {
			if err := json.Unmarshal(d.Spec, &svc); err != nil {
				t.Fatal(err)
			}
		}
	}
	etcdArgs := svc.Containers[0].Args
	must(t, nil, append([]string{"run", "-d", "--rm", "--name", name, "--network", network, "--user", "65532:65532",
		"--tmpfs", "/var/lib/etcd:rw,mode=1777", runtime(t, "etcd").ref()}, etcdArgs...)...)
	t.Cleanup(func() { _, _ = docker(nil, "rm", "-f", name) })
	must(t, nil, append([]string{"run", "-d", "--rm", "--name", name + "-api", "--network", "container:" + name,
		"--user", "65532:65532", "--read-only", "-v", dir + ":/credentials:ro", runtime(t, "kube-apiserver").ref()}, svc.Args...)...)
	t.Cleanup(func() { _, _ = docker(nil, "rm", "-f", name+"-api") })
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
	suffix := strings.ToLower(rand.Text()[:8])
	network := "yoink-cluster-state-" + suffix
	must(t, nil, "network", "create", network)
	t.Cleanup(func() { _, _ = docker(nil, "network", "rm", "-f", network) })
	dir := t.TempDir()
	source, target := "source-"+suffix, "target-"+suffix
	credentials(t, dir, "token-"+suffix, source, target)
	sourceURL, targetURL := apiServer(t, network, source, dir), apiServer(t, network, target, dir)
	step := func(stdin []byte, server string, args ...string) string {
		return must(t, stdin, append([]string{"run", "--rm", "-i", "--read-only", "--network", network, "--user", "65532:65532",
			"-v", script + ":/procedure/cluster_state.py:ro", "-v", dir + ":/bindings/api:ro", python,
			"python3", "/procedure/cluster_state.py", args[0], "--server", server, "--credentials", "/bindings/api", "--ready-timeout", "120"}, args[1:]...)...)
	}
	holds := []string{"--pause", "managed=crossplane.io/paused=true"}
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
