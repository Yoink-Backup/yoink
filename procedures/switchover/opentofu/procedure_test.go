// Package opentofu_test runs the switchover actions of the recipe switchover-opentofu in their runtime's image, the OpenTofu project's,
// against a configuration of OpenTofu's built-in provider (testdata/module) served as an archive, with its state in an
// HTTP backend (testdata/server.py in the Python image of the other actions). It runs only with
// YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another docker-compatible CLI, such as podman.
// The checks of the recipe itself run always.
package opentofu_test

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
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

// python is the image the server runs in: python:3.15.2-slim-trixie, the other actions' runtime.
const python = "docker.io/library/python@sha256:3c5426211a36454d7a58b31e306cfefaac2c63b016e9f1a067b652ec602a4d15"

func TestTheManifestsEmbedTheScriptsAndDeclareValidActions(t *testing.T) {
	s := actiontest.Load(t, "switchover-opentofu")
	s.Embedded(t, "switchover-opentofu", "tofu.sh")
	s.Validate(t)
}

// archive writes testdata/module as module.tar.gz into dir.
func archive(t *testing.T, dir string) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, "module.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	data, err := os.ReadFile("testdata/module/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "main.tf", Mode: 0o644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}

// keep copies the plan binding a step left in /work/out/plan, since the next step's run starts with an empty out.
func keep(t *testing.T, r *actiontest.Runner) string {
	t.Helper()
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join(r.Work, "out", "plan", "plan.tfplan"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plan.tfplan"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAPlanIsAppliedExactly(t *testing.T) {
	actiontest.Images(t)
	p := containertest.New(t)
	network := p.Network(false)
	served := t.TempDir()
	archive(t, served)
	script, err := filepath.Abs("testdata/server.py")
	if err != nil {
		t.Fatal(err)
	}
	server := p.Start(replay.Container{Image: python, Network: network, Alias: "tofu-server", Entrypoint: "python3",
		Args: []string{"/server.py", "/srv", "8080"}, Publish: []string{"8080"}, Security: coordinator.ContainerSecurity(0, nil),
		Mounts: []replay.Mount{{Source: script, Target: "/server.py", ReadOnly: true}, {Source: served, Target: "/srv", ReadOnly: true}}})
	p.Ready(server, []string{"python3", "-c", "import urllib.request; urllib.request.urlopen('http://localhost:8080/module.tar.gz')"}, time.Minute)
	backend := t.TempDir()
	for name, value := range map[string]string{"TF_HTTP_ADDRESS": "http://tofu-server:8080/state", "TF_HTTP_USERNAME": "user", "TF_HTTP_PASSWORD": "secret"} {
		if err := os.WriteFile(filepath.Join(backend, name), []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	state := func() string {
		req, _ := http.NewRequest("GET", "http://"+p.Address(server, "8080")+"/state", nil)
		req.SetBasicAuth("user", "secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		var s struct {
			Outputs map[string]struct{ Value any } `json:"outputs"`
		}
		_ = json.Unmarshal(data, &s)
		if o, ok := s.Outputs["name"]; ok {
			return o.Value.(string)
		}
		return ""
	}
	r := actiontest.NewRunner(t, p, actiontest.Load(t, "switchover-opentofu"), network)
	module := "http://tofu-server:8080/module.tar.gz"
	plan := func(name string, allow string, code int) (actiontest.Result, string) {
		res := r.Must(t, code, "tofu-plan", "run", map[string]any{"module": module, "vars": []string{"name=" + name}, "allowDestroy": allow},
			map[string]string{"backend": backend})
		if code != 0 {
			return res, ""
		}
		return res, keep(t, r)
	}
	apply := func(planDir string, code int) {
		r.Must(t, code, "tofu-apply-plan", "run", map[string]any{"module": module}, map[string]string{"backend": backend, "plan": planDir})
	}

	res, first := plan("a", "false", 0)
	if res.Summary["create"] != 1.0 || res.Summary["changes"] != true {
		t.Fatalf("the first plan: %v", res.Summary)
	}
	if text, _ := os.ReadFile(filepath.Join(r.Work, "out", "plan.txt")); !strings.Contains(string(text), "terraform_data.record will be created") {
		t.Fatalf("the plan's text: %s", text)
	}
	check := map[string]any{"module": module, "vars": []string{"name=a"}}
	r.Must(t, 1, "tofu-apply-plan", "check", check, map[string]string{"backend": backend, "plan": first})
	apply(first, 0)
	r.Must(t, 0, "tofu-apply-plan", "check", check, map[string]string{"backend": backend, "plan": first})
	if got := state(); got != "a" {
		t.Fatalf("the state's output after the apply: %q", got)
	}

	// a replacement needs allowDestroy; a plan made before the state changed is refused
	if res, _ := plan("b", "false", 1); res.Summary["replace"] != 1.0 || res.Summary["ok"] != false {
		t.Fatalf("a plan that replaces: %v", res.Summary)
	}
	_, stale := plan("b", "true", 0)
	_, newer := plan("c", "true", 0)
	apply(newer, 0)
	apply(stale, 1)
	if got := state(); got != "c" {
		t.Fatalf("the state's output after a stale plan: %q", got)
	}

	r.Must(t, 0, "tofu-destroy-plan", "run", map[string]any{"module": module, "vars": []string{"name=c"}}, map[string]string{"backend": backend})
	destroy := keep(t, r)
	apply(destroy, 0)
	r.Must(t, 0, "tofu-apply-plan", "check", map[string]any{"module": module, "vars": []string{"name=c"}, "destroy": "true"},
		map[string]string{"backend": backend, "plan": destroy})
	if got := state(); got != "" {
		t.Fatalf("the state's output after the destroy: %q", got)
	}
}
