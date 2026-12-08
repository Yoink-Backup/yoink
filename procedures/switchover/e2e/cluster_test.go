package e2e_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/containertest"
)

// runUser is the identity the switchover's steps sign in with (their kubernetes-api bindings), and captureUser the
// identity of the cluster-state capture; both have a token of their own in each API server, so that the audit log tells
// them from the clusters' controllers and from the test's own kubectl (system:admin).
const (
	runUser     = "switchover"
	captureUser = "cluster-state-reader"
)

// auditPolicy logs every write at the level Metadata: who wrote which object, with which verb, and the answer; reads,
// Events and Leases are left out.
const auditPolicy = `apiVersion: audit.k8s.io/v1
kind: Policy
omitStages: [RequestReceived]
rules:
  - level: None
    verbs: [get, list, watch]
  - level: None
    resources:
      - {group: "", resources: [events]}
      - {group: events.k8s.io}
      - {group: coordination.k8s.io, resources: [leases]}
  - level: Metadata
`

// cluster is a throwaway Kubernetes cluster: a privileged k3s server with its node, on the lab's network under the
// alias name.
type cluster struct {
	l         *lab
	name      string
	container string
	// Server is the API server's URL on the lab's network.
	Server string
	// Binding is a directory of the format kubernetes-api with the run's token: the files server, token and ca.crt.
	Binding string
	// CaptureKeys are the capture's binding: server, token and ca.crt.
	CaptureKeys map[string]string
	// IP is the node's address on the lab's network, from which the cluster's Pods reach the outside world.
	IP string
}

// startCluster starts a cluster without waiting for it.
func (l *lab) startCluster(name string) *cluster {
	l.t.Helper()
	dir := filepath.Join(l.dir, "k3s-"+name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		l.t.Fatal(err)
	}
	runToken, captureToken := "run-"+randomSuffix(), "capture-"+randomSuffix()
	tokens := fmt.Sprintf("%s,%s,%s,system:masters\n%s,%s,%s,system:masters\n", runToken, runUser, runUser, captureToken, captureUser, captureUser)
	for file, content := range map[string]string{"tokens.csv": tokens, "audit-policy.yaml": auditPolicy} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
			l.t.Fatal(err)
		}
	}
	c := &cluster{l: l, name: name, Binding: filepath.Join(dir, "binding")}
	c.container = l.start(name, "--privileged", "--tmpfs", "/run", "--tmpfs", "/var/run", "--volume", "/var/lib/rancher/k3s",
		"--volume", dir+":/rig:ro", containertest.K3s,
		"server", "--disable=traefik,metrics-server,servicelb", "--tls-san", name, "--node-name", name,
		"--kube-apiserver-arg=token-auth-file=/rig/tokens.csv",
		"--kube-apiserver-arg=audit-policy-file=/rig/audit-policy.yaml",
		"--kube-apiserver-arg=audit-log-path=/var/log/kube-audit.log",
		"--kube-apiserver-arg=audit-log-maxsize=0")
	c.IP = l.ip(c.container)
	// by address, not by the container's name, which only the engine's network resolves: the program signs in from
	// the workstation (its lease), the steps from containers on the network; k3s's serving certificate names the node's
	// address
	c.Server = "https://" + c.IP + ":6443"
	l.t.Cleanup(func() {
		if l.t.Failed() {
			pods, _ := c.tryKubectl("", "get", "pods", "--all-namespaces", "-o", "wide")
			apps, _ := c.tryKubectl("", "get", "applications.argoproj.io", "--namespace", "argocd", "-o", "yaml")
			l.t.Logf("%s's Pods:\n%s\n%s's Applications:\n%s", name, pods, name, lastLines(apps, 200))
			c.logWorkloads()
		}
	})
	c.CaptureKeys = map[string]string{"server": c.Server, "token": captureToken}
	if err := os.MkdirAll(c.Binding, 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.Binding, "server"), []byte(c.Server), 0o644); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.Binding, "token"), []byte(runToken), 0o644); err != nil {
		l.t.Fatal(err)
	}
	return c
}

