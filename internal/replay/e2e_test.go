package replay_test

// The replay's end-to-end test: a real point of the test's own procedure (testdata/secrets-raft.yaml), captured in its
// runtimes' upstream images from a real source, sealed, written to a repository and read back by the offline restore,
// then replayed by `yoink --offline replay` into the target profile's recovery service started locally. It needs a
// container engine (podman or docker, YOINK_ENGINE names one) and pulls the images from their registries, so it runs
// only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job). The recipes' own end-to-end tests live with them
// (procedures/<recipe>).

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// storeConfig is the secrets store server's configuration on Raft with the static seal key of /tmp/seal-key, as the test
// procedure's recovery service mounts it (testdata/secrets-raft.yaml).
const storeConfig = `ui = false
disable_mlock = true
listener "tcp" {
  address         = "0.0.0.0:8200"
  cluster_address = "127.0.0.1:8201"
  tls_disable     = true
}
seal "static" {
  current_key_id = "seal-1"
  current_key    = "file:///tmp/seal-key"
}
storage "raft" {
  path    = "/openbao/raft"
  node_id = "restore"
}
api_addr     = "http://127.0.0.1:8200"
cluster_addr = "http://127.0.0.1:8201"
`

// keyManager is the test's stand-in for a key manager: it answers the sealed key's plaintext to the one token, for the
// one key and ciphertext, as a cloud key manager decrypts a ciphertext for a key its caller may use.
const keyManager = `
import json, os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.headers.get("Authorization") != "Bearer " + os.environ["TOKEN"] or body != {"keyID": "seal", "ciphertext": os.environ["CIPHERTEXT"]}:
            self.send_error(403); return
        answer = json.dumps({"plaintext": os.environ["PLAINTEXT"]}).encode()
        self.send_response(200); self.send_header("Content-Length", str(len(answer))); self.end_headers(); self.wfile.write(answer)
ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
`

