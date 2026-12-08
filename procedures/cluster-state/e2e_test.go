package clusterstate_test

// The recipe's end-to-end tests: real points of its procedures, captured in their runtimes' upstream images from a
// real source, sealed, written to a repository and read back by the offline restore, then replayed by
// `yoink --offline replay` into the target profile's recovery service started locally, and into an existing endpoint.
// They need a container engine (podman or docker, YOINK_ENGINE names one) and pull the images from their registries,
// so they run only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job).

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/switchover"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// seedObjects creates a namespace and a Secret in an API server through its REST API, from the upstream Python image.
const seedObjects = `
import json, os, ssl, urllib.request
ctx = ssl.create_default_context(cafile="/source/tls.crt")
def post(path, obj):
    req = urllib.request.Request(os.environ["SERVER"] + path, data=json.dumps(obj).encode(), method="POST",
                                 headers={"Authorization": "Bearer " + os.environ["TOKEN"], "Content-Type": "application/json"})
    urllib.request.urlopen(req, context=ctx, timeout=30).read()
post("/api/v1/namespaces", {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "app"}})
post("/api/v1/namespaces/app/secrets", {"apiVersion": "v1", "kind": "Secret", "metadata": {"name": "db"}, "type": "Opaque", "data": {"password": "c2VjcmV0"}})
`

