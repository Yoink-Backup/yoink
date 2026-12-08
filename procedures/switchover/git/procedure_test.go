// Package git_test runs the switchover action of the recipe switchover-git in its runtime's upstream image against a Git server, the
// Gitea project's upstream image, and a throwaway k3s cluster in which a ConfigMap stands in for the object a GitOps
// controller reports its applied revision in: the test writes that revision as the controller would. It runs only
// with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another docker-compatible CLI, such as
// podman. The checks of the recipe itself run always.
package git_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/procedures/switchover/internal/actiontest"
)

// gitea is the Git server: gitea/gitea:1.27.3-rootless.
const gitea = "docker.io/gitea/gitea@sha256:95b0ae18fb99b4a579b3dd383ea5ad8d8f77534c030c1fe554e6378ac8a5c496"

func TestTheManifestsEmbedTheScriptsAndDeclareValidActions(t *testing.T) {
	s := actiontest.Load(t, "switchover-git")
	s.Embedded(t, "switchover-git", "../kubernetes/kube.py", "git_change.py")
	s.Validate(t, "kubernetes-api")
}

// server is a Gitea with one user and its repository config, reached by the test at base and by the steps at url.
type server struct {
	t                  *testing.T
	base, user, secret string
}

func (s *server) call(method, path string, body any) map[string]any {
	s.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		s.t.Fatal(err)
	}
	req, err := http.NewRequest(method, s.base+"/api/v1"+path, bytes.NewReader(data))
	if err != nil {
		s.t.Fatal(err)
	}
	req.SetBasicAuth(s.user, s.secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		s.t.Fatalf("%s %s: %s: %s", method, path, resp.Status, raw)
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func (s *server) head() string {
	s.t.Helper()
	return s.call("GET", "/repos/"+s.user+"/config/branches/main", nil)["commit"].(map[string]any)["id"].(string)
}

func (s *server) file(path string) string {
	s.t.Helper()
	encoded := s.call("GET", "/repos/"+s.user+"/config/contents/"+path+"?ref=main", nil)["content"].(string)
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		s.t.Fatal(err)
	}
	return string(data)
}