// ready waits until the node is ready and the cluster's DNS serves, and writes the API server's CA into the bindings.
func (c *cluster) ready(ctx context.Context) error {
	err := waitFor(ctx, c.name+"'s node ready", 3*time.Minute, func() error {
		out, err := c.tryKubectl("", "get", "node", c.name, "-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
		if err == nil && out != "True" {
			err = fmt.Errorf("Ready is %q", out)
		}
		return err
	})
	if err != nil {
		return err
	}
	err = waitFor(ctx, c.name+"'s DNS rolled out", 3*time.Minute, func() error {
		_, err := c.tryKubectl("", "rollout", "status", "deployment/coredns", "--namespace", "kube-system", "--timeout", "5s")
		return err
	})
	if err != nil {
		return err
	}
	ca, err := c.l.try("", "exec", c.container, "cat", "/var/lib/rancher/k3s/server/tls/server-ca.crt")
	if err != nil {
		return err
	}
	c.CaptureKeys["ca.crt"] = ca
	return os.WriteFile(filepath.Join(c.Binding, "ca.crt"), []byte(ca), 0o644)
}

// tryKubectl runs kubectl in the cluster's container as its administrator.
// logWorkloads logs the last lines of every Pod outside kube-system and argocd, the controllers a scenario installs.
func (c *cluster) logWorkloads() {
	list, err := c.tryKubectl("", "get", "pods", "--all-namespaces", "--no-headers",
		"-o", "custom-columns=NS:.metadata.namespace,NAME:.metadata.name")
	if err != nil {
		return
	}
	for _, line := range strings.Split(list, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || f[0] == "kube-system" || f[0] == "argocd" {
			continue
		}
		out, _ := c.tryKubectl("", "logs", "--namespace", f[0], f[1], "--all-containers", "--tail", "30")
		c.l.t.Logf("%s's Pod %s/%s, last log lines:\n%s", c.name, f[0], f[1], out)
	}
}

func (c *cluster) tryKubectl(stdin string, args ...string) (string, error) {
	out, err := c.l.try(stdin, append([]string{"exec", "-i", c.container, "kubectl"}, args...)...)
	return strings.TrimSpace(out), err
}

// kubectl runs kubectl and fails the test on an error.
func (c *cluster) kubectl(stdin string, args ...string) string {
	c.l.t.Helper()
	out, err := c.tryKubectl(stdin, args...)
	if err != nil {
		c.l.t.Fatal(err)
	}
	return out
}

// getJSON reads objects with kubectl into v.
func (c *cluster) getJSON(v any, args ...string) {
	c.l.t.Helper()
	out := c.kubectl("", append([]string{"get", "-o", "json"}, args...)...)
	if err := json.Unmarshal([]byte(out), v); err != nil {
		c.l.t.Fatalf("kubectl get %s: %v", strings.Join(args, " "), err)
	}
}

// ---- audit ----

// auditEvent is one write of the API server's audit log.
type auditEvent struct {
	Verb string `json:"verb"`
	User struct {
		Username string `json:"username"`
	} `json:"user"`
	ObjectRef struct {
		APIGroup    string `json:"apiGroup"`
		Resource    string `json:"resource"`
		Namespace   string `json:"namespace"`
		Name        string `json:"name"`
		Subresource string `json:"subresource"`
	} `json:"objectRef"`
	ResponseStatus struct {
		Code int `json:"code"`
	} `json:"responseStatus"`
	StageTimestamp time.Time `json:"stageTimestamp"`
}

// ref is the event's object as <group>/<resource> <namespace>/<name>, "core" for the core group.
func (e auditEvent) ref() string {
	group := e.ObjectRef.APIGroup
	if group == "" {
		group = "core"
	}
	return group + "/" + e.ObjectRef.Resource + " " + e.ObjectRef.Namespace + "/" + e.ObjectRef.Name
}

// succeeded says whether the write took effect.
func (e auditEvent) succeeded() bool {
	return e.ResponseStatus.Code >= 200 && e.ResponseStatus.Code < 300
}

// audit is every successful write the API server logged since the time, oldest first.
func (c *cluster) audit(since time.Time) []auditEvent {
	c.l.t.Helper()
	out, err := c.l.try("", "exec", c.container, "cat", "/var/log/kube-audit.log")
	if err != nil {
		c.l.t.Fatal(err)
	}
	var events []auditEvent
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var e auditEvent
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			c.l.t.Fatalf("%s's audit log: %v", c.name, err)
		}
		if e.succeeded() {
			events = append(events, e)
		}
	}
	slices.SortStableFunc(events, func(a, b auditEvent) int { return a.StageTimestamp.Compare(b.StageTimestamp) })
	return writtenSince(events, since)
}