func TestAClusterStatePointReplaysIntoAThrowawayAPIServerWithItsEtcd(t *testing.T) {
	l := replaytest.NewLab(t)
	const ns = "yoink"
	manifests := recipe.Manifests(t, l.Dir, "kubernetes-api", "cluster-state")
	objs := replaytest.PlatformDeclarations(t, manifests, ns)
	var svc struct {
		Args       []string `json:"args"`
		Containers []struct {
			Args []string `json:"args"`
		} `json:"containers"`
	}
	images := map[string]string{}
	for _, o := range objs {
		switch {
		case o.GetKind() == "ClusterRecoveryService":
			if err := api.Decode(o.Object, &svc, "spec"); err != nil {
				t.Fatal(err)
			}
		case o.GetKind() == "ClusterBackupRuntime":
			digest, _, _ := unstructured.NestedString(o.Object, "spec", "image", "digest")
			sources, _, _ := unstructured.NestedSlice(o.Object, "spec", "image", "sources")
			images[o.GetName()] = sources[0].(map[string]any)["registry"].(string) + "@" + digest
		}
	}

	// the source: an API server with its etcd as the recovery service runs them, a certificate and token of its own
	token := rand.Text()
	certs, err := coordinator.GenerateCertificates([]string{"tls"}, []string{"source", "localhost"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	creds := filepath.Join(l.Dir, "source-credentials")
	if err := os.MkdirAll(creds, 0o755); err != nil {
		t.Fatal(err)
	}
	replaytest.WriteFile(t, creds, "tls.crt", string(certs["tls.crt"]))
	replaytest.WriteFile(t, creds, "tls.key", string(certs["tls.key"]))
	replaytest.WriteFile(t, creds, "tokens.csv", token+",yoink-restore,yoink-restore,system:masters\n")
	etcd, apiServer := "source-etcd-"+l.Network, "source-api-"+l.Network
	l.Do(append([]string{"run", "-d", "--name", etcd, "--network", l.Network, "--network-alias", "source", "--tmpfs", "/var/lib/etcd:rw,mode=1777", images["cluster-state-etcd"]}, svc.Containers[0].Args...)...)
	t.Cleanup(func() { _ = exec.Command(l.Engine.Program, "rm", "-f", etcd).Run() })
	l.Do(append([]string{"run", "-d", "--name", apiServer, "--network", "container:" + etcd, "-v", creds + ":/credentials:ro", images["cluster-state-apiserver"]}, svc.Args...)...)
	t.Cleanup(func() { _ = exec.Command(l.Engine.Program, "rm", "-f", apiServer).Run() })
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := exec.Command(l.Engine.Program, "logs", apiServer).CombinedOutput()
			t.Logf("source API server: %s", replaytest.LastN(string(out), 30))
		}
	})
	script := replaytest.WriteFile(t, l.Dir, "seed.py", seedObjects)
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
		out, err := exec.Command(l.Engine.Program, "run", "--rm", "--network", l.Network, "-e", "SERVER=https://source:6443", "-e", "TOKEN="+token,
			"-v", creds+":/source:ro", "-v", script+":/seed.py:ro", images["cluster-state"], "python3", "/seed.py").CombinedOutput()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the source API server took no objects: %s", out)
		}
	}

	// the capture, a point of it, the offline restore, and the replay into the throwaway API server with its etcd
	catalog := replaytest.Catalog(t, objs, "region-a-cluster", ns, "cluster-state", "cluster-state-v1", func(p *unstructured.Unstructured) {
		if err := unstructured.SetNestedStringSlice(p.Object, []string{"--server", "https://source:6443"}, "spec", "parameters", "server"); err != nil {
			t.Fatal(err)
		}
	})
	decls, err := replay.ParseDeclarations(recipe.Read(t, manifests), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	captured, err := replay.Capture(t.Context(), replay.CaptureOptions{
		Catalog: catalog, Parent: l.Dir, Worker: l.Worker, Engine: l.Engine, Network: l.Network, Out: replaytest.Writer{T: t}, Err: replaytest.Writer{T: t}, Current: decls,
		Bindings: map[string]map[string]string{"clusterReader": {"server": "https://source:6443", "token": token, "ca.crt": string(certs["tls.crt"])}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rp := replaytest.NewRepo(t)
	point := repository.DataSet{Cluster: "region-a-cluster", Namespace: ns, Name: "cluster-state"}
	rp.Seal(t, point, "20261130t040000z", catalog, captured)
	tarPath := rp.Restore(t, point, t.TempDir())
	code, out := rp.Offline(t, "replay", tarPath, "--in", t.TempDir(), "--catalog", manifests, "--worker", l.Worker, "--engine", filepath.Base(l.Engine.Program))
	t.Log(out)
	report := replaytest.ReadReport(t, out)
	if code != 0 || report.Outcome != replay.Succeeded || report.Target != "services" || len(report.Services) != 1 || replaytest.Phases(report)["restore"] != 1 || replaytest.Phases(report)["verify"] != 1 {
		t.Fatalf("replay: exit %d, %+v", code, report)
	}

	// the procedure's extra action classify, through the program: the dry run of a fresh restore, from the point alone
	code, out = rp.Offline(t, "replay", tarPath, "--in", t.TempDir(), "--catalog", manifests, "--worker", l.Worker, "--engine", filepath.Base(l.Engine.Program),
		"--action", "classify", "--keep", "--set", `mode=["fresh"]`, "--set", `unmatched=["fail"]`)
	t.Log(out)
	report = replaytest.ReadReport(t, out)
	if code != 0 || report.Outcome != replay.Succeeded || report.Target != "none" || len(report.Services) != 0 || replaytest.Phases(report)["extra.classify"] != 1 {
		t.Fatalf("classify: exit %d, %+v", code, report)
	}
	var classified struct {
		Mode      string   `json:"mode"`
		Restore   []string `json:"restore"`
		Unmatched []string `json:"unmatched"`
	}
	if err := json.Unmarshal(recipe.Read(t, filepath.Join(report.Directory, "work", "classify.json")), &classified); err != nil {
		t.Fatal(err)
	}
	if classified.Mode != "fresh" || !slices.Equal(classified.Restore, []string{"carried"}) || !slices.Contains(classified.Unmatched, "core/secrets app/db") {
		t.Fatalf("classify: %+v", classified)
	}

	// the same point as a switchover's: classified in the plan's review, then restored and verified by the run's
	// procedure steps into the source's API server, which the run holds with its Lease
	plan := replaytest.WriteFile(t, l.Dir, "switchover.yaml", fmt.Sprintf(switchoverPlan, l.Network, l.Network))
	keys := replaytest.WriteFile(t, l.Dir, "source.keys", "server=https://source:6443\ntoken="+token+"\nca.crt=@source-credentials/tls.crt\n")
	engineName := filepath.Base(l.Engine.Program)
	code, out = rp.Offline(t, "switchover", "plan", "--plan", plan, "--plan", manifests, "--point", tarPath, "--catalog", manifests, "--worker", l.Worker, "--engine", engineName)
	if code != 0 || !strings.Contains(out, "object classes (classify):") || !strings.Contains(out, "carried") {
		t.Fatalf("switchover plan: exit %d\n%s", code, out)
	}
	run := filepath.Join(l.Dir, "switchover-run")
	if err := os.Mkdir(run, 0o700); err != nil {
		t.Fatal(err)
	}
	code, out = rp.Offline(t, "switchover", "run", "--plan", plan, "--plan", manifests, "--in", run, "--until", "precheck", "--bind", "api="+keys,
		"--point", "yoink/cluster-state="+tarPath, "--catalog", manifests, "--worker", l.Worker, "--engine", engineName, "--lease-namespace", "default")
	t.Log(out)
	if code != 0 || !strings.Contains(out, ": Stopped") {
		t.Fatalf("switchover run: exit %d", code)
	}
	j, err := switchover.ReadJournal(run)
	if err != nil {
		t.Fatal(err)
	}
	if j.Phases[1].Steps[0].State != switchover.Succeeded || j.Phases[2].Steps[0].Outputs["outcome"] != replay.Succeeded {
		t.Fatalf("journal %+v", j.Phases)
	}
}

// switchoverPlan restores the cluster-state point into the cluster it came from and verifies it, in adopt mode; its
// steps reach the API server on the lab's network.
const switchoverPlan = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverPlan
metadata: {name: replay-e2e}
spec:
  mode: adopt
  source: {cluster: region-a-cluster, apiBinding: api}
  target: {cluster: region-a-cluster, apiBinding: api}
  repositories: [{site: a, bucket: region-a/unused}]
  bindings: [{name: api, formatRef: kubernetes-api}]
  objects:
    dataSet: yoink/cluster-state
    parameters: {policy: policy, mode: mode, unmatched: unmatched, run: run}
    check: {action: classify, report: classify.json}
    policy: [/procedure/policy-base.json, /procedure/policy-crossplane.json]
    unmatched: carry
  phases:
    restore:
      steps: [{name: objects, type: procedure, dataSet: yoink/cluster-state, action: restore, bind: {targetWriter: api}, network: %s}]
    precheck:
      steps: [{name: verified, type: procedure, dataSet: yoink/cluster-state, action: verify, bind: {targetWriter: api}, network: %s}]
`
