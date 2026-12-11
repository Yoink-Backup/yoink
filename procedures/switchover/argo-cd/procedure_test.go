// Package argocd_test runs the switchover actions of the recipe switchover-argo-cd in their runtime's upstream Python image against a
// throwaway k3s cluster with Argo CD's Application definition (testdata/application-crd.yaml, Argo CD v3.6.1's
// manifests/crds/application-crd.yaml) and Applications whose status the test writes as Argo CD's controller would:
// the actions read only that status, so no controller runs. It runs only with YOINK_PROCEDURE_IMAGES=1 (the
// pipeline's procedures job); DOCKER names another docker-compatible CLI, such as podman. The checks of the recipe
// itself run always.
package argocd_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/procedures/switchover/internal/actiontest"
)

func TestTheManifestsEmbedTheScriptsAndDeclareValidActions(t *testing.T) {
	s := actiontest.Load(t, "switchover-argo-cd")
	s.Embedded(t, "switchover-argo-cd", "../kubernetes/kube.py", "argo_cd.py")
	s.Validate(t, "kubernetes-api")
}

func testdata(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// application creates an Application with a status, as Argo CD's controller would have written it.
func application(c *actiontest.Cluster, name, labels, status string) {
	c.Apply(`{"apiVersion": "argoproj.io/v1alpha1", "kind": "Application", "metadata": {"name": "` + name + `", "namespace": "argocd", "labels": ` + labels + `},
	 "spec": {"project": "default", "source": {"repoURL": "https://git.example.org/config.git", "path": "` + name + `", "targetRevision": "main"},
	  "destination": {"server": "https://kubernetes.default.svc", "namespace": "app"}}}`)
	c.SetStatus("applications.argoproj.io", "argocd", name, status, false)
}

func TestTheActionsReadAndRegisterWithArgoCD(t *testing.T) {
	actiontest.Images(t)
	p := containertest.New(t)
	network := p.Network(false)
	cluster := actiontest.Kubernetes(t, p, network)
	cluster.Apply(testdata(t, "application-crd.yaml"))
	cluster.Apply(actiontest.BucketCRD)
	cluster.Kubectl("", "wait", "--for", "condition=Established", "crd/applications.argoproj.io", "crd/buckets.example.org")
	cluster.Kubectl("", "create", "namespace", "argocd")
	cluster.Kubectl("", "create", "namespace", "app")
	r := actiontest.NewRunner(t, p, actiontest.Load(t, "switchover-argo-cd"), network)
	api := map[string]string{"api": cluster.Binding}

	t.Run("argo-await-synced", func(t *testing.T) {
		application(cluster, "web", `{"tier": "web"}`, `{"sync": {"status": "Synced", "revision": "abc123def"}, "health": {"status": "Healthy"}}`)
		r.Must(t, 0, "argo-await-synced", "run", map[string]any{"selector": "tier=web", "revision": "abc123", "timeout": "30s"}, api)
		r.Must(t, 1, "argo-await-synced", "check", map[string]any{"applications": []string{"web"}, "revision": "fff"}, api)
		application(cluster, "prunes", `{"tier": "data"}`, `{"sync": {"status": "OutOfSync"}, "health": {"status": "Healthy"},
		 "resources": [{"version": "v1", "kind": "ConfigMap", "namespace": "app", "name": "old", "status": "OutOfSync", "requiresPruning": true}]}`)
		res := r.Must(t, 1, "argo-await-synced", "run", map[string]any{"applications": []string{"prunes"}, "failOn": []string{"pendingPrune"}, "timeout": "5m"}, api)
		if !strings.Contains(res.Stdout, "core/ConfigMap app/old") {
			t.Fatalf("the summary names no resource pending prune: %s", res.Stdout)
		}
		// an OutOfSync Application fails a step with failOn outOfSync at once, not at its timeout
		res = r.Must(t, 1, "argo-await-synced", "run", map[string]any{"applications": []string{"prunes"}, "failOn": []string{"outOfSync"}, "timeout": "5m"}, api)
		if drifted, _ := res.Summary["outOfSync"].([]any); len(drifted) != 1 || drifted[0] != "prunes" {
			t.Fatalf("the summary names no OutOfSync Application: %s", res.Stdout)
		}
	})

	t.Run("argo-diff-gate", func(t *testing.T) {
		cluster.Apply(`{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "restored", "namespace": "app", "labels": {"yoink-backup.org/switchover": "run-1"}}}`)
		cluster.Apply(`{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "stale", "namespace": "app"}}`)
		application(cluster, "stores", `{}`, `{"sync": {"status": "OutOfSync"}, "health": {"status": "Missing"}, "resources": [
		 {"group": "example.org", "version": "v1", "kind": "Bucket", "name": "data", "status": "OutOfSync", "health": {"status": "Missing"}},
		 {"version": "v1", "kind": "ConfigMap", "namespace": "app", "name": "restored", "status": "OutOfSync", "requiresPruning": true},
		 {"version": "v1", "kind": "ConfigMap", "namespace": "app", "name": "stale", "status": "OutOfSync", "requiresPruning": true},
		 {"group": "apps", "version": "v1", "kind": "Deployment", "namespace": "app", "name": "web", "status": "OutOfSync", "health": {"status": "Healthy"}}]}`)
		res := r.Must(t, 1, "argo-diff-gate", "run", map[string]any{"applications": []string{"stores"}}, api)
		blocked, _ := res.Summary["blocked"].(map[string]any)["stores"].(map[string]any)
		if len(blocked) != 2 || blocked["example.org/Bucket data"] == nil || blocked["core/ConfigMap app/restored"] == nil {
			t.Fatalf("blocked: %v", res.Summary["blocked"])
		}
		differences, _ := res.Summary["differences"].(map[string]any)["stores"].(map[string]any)
		if differences["core/ConfigMap app/stale"] != "would be pruned" || differences["apps/Deployment app/web"] != "out of sync" {
			t.Fatalf("differences: %v", res.Summary["differences"])
		}
		r.Must(t, 0, "argo-diff-gate", "check", map[string]any{"applications": []string{"web"}}, api)
	})

	t.Run("argo-sync", func(t *testing.T) {
		// the Applications of the held namespace app: web is synced and left alone, a failed one gets a sync requested
		// with its own options, which Argo CD's schema takes (no controller runs here, so the run waits in vain)
		with := map[string]any{"namespaces": []string{"app"}, "timeout": "5s"}
		cluster.Apply(`{"apiVersion": "argoproj.io/v1alpha1", "kind": "Application", "metadata": {"name": "held", "namespace": "argocd"},
		 "spec": {"project": "default", "source": {"repoURL": "https://git.example.org/config.git", "path": "held", "targetRevision": "main"},
		  "destination": {"server": "https://kubernetes.default.svc", "namespace": "app"},
		  "syncPolicy": {"automated": {"prune": true}, "syncOptions": ["ServerSideApply=true"], "retry": {"limit": 3}}}}`)
		cluster.SetStatus("applications.argoproj.io", "argocd", "held", `{"sync": {"status": "OutOfSync"}, "health": {"status": "Missing"}, "operationState": {"operation": {"sync": {}}, "phase": "Failed", "message": "refused", "startedAt": "2026-12-01T09:00:00Z"}}`, false)
		r.Must(t, 1, "argo-sync", "check", with, api)
		r.Must(t, 1, "argo-sync", "run", with, api)
		if got := cluster.Kubectl("", "get", "application", "held", "--namespace", "argocd", "-o", "jsonpath={.operation.sync.syncOptions} {.operation.retry.limit} {.operation.sync.prune} {.operation.info[0].name}"); got != `["ServerSideApply=true"] 3 true yoink-switchover-request` {
			t.Fatalf("the requested operation: %s", got)
		}
		if got := cluster.Kubectl("", "get", "application", "web", "--namespace", "argocd", "-o", "jsonpath={.operation}"); got != "" {
			t.Fatalf("a synced Application got an operation: %s", got)
		}
		cluster.Kubectl("", "delete", "application", "held", "--namespace", "argocd")
		// an automated sync that retries an older revision for longer than staleAfter is terminated, as argocd app
		// terminate-op does, through the Application itself, which has no status subresource
		cluster.Apply(`{"apiVersion": "argoproj.io/v1alpha1", "kind": "Application", "metadata": {"name": "stuck", "namespace": "argocd"},
		 "spec": {"project": "default", "source": {"repoURL": "https://git.example.org/config.git", "path": "stuck", "targetRevision": "main"},
		  "destination": {"server": "https://kubernetes.default.svc", "namespace": "app"}, "syncPolicy": {"automated": {}}},
		 "operation": {"initiatedBy": {"automated": true}, "sync": {"revision": "old"}}}`)
		cluster.SetStatus("applications.argoproj.io", "argocd", "stuck", `{"sync": {"status": "OutOfSync", "revision": "new"}, "health": {"status": "Degraded"}, "operationState": {"operation": {"sync": {"revision": "old"}}, "phase": "Running", "startedAt": "2026-12-01T09:00:00Z"}}`, false)
		r.Must(t, 1, "argo-sync", "run", with, api)
		if got := cluster.Kubectl("", "get", "application", "stuck", "--namespace", "argocd", "-o", "jsonpath={.status.operationState.phase}"); got != "Terminating" {
			t.Fatalf("the stale operation's phase: %s", got)
		}
		cluster.Kubectl("", "delete", "application", "stuck", "--namespace", "argocd")
	})

	t.Run("argo-register-cluster", func(t *testing.T) {
		target := t.TempDir()
		for file, content := range map[string]string{"server": "https://api.target.example.org:6443", "token": "target-token", "ca.crt": "target CA\n"} {
			if err := os.WriteFile(filepath.Join(target, file), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		bindings := map[string]string{"hub": cluster.Binding, "cluster": target}
		with := map[string]any{"name": "target", "labels": []string{"stage=dr"}}
		r.Must(t, 1, "argo-register-cluster", "check", with, bindings)
		r.Must(t, 0, "argo-register-cluster", "run", with, bindings)
		r.Must(t, 0, "argo-register-cluster", "run", with, bindings)
		r.Must(t, 0, "argo-register-cluster", "check", with, bindings)
		if got := cluster.Kubectl("", "get", "secret", "cluster-target", "--namespace", "argocd", "-o", "jsonpath={.metadata.labels}"); got != `{"argocd.argoproj.io/secret-type":"cluster","stage":"dr"}` {
			t.Fatalf("the cluster Secret's labels: %s", got)
		}
		if got := cluster.Kubectl("", "get", "secret", "cluster-target", "--namespace", "argocd", "-o", "go-template={{.data.server | base64decode}}"); got != "https://api.target.example.org:6443" {
			t.Fatalf("the cluster Secret's server: %s", got)
		}
		// the second run found it registered and kept the first run's record: the undo deletes the Secret
		r.Must(t, 0, "argo-register-cluster", "undo", nil, bindings)
		if got := cluster.Kubectl("", "get", "secrets", "--namespace", "argocd", "-o", "name"); strings.Contains(got, "cluster-target") {
			t.Fatalf("the undo left the cluster Secret: %s", got)
		}
		cluster.Kubectl("", "create", "secret", "generic", "cluster-target", "--namespace", "argocd", "--from-literal", "name=other")
		cluster.Kubectl("", "annotate", "secret", "cluster-target", "--namespace", "argocd", "argocd.argoproj.io/tracking-id=hub:/Secret:argocd/cluster-target")
		if res := r.Must(t, 1, "argo-register-cluster", "run", with, bindings); res.Summary["refused"] == nil {
			t.Fatalf("a tracked Secret was not refused: %s", res.Stdout)
		}
	})
}
