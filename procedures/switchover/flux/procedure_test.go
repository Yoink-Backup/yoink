// Package flux_test runs the switchover actions of the recipe switchover-flux in their runtime's upstream Python image against a
// throwaway k3s cluster with Flux's Kustomization and GitRepository definitions (testdata, from kustomize-controller
// and source-controller v1.10.1) and objects whose status the test writes as Flux's controllers would: the actions
// read only that status, so no controller runs. It runs only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures
// job); DOCKER names another docker-compatible CLI, such as podman. The checks of the recipe itself run always.
package flux_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/procedures/switchover/internal/actiontest"
)

func TestTheManifestsEmbedTheScriptsAndDeclareValidActions(t *testing.T) {
	s := actiontest.Load(t, "switchover-flux")
	s.Embedded(t, "switchover-flux", "../kubernetes/kube.py", "flux.py")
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

const sha1 = "1111111111111111111111111111111111111111"
const sha2 = "2222222222222222222222222222222222222222"

// kustomization creates a Kustomization and writes its status as kustomize-controller would.
func kustomization(c *actiontest.Cluster, name, spec, status string) {
	c.Apply(`{"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization", "metadata": {"name": "` + name + `", "namespace": "flux-system"},
	 "spec": {"interval": "10m", "path": "./` + name + `", "sourceRef": {"kind": "GitRepository", "name": "config"}, ` + spec + `}}`)
	c.SetStatus("kustomizations.kustomize.toolkit.fluxcd.io", "flux-system", name, status, true)
}

func TestTheActionsReadFlux(t *testing.T) {
	actiontest.Images(t)
	p := containertest.New(t)
	network := p.Network(false)
	cluster := actiontest.Kubernetes(t, p, network)
	cluster.Apply(testdata(t, "kustomization-crd.yaml"))
	cluster.Apply(testdata(t, "gitrepository-crd.yaml"))
	cluster.Apply(actiontest.BucketCRD)
	cluster.Kubectl("", "wait", "--for", "condition=Established", "crd/kustomizations.kustomize.toolkit.fluxcd.io",
		"crd/gitrepositories.source.toolkit.fluxcd.io", "crd/buckets.example.org")
	cluster.Kubectl("", "create", "namespace", "flux-system")
	cluster.Kubectl("", "create", "namespace", "app")
	cluster.Apply(`{"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository", "metadata": {"name": "config", "namespace": "flux-system"},
	 "spec": {"interval": "1m", "url": "https://git.example.org/config.git", "ref": {"branch": "main"}}}`)
	cluster.SetStatus("gitrepositories.source.toolkit.fluxcd.io", "flux-system", "config",
		`{"artifact": {"path": "a.tar.gz", "url": "http://source-controller/a.tar.gz", "revision": "main@sha1:`+sha2+`", "digest": "sha256:`+strings.Repeat("0", 64)+`", "lastUpdateTime": "2026-01-01T00:00:00Z"}}`, true)
	r := actiontest.NewRunner(t, p, actiontest.Load(t, "switchover-flux"), network)
	api := map[string]string{"api": cluster.Binding}
	ready := `"conditions": [{"type": "Ready", "status": "True", "reason": "ReconciliationSucceeded", "message": "Applied", "lastTransitionTime": "2026-01-01T00:00:00Z"}]`

	t.Run("flux-await-ready", func(t *testing.T) {
		kustomization(cluster, "apps", `"prune": false`, `{"observedGeneration": 1, "lastAppliedRevision": "main@sha1:`+sha2+`", `+ready+`}`)
		r.Must(t, 0, "flux-await-ready", "run", map[string]any{"kustomizations": []string{"apps"}, "revision": sha2, "timeout": "30s"}, api)
		r.Must(t, 1, "flux-await-ready", "check", map[string]any{"kustomizations": []string{"apps"}, "revision": sha1}, api)
		cluster.Kubectl("", "patch", "kustomization", "apps", "--namespace", "flux-system", "--type", "merge", "-p", `{"spec":{"suspend":true}}`)
		if res := r.Must(t, 1, "flux-await-ready", "check", map[string]any{"kustomizations": []string{"apps"}}, api); !strings.Contains(res.Stdout, "suspended") {
			t.Fatalf("a suspended Kustomization counted as ready: %s", res.Stdout)
		}
	})

	t.Run("flux-diff-gate", func(t *testing.T) {
		cluster.Apply(`{"apiVersion": "example.org/v1", "kind": "Bucket", "metadata": {"name": "data"}}`)
		cluster.Apply(`{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "restored", "namespace": "app", "labels": {"yoink-backup.org/switchover": "run-1"}}}`)
		cluster.Apply(`{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "plain", "namespace": "app"}}`)
		inventory := `"inventory": {"entries": [{"id": "_data_example.org_Bucket", "v": "v1"}, {"id": "_gone_example.org_Bucket", "v": "v1"},
		 {"id": "app_restored__ConfigMap", "v": "v1"}, {"id": "app_plain__ConfigMap", "v": "v1"}]}`
		// held, with prune on, and the source a revision ahead: what the new revision drops may be pruned
		kustomization(cluster, "stores", `"prune": true, "suspend": true`, `{"observedGeneration": 1, "lastAppliedRevision": "main@sha1:`+sha1+`", `+inventory+`}`)
		res := r.Must(t, 1, "flux-diff-gate", "run", map[string]any{"kustomizations": []string{"stores"}}, api)
		blocked, _ := res.Summary["blocked"].(map[string]any)["flux-system/stores"].(map[string]any)
		if len(blocked) != 3 || !strings.Contains(blocked["example.org/Bucket gone"].(string), "created anew") ||
			blocked["example.org/Bucket data"] == nil || blocked["core/ConfigMap app/restored"] == nil {
			t.Fatalf("blocked: %v", res.Summary["blocked"])
		}
		differences, _ := res.Summary["differences"].(map[string]any)["flux-system/stores"].(map[string]any)
		if differences["core/ConfigMap app/plain"] == nil || differences["(source)"] == nil {
			t.Fatalf("differences: %v", res.Summary["differences"])
		}
		// at the source's revision, nothing would be pruned; only the bucket that is gone would be made anew
		cluster.SetStatus("kustomizations.kustomize.toolkit.fluxcd.io", "flux-system", "stores",
			`{"observedGeneration": 1, "lastAppliedRevision": "main@sha1:`+sha2+`", `+strings.Replace(inventory, `{"id": "_gone_example.org_Bucket", "v": "v1"},`, "", 1)+`}`, true)
		r.Must(t, 0, "flux-diff-gate", "check", map[string]any{"kustomizations": []string{"stores"}}, api)
	})
}