func startGitea(t *testing.T, p *containertest.Platform, network string) (*server, string) {
	t.Helper()
	name := "yoink-gitea-" + strings.ToLower(rand.Text()[:8])
	args := []string{"run", "--detach", "--name", name, "--network", network, "--network-alias", name, "--publish", "127.0.0.1::3000",
		"--env", "GITEA__security__INSTALL_LOCK=true", "--env", "GITEA__database__DB_TYPE=sqlite3",
		"--env", "GITEA__server__ROOT_URL=http://" + name + ":3000/",
		"--tmpfs", "/var/lib/gitea:mode=1777", "--tmpfs", "/etc/gitea:mode=1777", gitea}
	if out, err := exec.Command(p.Engine.Program, args...).CombinedOutput(); err != nil {
		t.Fatalf("starting gitea: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(p.Engine.Program, "rm", "--force", name).Run() })
	s := &server{t: t, base: "http://" + p.Address(name, "3000"), user: "yoink", secret: "secret-" + rand.Text()[:12]}
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		if resp, err := http.Get(s.base + "/api/healthz"); err == nil && resp.StatusCode == http.StatusOK {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gitea did not become healthy")
		}
	}
	if out, err := exec.Command(p.Engine.Program, "exec", name, "gitea", "admin", "user", "create", "--username", s.user,
		"--password", s.secret, "--email", "yoink@example.org", "--admin", "--must-change-password=false").CombinedOutput(); err != nil {
		t.Fatalf("creating the user: %v: %s", err, out)
	}
	s.call("POST", "/user/repos", map[string]any{"name": "config", "auto_init": true, "default_branch": "main"})
	s.call("POST", "/repos/"+s.user+"/config/contents/apps/web.yaml", map[string]any{"branch": "main", "message": "seed",
		"content": base64.StdEncoding.EncodeToString([]byte("replicas: 1\n"))})
	binding := t.TempDir()
	for file, content := range map[string]string{"url": "http://" + name + ":3000/" + s.user + "/config.git", "username": s.user, "password": s.secret} {
		if err := os.WriteFile(filepath.Join(binding, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return s, binding
}

func TestTheChangeIsCommittedAndWaitedForUntilApplied(t *testing.T) {
	actiontest.Images(t)
	p := containertest.New(t)
	network := p.Network(false)
	cluster := actiontest.Kubernetes(t, p, network)
	git, repository := startGitea(t, p, network)
	cluster.Kubectl("", "create", "configmap", "applied", "--namespace", "default", "--from-literal", "revision=none")
	report := func(revision string) {
		cluster.Kubectl("", "patch", "configmap", "applied", "--namespace", "default", "--type", "merge", "-p", `{"data":{"revision":"main@sha1:`+revision+`"}}`)
	}
	r := actiontest.NewRunner(t, p, actiontest.Load(t, "switchover-git"), network)
	bindings := map[string]string{"repository": repository, "api": cluster.Binding}
	wait := map[string]any{"waitResource": "core/configmaps", "waitNamespace": "default", "waitName": "applied", "revisionField": "data.revision"}
	with := func(extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range wait {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}

	// pushed straight to main; the controller has not applied it yet
	change := with(map[string]any{"path": "apps/web.yaml", "template": "replicas: ${replicas}\n", "values": []string{"replicas=3"}, "timeout": "0s"})
	res := r.Must(t, 1, "git-commit-and-wait", "run", change, bindings)
	if res.Summary["commit"] != git.head() || git.file("apps/web.yaml") != "replicas: 3\n" {
		t.Fatalf("the run did not push its commit to main: %v", res.Summary)
	}
	r.Must(t, 1, "git-commit-and-wait", "check", change, bindings)
	report(git.head())
	r.Must(t, 0, "git-commit-and-wait", "check", change, bindings)
	if res := r.Must(t, 0, "git-commit-and-wait", "run", change, bindings); res.Summary["commit"] != nil {
		t.Fatalf("a second run committed again: %v", res.Summary)
	}
	r.Must(t, 0, "git-commit-and-wait", "undo", with(map[string]any{"waitResource": "", "path": "apps/web.yaml", "template": "x"}), bindings)
	if got := git.file("apps/web.yaml"); got != "replicas: 1\n" {
		t.Fatalf("after the undo: %q", got)
	}

	// pushed for review; a person squash-merges it, and the controller applies a later commit
	review := with(map[string]any{"path": "apps/db.yaml", "template": "size: small\n", "reviewBranch": "switchover-db", "timeout": "0s"})
	res = r.Must(t, 1, "git-commit-and-wait", "run", review, bindings)
	if res.Summary["pushedTo"] != "switchover-db" || !strings.Contains(res.Summary["waiting"].(string), "does not hold") {
		t.Fatalf("the run for review: %v", res.Summary)
	}
	pr := git.call("POST", "/repos/"+git.user+"/config/pulls", map[string]any{"head": "switchover-db", "base": "main", "title": "Switchover: db"})
	git.call("POST", "/repos/"+git.user+"/config/pulls/"+jsonNumber(pr["number"])+"/merge", map[string]any{"Do": "squash"})
	git.call("POST", "/repos/"+git.user+"/config/contents/apps/later.yaml", map[string]any{"branch": "main", "message": "later",
		"content": base64.StdEncoding.EncodeToString([]byte("later\n"))})
	r.Must(t, 1, "git-commit-and-wait", "check", review, bindings)
	report(git.head())
	r.Must(t, 0, "git-commit-and-wait", "check", review, bindings)
	r.Must(t, 0, "git-commit-and-wait", "run", with(map[string]any{"path": "apps/db.yaml", "template": "size: small\n", "timeout": "30s"}), bindings)
}

func jsonNumber(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