// writtenSince are the writes at or after the time.
func writtenSince(events []auditEvent, since time.Time) []auditEvent {
	return slices.DeleteFunc(slices.Clone(events), func(e auditEvent) bool { return e.StageTimestamp.Before(since) })
}

// ---- Argo CD ----

// Argo CD's core installation (manifests/core-install.yaml of the release, by its SHA-256) and the images it runs, by
// digest: the program's v3.6.1 and redis 8.10.1-alpine.
const (
	argoCDManifest       = "https://github.com/argoproj/argo-cd/raw/v3.6.1/manifests/core-install.yaml"
	argoCDManifestSHA256 = "0b38189d6e1fd76ef5c3db10355026c48a02020d82bf21a1a1b5ab16dffe4f3c"
)

var argoCDImages = map[string]string{
	"quay.io/argoproj/argocd:v3.6.1":                    "quay.io/argoproj/argocd@sha256:296e3d74f449b2ce45265613fcb68c18ed7366488360c8ea32f5f2a93d2e5c54",
	"public.ecr.aws/docker/library/redis:8.10.1-alpine": "public.ecr.aws/docker/library/redis@sha256:ef216d85ec44f4fdf7c0e6df2d1757a4734ed32fbb278cabd3181b5a27353b79",
}

// How often the rig's Argo CD resolves its branches (argocd-cm's timeout.reconciliation, which the repository server's
// cache of the remote's references lives as long as) and the most jitter it adds (timeout.reconciliation.jitter). A
// hosting has Argo CD notice a commit at once through its Git server's webhook, which Argo CD's core installation has
// no server for: the short timeout stands in for it. With Argo CD's defaults, three minutes and one, a commit pushed
// right after a refresh goes unseen for up to seven minutes.
const (
	argoCDReconciliation = 15 * time.Second
	argoCDJitter         = 5 * time.Second
)

// argoCDConfigData is the start of argocd-cm's data in Argo CD's installation.
const argoCDConfigData = "data:\n  resource.customizations.ignoreResourceUpdates.ConfigMap: |\n"

// download fetches a release file and checks its SHA-256.
func download(t *testing.T, url, sum string) []byte {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %s %v", url, resp.Status, err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(body)); got != sum {
		t.Fatalf("%s has the SHA-256 %s, not %s", url, got, sum)
	}
	return body
}

// argoCDInstall is Argo CD's core installation with its images by digest and the rig's reconciliation timeout.
func argoCDInstall(t *testing.T) string {
	t.Helper()
	manifest := string(download(t, argoCDManifest, argoCDManifestSHA256))
	for tag, digest := range argoCDImages {
		manifest = strings.ReplaceAll(manifest, "image: "+tag+"\n", "image: "+digest+"\n")
	}
	if strings.Count(manifest, argoCDConfigData) != 1 {
		t.Fatalf("Argo CD's installation has no argocd-cm data the rig recognizes")
	}
	manifest = strings.Replace(manifest, argoCDConfigData, fmt.Sprintf("data:\n  timeout.reconciliation: %s\n  timeout.reconciliation.jitter: %s\n%s",
		argoCDReconciliation, argoCDJitter, strings.TrimPrefix(argoCDConfigData, "data:\n")), 1)
	for _, line := range strings.Split(manifest, "\n") {
		if image, ok := strings.CutPrefix(strings.TrimSpace(line), "image: "); ok && !strings.Contains(image, "@sha256:") {
			t.Fatalf("Argo CD's installation runs %s, which the rig has no digest of", image)
		}
	}
	return manifest
}

