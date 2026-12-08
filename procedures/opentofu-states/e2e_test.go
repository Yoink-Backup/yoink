package opentofustates_test

// The recipe's end-to-end tests: real points of its procedures, captured in their runtimes' upstream images from a
// real source, sealed, written to a repository and read back by the offline restore, then replayed by
// `yoink --offline replay` into the target profile's recovery service started locally, and into an existing endpoint.
// They need a container engine (podman or docker, YOINK_ENGINE names one) and pull the images from their registries,
// so they run only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job).

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fakeGitLab answers tofu_states.py capture's two requests, GitLab's GraphQL state list and a state version, from the
// upstream Python image: a test stand-in for a GitLab, which no image of the procedure provides.
const fakeGitLab = `
import json, sys, urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
STATES = {"network": '{"version":4,"serial":3,"lineage":"n","outputs":{"name":{"value":"it''s"}}}', "prod/cluster": '{"version":4,"serial":7,"lineage":"p"}'}
SERIALS = {"network": 3, "prod/cluster": 7}
class Handler(BaseHTTPRequestHandler):
    def reply(self, body):
        self.send_response(200); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_POST(self):
        if self.headers.get("Authorization") != "Bearer token": self.send_error(401); return
        self.rfile.read(int(self.headers["Content-Length"]))
        nodes = [{"name": n, "latestVersion": {"serial": s}} for n, s in SERIALS.items()]
        self.reply(json.dumps({"data": {"project": {"terraformStates": {"nodes": nodes, "pageInfo": {"hasNextPage": False, "endCursor": None}}}}}).encode())
    def do_GET(self):
        if self.headers.get("Authorization") != "Bearer token": self.send_error(401); return
        parts = self.path.split("/")
        name = urllib.parse.unquote(parts[-3])
        self.reply(STATES[name].encode())
ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
`

func TestAnOpenTofuStatesPointReplaysIntoItsRecoveryService(t *testing.T) {
	l := replaytest.NewLab(t)
	objs := recipe.Objects(t, "postgres", "opentofu-states")
	python := replaytest.Find(t, objs, "ClusterBackupRuntime", "opentofu-states")
	var rt struct {
		Image struct {
			Digest  string `json:"digest"`
			Sources []struct {
				Registry string `json:"registry"`
			} `json:"sources"`
		} `json:"image"`
	}
	if err := api.Decode(python.Object, &rt, "spec"); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(l.Dir, "gitlab.py")
	if err := os.WriteFile(script, []byte(fakeGitLab), 0o644); err != nil {
		t.Fatal(err)
	}
	l.Do("run", "-d", "--name", "gitlab-"+l.Network, "--network", l.Network, "--network-alias", "gitlab", "-v", script+":/gitlab.py:ro",
		rt.Image.Sources[0].Registry+"@"+rt.Image.Digest, "python3", "/gitlab.py")
	t.Cleanup(func() { _ = exec.Command(l.Engine.Program, "rm", "-f", "gitlab-"+l.Network).Run() })
	// the operator's parameter source: their GitLab and project
	catalog := replaytest.Catalog(t, objs, "region-a-cluster", "shop", "states", "opentofu-states-v1", func(p *unstructured.Unstructured) {
		if err := unstructured.SetNestedStringSlice(p.Object, []string{"--url", "http://gitlab:8080", "--project", "group/project"}, "spec", "parameters", "source"); err != nil {
			t.Fatal(err)
		}
	})
	var captured replay.Captured
	var err error
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		captured, err = replay.Capture(t.Context(), replay.CaptureOptions{
			Catalog: catalog, Parent: l.Dir, Worker: l.Worker, Engine: l.Engine, Network: l.Network, Out: replaytest.Writer{T: t}, Err: replaytest.Writer{T: t},
			Current: replaytest.Declarations(t, objs), Bindings: map[string]map[string]string{"stateReader": {"token": "token"}},
		})
		if err == nil || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(captured.Evidence) != 3 {
		t.Fatalf("captured %+v", captured.Evidence)
	}
	rp := replaytest.NewRepo(t)
	ds := repository.DataSet{Cluster: "region-a-cluster", Namespace: "shop", Name: "states"}
	rp.Seal(t, ds, "20261130t040000z", catalog, captured)
	restored := t.TempDir()
	point := rp.Restore(t, ds, restored)
	decls := replaytest.WriteDeclarations(t, restored, objs)
	// the PostgreSQL image from a retained recovery bundle: an OCI layout of the image by its digest, as skopeo copies it
	server := replaytest.Find(t, objs, "ClusterBackupRuntime", "postgres-17-server")
	if err := api.Decode(server.Object, &rt, "spec"); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(l.Dir, "bundle")
	if out, err := exec.Command("skopeo", "copy", "--quiet", "docker://"+rt.Image.Sources[0].Registry+"@"+rt.Image.Digest, "oci:"+bundle).CombinedOutput(); err != nil {
		t.Fatalf("skopeo copies the image into a bundle layout: %v\n%s", err, out)
	}
	code, out := rp.Offline(t, "replay", point, "--in", t.TempDir(), "--catalog", decls, "--worker", l.Worker,
		"--engine", filepath.Base(l.Engine.Program), "--bundle", bundle)
	t.Log(out)
	report := replaytest.ReadReport(t, out)
	if code != 0 || report.Outcome != replay.Succeeded || report.Target != "services" || replaytest.Phases(report)["restore"] != 1 || replaytest.Phases(report)["verify"] != 1 {
		t.Fatalf("replay: exit %d, %+v", code, report)
	}
	if !strings.Contains(out, "image "+rt.Image.Digest+" from the recovery bundle 1, verified") {
		t.Fatal("the image did not come from the bundle")
	}

	// With an existing target, both load and verification use the operator's selected database.
	password := rand.Text()
	target := recipe.Postgres(l, recipe.Image(t, objs, "postgres-17-server"), password)
	recipe.SQL(l, target, "postgres", "CREATE DATABASE restored")
	binding := replaytest.WriteKeys(t, t.TempDir(), "target.env", map[string]string{
		"host": target, "port": "5432", "dbname": "postgres", "username": "postgres", "password": password, "sslmode": "disable",
	})
	code, out = rp.Offline(t, "replay", point, "--in", t.TempDir(), "--catalog", decls, "--worker", l.Worker,
		"--engine", filepath.Base(l.Engine.Program), "--network", l.Network, "--value", "database=restored",
		"--bind", "targetWriter="+binding, "--bind", "targetReader="+binding)
	if code != 0 {
		t.Fatalf("replay exited with %d: %s", code, out)
	}
	if got := recipe.SQL(l, target, "postgres", "SELECT to_regnamespace('terraform_remote_state') IS NULL"); got != "t" {
		t.Fatal("replay wrote state to the connection's default database")
	}
	if got := recipe.SQL(l, target, "restored", "SELECT name, data::json->>'serial' FROM terraform_remote_state.states ORDER BY name"); got != "network|3\nprod/cluster|7" {
		t.Fatalf("restored states: %s", got)
	}
}
