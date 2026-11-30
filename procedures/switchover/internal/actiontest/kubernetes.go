package actiontest

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/containertest"
)

// K3s is the upstream k3s image the tests' throwaway clusters run: rancher/k3s:v1.37.1-k3s1.
const K3s = "docker.io/rancher/k3s@sha256:8d298cb81ca94e875d31e804e5aa10b56355d1d7d95d7e1ef8a8d9239f15ada0"

// Cluster is a throwaway Kubernetes cluster: one k3s server container on the test's network.
type Cluster struct {
	t    *testing.T
	p    *containertest.Platform
	Name string
	// Server is the API server's URL on the network.
	Server string
	// Binding is a directory of the format kubernetes-api: the files server, token (of system:masters) and ca.crt.
	Binding string
}

func randomSuffix() string { return strings.ToLower(rand.Text()[:8]) }

// Kubernetes starts a cluster: the k3s server without its agent, so the control plane with its controllers but no
// node and no container runtime, which runs unprivileged, also under rootless podman. A Pod is scheduled nowhere, so
// a test that needs a workload rolled out sets its Pods' status itself (SetPodsReady), as a kubelet would; the
// controllers then compute the workload's status from them.
func Kubernetes(t *testing.T, p *containertest.Platform, network string) *Cluster {
	t.Helper()
	name := "yoink-k3s-" + randomSuffix()
	dir := t.TempDir()
	token := "token-" + randomSuffix()
	if err := os.WriteFile(filepath.Join(dir, "tokens.csv"), []byte(token+",switchover,switchover,system:masters\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "--detach", "--name", name, "--network", network, "--network-alias", name,
		"--tmpfs", "/var/lib/rancher", "--tmpfs", "/run", "--tmpfs", "/var/run",
		"--volume", filepath.Join(dir, "tokens.csv") + ":/tokens.csv:ro", K3s,
		"server", "--disable-agent", "--disable-helm-controller", "--disable=traefik,metrics-server,local-storage,servicelb,coredns",
		"--kube-apiserver-arg=token-auth-file=/tokens.csv", "--tls-san", name}
	if out, err := exec.Command(p.Engine.Program, args...).CombinedOutput(); err != nil {
		t.Fatalf("starting k3s: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = p.Engine.Remove(context.Background(), name) })
	c := &Cluster{t: t, p: p, Name: name, Server: "https://" + name + ":6443", Binding: t.TempDir()}
	p.Ready(name, []string{"kubectl", "get", "serviceaccount", "default", "--namespace", "default"}, 120*time.Second)
	ca := c.exec(nil, "cat", "/var/lib/rancher/k3s/server/tls/server-ca.crt")
	for file, content := range map[string]string{"server": c.Server, "token": token, "ca.crt": ca} {
		if err := os.WriteFile(filepath.Join(c.Binding, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func (c *Cluster) exec(stdin []byte, argv ...string) string {
	c.t.Helper()
	cmd := exec.Command(c.p.Engine.Program, append([]string{"exec", "--interactive", c.Name}, argv...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		c.t.Fatalf("%s: %v: %s", strings.Join(argv, " "), err, errOut.String())
	}
	return out.String()
}

// Kubectl runs kubectl in the cluster's container with stdin and returns its output; it fails the test on an error.
func (c *Cluster) Kubectl(stdin string, args ...string) string {
	c.t.Helper()
	var in []byte
	if stdin != "" {
		in = []byte(stdin)
	}
	return c.exec(in, append([]string{"kubectl"}, args...)...)
}

// Apply applies a manifest (YAML or JSON) with kubectl, server side.
func (c *Cluster) Apply(manifest string) {
	c.t.Helper()
	c.Kubectl(manifest, "apply", "--server-side", "--force-conflicts", "--field-manager", "test", "-f", "-")
}

// SetStatus replaces an object's status with a merge patch of the status subresource, or of the object itself where
// its resource has none (Argo CD's Applications), as a controller would write it.
func (c *Cluster) SetStatus(resource, namespace, name, status string, subresource bool) {
	c.t.Helper()
	args := []string{"patch", resource, name, "--type", "merge", "-p", `{"status":` + status + `}`}
	if namespace != "" {
		args = append(args, "--namespace", namespace)
	}
	if subresource {
		args = append(args, "--subresource", "status")
	}
	c.Kubectl("", args...)
}

// SetPodsReady marks every Pod of a namespace that matches the selector as running and ready, as a kubelet would.
func (c *Cluster) SetPodsReady(namespace, selector string) int {
	c.t.Helper()
	names := strings.Fields(c.Kubectl("", "get", "pods", "--namespace", namespace, "--selector", selector, "-o", "name"))
	now := time.Now().UTC().Format(time.RFC3339)
	for _, pod := range names {
		c.Kubectl("", "patch", pod, "--namespace", namespace, "--subresource", "status", "--type", "merge", "-p",
			`{"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True","lastTransitionTime":"`+now+`"}]}}`)
	}
	return len(names)
}

// BucketCRD defines a managed resource as a crossplane.io provider would: example.org's cluster-scoped Bucket, of
// the categories crossplane and managed, with a status subresource.
//
//go:embed testdata/bucket-crd.yaml
var BucketCRD string