func TestARaftSecretsStorePointReplaysIntoAThrowawayServerUnsealedByAKeyManager(t *testing.T) {
	l := replaytest.NewLab(t)
	objs := replaytest.LiveDeclarations(t, "testdata/secrets-raft.yaml")
	byKind := func(kind, name string) *unstructured.Unstructured {
		for _, o := range objs {
			if o.GetKind() == kind && o.GetName() == name {
				return o
			}
		}
		t.Fatalf("no %s %s", kind, name)
		return nil
	}
	digest, _, _ := unstructured.NestedString(byKind("BackupRuntime", "secrets-store").Object, "spec", "image", "digest")
	image := "quay.io/openbao/openbao@" + digest
	python := "docker.io/library/python@sha256:3c5426211a36454d7a58b31e306cfefaac2c63b016e9f1a067b652ec602a4d15"

	// the source: the secrets store on Raft, sealed with a static key, initialized
	seal := make([]byte, 32)
	if _, err := rand.Read(seal); err != nil {
		t.Fatal(err)
	}
	sealHex := fmt.Sprintf("%x", seal)
	conf := filepath.Join(l.Dir, "source")
	if err := os.MkdirAll(conf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conf, "source.hcl"), []byte(strings.ReplaceAll(storeConfig, "file:///tmp/seal-key", "file:///source/seal-key")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conf, "seal-key"), []byte(sealHex), 0o644); err != nil {
		t.Fatal(err)
	}
	source := "store-" + l.Network
	l.Do("run", "-d", "--name", source, "--network", l.Network, "--network-alias", "store", "--tmpfs", "/openbao/raft:mode=1777",
		"-v", conf+":/source:ro", "-e", "BAO_ADDR=http://127.0.0.1:8200", "--entrypoint", "bao", image, "server", "-config=/source/source.hcl")
	t.Cleanup(func() { _ = exec.Command(l.Engine.Program, "rm", "-f", source).Run() })
	var initOut string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		out, err := exec.Command(l.Engine.Program, "exec", "-e", "BAO_ADDR=http://127.0.0.1:8200", source, "bao", "operator", "init",
			"-recovery-shares=1", "-recovery-threshold=1", "-format=json").CombinedOutput()
		if err == nil {
			initOut = string(out)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the source did not initialize: %s", out)
		}
	}
	var initialized struct {
		RootToken string `json:"root_token"`
	}
	if err := json.Unmarshal([]byte(initOut), &initialized); err != nil || initialized.RootToken == "" {
		t.Fatalf("init: %v", err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		if exec.Command(l.Engine.Program, "exec", "-e", "BAO_ADDR=http://127.0.0.1:8200", source, "sh", "-c", "bao status | grep -Eq '^HA Mode +active'").Run() == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the source did not become active")
		}
	}

	// the capture, a point of it, and the offline restore that reads it back
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "DataSet", "spec": map[string]any{
		"subjectRef":   map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet", "name": "secrets-store"},
		"procedureRef": map[string]any{"kind": "BackupProcedure", "name": "secrets-raft-v1"},
	}}}
	ds.SetNamespace("vault")
	ds.SetName("secrets-raft")
	ds = replaytest.Live(ds)
	c := enrollment.CaptureCatalog{Version: 1, Cluster: "region-a-cluster", SubjectUID: "uid-subject", DataSet: ds,
		Procedure: byKind("BackupProcedure", "secrets-raft-v1"), Profile: byKind("RecoveryTargetProfile", "secrets-raft-drill"),
		RecoveryServices: []*unstructured.Unstructured{byKind("RecoveryService", "secrets-raft")},
		Runtimes:         []*unstructured.Unstructured{byKind("BackupRuntime", "key-manager-client"), byKind("BackupRuntime", "secrets-store")}}
	catalog, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	decls, err := replay.ParseDeclarations(mustRead(t, "testdata/secrets-raft.yaml"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	captured, err := replay.Capture(t.Context(), replay.CaptureOptions{
		Catalog: catalog, Parent: l.Dir, Worker: l.Worker, Engine: l.Engine, Network: l.Network, Out: replaytest.Writer{T: t}, Err: replaytest.Writer{T: t}, Current: decls,
		Bindings: map[string]map[string]string{"snapshotReader": {"address": "http://store:8200", "token": initialized.RootToken}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rp := replaytest.NewRepo(t)
	point := repository.DataSet{Cluster: "region-a-cluster", Namespace: "vault", Name: "secrets-raft"}
	rp.Seal(t, point, "20261130t040000z", catalog, captured)
	restored := t.TempDir()
	tarPath := rp.Restore(t, point, restored)

	// the key manager's stand-in, which only the prepare step reaches, and the target's configuration
	l.Do("run", "-d", "--name", "km-"+l.Network, "--network", l.Network, "--network-alias", "km", "-e", "TOKEN=km-token",
		"-e", "CIPHERTEXT=sealed-ciphertext", "-e", "PLAINTEXT="+sealHex, "-v", replaytest.WriteFile(t, l.Dir, "km.py", keyManager)+":/km.py:ro", python, "python3", "/km.py")
	t.Cleanup(func() { _ = exec.Command(l.Engine.Program, "rm", "-f", "km-"+l.Network).Run() })
	configMap := filepath.Join(l.Dir, "store-restore")
	if err := os.MkdirAll(configMap, 0o755); err != nil {
		t.Fatal(err)
	}
	replaytest.WriteFile(t, configMap, "restore.hcl", storeConfig)
	keys := replaytest.WriteKeys(t, l.Dir, "seal.env", map[string]string{"endpoint": "http://km:8080", "token": "km-token", "keyID": "seal", "ciphertext": "sealed-ciphertext"})
	var code int
	var out string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		code, out = rp.Offline(t, "replay", tarPath, "--in", t.TempDir(), "--catalog", "testdata/secrets-raft.yaml", "--worker", l.Worker,
			"--engine", filepath.Base(l.Engine.Program), "--bind", "sealKey="+keys, "--config-map", "store-restore="+configMap, "--network", l.Network)
		// the stand-in may not listen yet when the first prepare step asks it
		if code == 0 || !strings.Contains(out, "prepare-1 failed") || time.Now().After(deadline) {
			break
		}
	}
	t.Log(out)
	report := replaytest.ReadReport(t, out)
	if code != 0 || report.Outcome != replay.Succeeded || report.Target != "services" || replaytest.Phases(report)["prepare"] != 1 || replaytest.Phases(report)["restore"] != 1 || replaytest.Phases(report)["verify"] != 2 {
		t.Fatalf("replay: exit %d, %+v", code, report)
	}

	// a key manager that answers another key: the target never unseals and the replay fails
	keys = replaytest.WriteKeys(t, l.Dir, "wrong.env", map[string]string{"endpoint": "http://km:8080", "token": "another-token", "keyID": "seal", "ciphertext": "sealed-ciphertext"})
	code, out = rp.Offline(t, "replay", tarPath, "--in", t.TempDir(), "--catalog", "testdata/secrets-raft.yaml", "--worker", l.Worker,
		"--engine", filepath.Base(l.Engine.Program), "--bind", "sealKey="+keys, "--config-map", "store-restore="+configMap, "--network", l.Network)
	if report := replaytest.ReadReport(t, out); code != 1 || report.Outcome != replay.Failed || !strings.Contains(report.Message, "prepare-1") {
		t.Fatalf("a refused key manager: exit %d, %+v", code, report)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