// bootstrap installs Argo CD the way a hosting's provisioning does, outside Argo CD, and the root Application that
// applies the cluster's directory of the configuration repository.
func (c *cluster) bootstrap(install, repoURL, path string) {
	c.l.t.Helper()
	c.kubectl("", "create", "namespace", "argocd")
	c.kubectl(install, "apply", "--namespace", "argocd", "--server-side", "--field-manager", "provisioning", "-f", "-")
	// until the API server serves Argo CD's definitions
	c.l.eventually(c.name+"'s root Application applied", time.Minute, func() error {
		_, err := c.tryKubectl(fmt.Sprintf(rootApplication, repoURL, path), "apply", "--server-side", "--field-manager", "provisioning", "-f", "-")
		return err
	})
}

// rootApplication applies a cluster's directory of the configuration repository, automated, pruning, healing, in
// the project default, which Argo CD's API server would create and its core installation lacks.
const rootApplication = `apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata: {name: default, namespace: argocd}
spec:
  sourceRepos: ["*"]
  destinations: [{server: "*", namespace: "*"}]
  clusterResourceWhitelist: [{group: "*", kind: "*"}]
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: cluster
  namespace: argocd
spec:
  project: default
  source: {repoURL: %q, targetRevision: main, path: %q, directory: {recurse: true}}
  destination: {server: https://kubernetes.default.svc}
  syncPolicy:
    automated: {prune: true, selfHeal: true}
    retry: {limit: 20, backoff: {duration: 5s, factor: 1, maxDuration: 10s}}
`

// application is the part of an Argo CD Application that the rig checks.
type application struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Status struct {
		Sync struct {
			Status   string `json:"status"`
			Revision string `json:"revision"`
		} `json:"sync"`
		Health struct {
			Status string `json:"status"`
		} `json:"health"`
		Resources []struct {
			Group           string `json:"group"`
			Kind            string `json:"kind"`
			Namespace       string `json:"namespace"`
			Name            string `json:"name"`
			Status          string `json:"status"`
			RequiresPruning bool   `json:"requiresPruning"`
		} `json:"resources"`
		Conditions []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"conditions"`
		OperationState *struct {
			Phase string `json:"phase"`
		} `json:"operationState"`
	} `json:"status"`
}

// applications are the cluster's Argo CD Applications.
func (c *cluster) applications() []application {
	c.l.t.Helper()
	var list struct {
		Items []application `json:"items"`
	}
	c.getJSON(&list, "applications.argoproj.io", "--namespace", "argocd")
	return list.Items
}

// synced waits until every Application of the names is synced to the revision and healthy.
func (c *cluster) synced(ctx context.Context, revision string, names ...string) error {
	return waitFor(ctx, c.name+"'s Applications synced to "+revision, 8*time.Minute, func() error {
		out, err := c.tryKubectl("", "get", "applications.argoproj.io", "--namespace", "argocd", "-o", "json")
		if err != nil {
			return err
		}
		var list struct {
			Items []application `json:"items"`
		}
		if err := json.Unmarshal([]byte(out), &list); err != nil {
			return err
		}
		var states []string
		found := map[string]bool{}
		for _, a := range list.Items {
			found[a.Metadata.Name] = true
			if a.Status.Sync.Status != "Synced" || a.Status.Health.Status != "Healthy" || !strings.HasPrefix(a.Status.Sync.Revision, revision) {
				state := fmt.Sprintf("%s: %s/%s at %.8s", a.Metadata.Name, a.Status.Sync.Status, a.Status.Health.Status, a.Status.Sync.Revision)
				for _, cond := range a.Status.Conditions {
					state += fmt.Sprintf(" (%s: %s)", cond.Type, cond.Message)
				}
				states = append(states, state)
			}
		}
		for _, n := range names {
			if !found[n] {
				states = append(states, n+": missing")
			}
		}
		if len(states) > 0 {
			return fmt.Errorf("%s", strings.Join(states, "; "))
		}
		return nil
	})
}
