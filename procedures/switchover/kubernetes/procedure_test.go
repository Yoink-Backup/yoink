// Package kubernetes_test runs the switchover actions of the recipe switchover-kubernetes in their runtime's upstream Python image
// against a throwaway k3s cluster (actiontest.Kubernetes) and an HTTP server in the same image. It runs only with
// YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another docker-compatible CLI, such as podman.
// The checks of the recipe itself run always.
package kubernetes_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/procedures/switchover/internal/actiontest"
)

func TestTheManifestsEmbedTheScriptsAndDeclareValidActions(t *testing.T) {
	s := actiontest.Load(t, "switchover-kubernetes")
	s.Embedded(t, "switchover-kubernetes", "kube.py", "kubernetes.py")
	s.Validate(t, "kubernetes-api")
}

func TestTheActionsDriveAThrowawayCluster(t *testing.T) {
	actiontest.Images(t)
	p := containertest.New(t)
	network := p.Network(false)
	cluster := actiontest.Kubernetes(t, p, network)
	r := actiontest.NewRunner(t, p, actiontest.Load(t, "switchover-kubernetes"), network)
	api := map[string]string{"api": cluster.Binding}

	t.Run("wait-rollouts", func(t *testing.T) {
		cluster.Kubectl("", "create", "namespace", "app")
		cluster.Kubectl("", "create", "deployment", "web", "--namespace", "app", "--image", "example.org/web:1", "--replicas", "2")
		res := r.Must(t, 1, "wait-rollouts", "check", map[string]any{"namespaces": []string{"app"}}, api)
		if !strings.Contains(res.Stdout, "apps/Deployment app/web") {
			t.Fatalf("the summary names no Deployment: %s", res.Stdout)
		}
		// the controllers made the Pods; a kubelet would report them ready
		for deadline := time.Now().Add(time.Minute); cluster.SetPodsReady("app", "app=web") < 2; time.Sleep(time.Second) {
			if time.Now().After(deadline) {
				t.Fatal("the Deployment's Pods were not created")
			}
		}
		r.Must(t, 0, "wait-rollouts", "run", map[string]any{"namespaces": []string{"app"}, "timeout": "60s"}, api)
		r.Must(t, 0, "wait-rollouts", "check", nil, api)
	})

	t.Run("wait-condition", func(t *testing.T) {
		with := map[string]any{"resource": "apps/deployments", "namespace": "app", "name": "web", "condition": "Available=True",
			"field": "status.readyReplicas=2", "timeout": "60s"}
		r.Must(t, 0, "wait-condition", "run", with, api)
		with = map[string]any{"resource": "apps/deployments", "namespace": "app", "selector": "app=web", "condition": "Available=True"}
		r.Must(t, 0, "wait-condition", "check", with, api)
		with = map[string]any{"resource": "core/configmaps", "namespace": "app", "selector": "absent=yes", "timeout": "2s"}
		if res := r.Must(t, 1, "wait-condition", "run", with, api); !strings.Contains(res.Stdout, "no object matches") {
			t.Fatalf("the summary does not say that nothing matched: %s", res.Stdout)
		}
	})

	t.Run("apply-manifest", func(t *testing.T) {
		cluster.Kubectl("", "create", "configmap", "settings", "--namespace", "app", "--from-literal", "mode=old")
		manifest := `[{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "settings"}, "data": {"mode": "new", "added": "yes"}},
		 {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "created"}, "data": {"k": "v"}}]`
		with := map[string]any{"manifest": manifest, "namespace": "app", "fieldManager": "switchover"}
		r.Must(t, 1, "apply-manifest", "check", with, api)
		// kubectl owns settings' data.mode: a conflict, found before anything changed
		if res := r.Must(t, 1, "apply-manifest", "run", with, api); res.Summary["conflicts"] == nil {
			t.Fatalf("the summary names no conflict: %s", res.Stdout)
		}
		if got := cluster.Kubectl("", "get", "configmaps", "--namespace", "app", "-o", "name"); strings.Contains(got, "configmap/created") {
			t.Fatalf("a conflicting apply created an object: %s", got)
		}
		with["force"] = "true"
		r.Must(t, 0, "apply-manifest", "run", with, api)
		r.Must(t, 0, "apply-manifest", "check", with, api)
		if got := cluster.Kubectl("", "get", "configmap", "settings", "--namespace", "app", "-o", "jsonpath={.data}"); got != `{"added":"yes","mode":"new"}` {
			t.Fatalf("settings after the apply: %s", got)
		}
		r.Must(t, 0, "apply-manifest", "undo", nil, api)
		if got := cluster.Kubectl("", "get", "configmap", "settings", "--namespace", "app", "-o", "jsonpath={.data}"); got != `{"mode":"old"}` {
			t.Fatalf("settings after the undo: %s", got)
		}
		if got := cluster.Kubectl("", "get", "configmaps", "--namespace", "app", "-o", "name"); strings.Contains(got, "configmap/created") {
			t.Fatalf("the undo left the created ConfigMap: %s", got)
		}
		// an object a GitOps controller tracks is refused, and nothing changes
		cluster.Kubectl("", "label", "configmap", "settings", "--namespace", "app", "argocd.argoproj.io/instance=app")
		res := r.Must(t, 1, "apply-manifest", "run", with, api)
		if _, refused := res.Summary["refused"]; !refused {
			t.Fatalf("the summary names no refused object: %s", res.Stdout)
		}
		if got := cluster.Kubectl("", "get", "configmaps", "--namespace", "app", "-o", "name"); strings.Contains(got, "configmap/created") {
			t.Fatalf("a refused apply created an object: %s", got)
		}
	})

	t.Run("smoke-http", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("<p>hello from the target</p>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		python := actiontest.Ref(r.Set.Runtimes["switchover-kubernetes"])
		web := p.Start(replay.Container{Image: python, Network: network, Alias: "web", Entrypoint: "python3",
			Args: []string{"-m", "http.server", "--directory", "/srv", "8000"}, Mounts: []replay.Mount{{Source: root, Target: "/srv", ReadOnly: true}},
			Security: coordinator.ContainerSecurity(0, nil)})
		p.Ready(web, []string{"python3", "-c", "import urllib.request; urllib.request.urlopen('http://localhost:8000/')"}, time.Minute)
		r.Must(t, 0, "smoke-http", "run", map[string]any{"url": "http://web:8000/", "contains": "hello from the target"}, nil)
		// the name the target will answer to, sent to the target before it moves there
		with := map[string]any{"url": "http://www.example.org:8000/index.html", "resolve": []string{"www.example.org:8000:web"}, "successes": "2"}
		r.Must(t, 0, "smoke-http", "run", with, nil)
		with = map[string]any{"url": "http://web:8000/absent", "timeout": "3s"}
		res := r.Must(t, 1, "smoke-http", "run", with, nil)
		if res.Summary["last"] != "status 404" {
			t.Fatalf("the summary's last answer: %v", res.Summary["last"])
		}
		// standard error, which reaches the run's log, says why on its own
		if !strings.Contains(res.Stderr, `"last": "status 404"`) {
			t.Fatalf("standard error does not say why the action failed: %q", res.Stderr)
		}
	})
}
