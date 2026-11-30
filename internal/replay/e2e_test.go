package replay_test

// The replay's end-to-end test: real points of the shipped procedures, captured in their runtimes' upstream images
// from a real source, sealed, written to a repository and read back by the offline restore, then replayed by
// `yoink --offline replay` into the target profile's recovery service started locally, and into an existing endpoint.
// It needs a container engine (podman or docker, YOINK_ENGINE names one) and pulls the images from their registries,
// so it runs only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job).

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// kinds are the chart's kinds of a procedure catalog's shared entries (templates/shared-*.yaml).
var kinds = map[string]string{
	"sharedRuntimes": "ClusterBackupRuntime", "sharedProcedures": "ClusterBackupProcedure", "sharedTargetProfiles": "ClusterRecoveryTargetProfile",
	"sharedBindingFormats": "ClusterBindingFormat", "sharedRecoveryServices": "ClusterRecoveryService", "sharedGrants": "ClusterBackupGrant",
}

// rendered are the declarations the chart renders from the procedures' values files, as `helm template` writes them:
// without a live identity.
func rendered(t *testing.T, files ...string) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var values struct {
			ProcedureCatalog map[string]map[string]map[string]any `json:"procedureCatalog"`
		}
		if err := yaml.Unmarshal(raw, &values); err != nil {
			t.Fatal(err)
		}
		for section, entries := range values.ProcedureCatalog {
			kind, ok := kinds[section]
			if !ok {
				continue
			}
			for name, spec := range entries {
				obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": kind, "spec": spec}}
				obj.SetName(name)
				out = append(out, obj)
			}
		}
	}
	return out
}

// live is a declaration as the cluster holds it, with its identity.
func live(obj *unstructured.Unstructured) *unstructured.Unstructured {
	out := obj.DeepCopy()
	out.SetUID(types.UID("uid-" + strings.ToLower(obj.GetKind()) + "-" + obj.GetName()))
	out.SetGeneration(1)
	return out
}

func find(t *testing.T, objs []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			return live(o)
		}
	}
	t.Fatalf("no %s %s", kind, name)
	return nil
}

// frozenCatalog freezes a procedure's catalog as a capture does (enrollment.CaptureCatalog): the DataSet, the
// procedure, its target profile, the profile's recovery services and every runtime they name.
func frozenCatalog(t *testing.T, objs []*unstructured.Unstructured, dataSet, procedureName string, edit func(*unstructured.Unstructured)) []byte {
	t.Helper()
	proc := find(t, objs, "ClusterBackupProcedure", procedureName)
	if edit != nil {
		edit(proc)
	}
	var spec struct {
		Subjects []struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
		} `json:"subjectTypes"`
		Runtime enrollment.Procedure `json:"runtimeRef"`
		Target  string               `json:"targetProfileRef"`
		Actions api.Actions[struct {
			Runtime *enrollment.Procedure `json:"runtimeRef"`
		}] `json:"actions"`
	}
	if err := api.Decode(proc.Object, &spec, "spec"); err != nil {
		t.Fatal(err)
	}
	profile := find(t, objs, "ClusterRecoveryTargetProfile", spec.Target)
	var target struct {
		Services map[string]struct {
			ImageRef string `json:"imageRef"`
		} `json:"services"`
	}
	if err := api.Decode(profile.Object, &target, "spec"); err != nil {
		t.Fatal(err)
	}
	runtimes := map[string]bool{spec.Runtime.Name: true}
	for _, steps := range spec.Actions {
		for _, s := range steps {
			if s.Runtime != nil {
				runtimes[s.Runtime.Name] = true
			}
		}
	}
	var services []*unstructured.Unstructured
	for _, svc := range target.Services {
		obj := find(t, objs, "ClusterRecoveryService", svc.ImageRef)
		services = append(services, obj)
		rt, _, _ := unstructured.NestedString(obj.Object, "spec", "runtimeRef", "name")
		runtimes[rt] = true
	}
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "DataSet", "spec": map[string]any{
		"subjectRef":   map[string]any{"apiVersion": spec.Subjects[0].APIVersion, "kind": spec.Subjects[0].Kind, "name": dataSet},
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": procedureName},
	}}}
	ds.SetNamespace("shop")
	ds.SetName(dataSet)
	ds.SetUID("uid-dataset-" + types.UID(dataSet))
	ds.SetGeneration(1)
	c := enrollment.CaptureCatalog{Version: 1, Cluster: "region-a-cluster", SubjectUID: "uid-subject", DataSet: ds, Procedure: proc, Profile: profile, RecoveryServices: services}
	for _, name := range slices.Sorted(maps.Keys(runtimes)) {
		c.Runtimes = append(c.Runtimes, find(t, objs, "ClusterBackupRuntime", name))
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// lab is the test's engine, step program and networks.
type lab struct {
	t       *testing.T
	engine  *replay.CLI
	worker  string
	network string
	dir     string
}

func newLab(t *testing.T) *lab {
	t.Helper()
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to capture and replay the procedures in their images")
	}
	engine, err := replay.NewCLI(os.Getenv("YOINK_ENGINE"))
	if err != nil {
		t.Fatal(err)
	}
	l := &lab{t: t, engine: engine, dir: t.TempDir()}
	l.worker = filepath.Join(l.dir, "yoink")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", l.worker, "../..")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the step program: %v\n%s", err, out)
	}
	l.network = "yoink-e2e-" + strings.ToLower(rand.Text()[:8])
	l.engineDo("network", "create", l.network)
	t.Cleanup(func() { _ = exec.Command(engine.Program, "network", "rm", "-f", l.network).Run() })
	return l
}

func (l *lab) engineDo(args ...string) string {
	l.t.Helper()
	out, err := exec.Command(l.engine.Program, args...).CombinedOutput()
	if err != nil {
		l.t.Fatalf("%s %s: %v\n%s", l.engine.Program, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// postgres starts a PostgreSQL server of the image on the lab's network with superuser postgres and returns its host.
func (l *lab) postgres(image, password string) string {
	l.t.Helper()
	host := "pg-" + strings.ToLower(rand.Text()[:6])
	l.engineDo("run", "-d", "--name", host, "--network", l.network, "--network-alias", host, "-e", "POSTGRES_PASSWORD="+password, image)
	l.t.Cleanup(func() { _ = exec.Command(l.engine.Program, "rm", "-f", "-v", host).Run() })
	for deadline, ok := time.Now().Add(2*time.Minute), 0; ok < 2; time.Sleep(time.Second) {
		if exec.Command(l.engine.Program, "exec", host, "pg_isready", "-q", "-h", "127.0.0.1", "-U", "postgres").Run() == nil {
			ok++
		} else {
			ok = 0
		}
		if time.Now().After(deadline) {
			l.t.Fatalf("%s did not become ready", host)
		}
	}
	return host
}

func (l *lab) sql(host, db, statements string) string {
	l.t.Helper()
	cmd := exec.Command(l.engine.Program, "exec", "-i", host, "psql", "-X", "-At", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", db)
	cmd.Stdin = strings.NewReader(statements)
	out, err := cmd.CombinedOutput()
	if err != nil {
		l.t.Fatalf("sql on %s/%s: %v\n%s", host, db, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo is a repository of one region and the escrowed key its points are encrypted to.
type repo struct {
	srv    *s3test.Server
	escrow *age.X25519Identity
}

func newRepo(t *testing.T) *repo {
	escrow, _ := age.GenerateX25519Identity()
	srv := s3test.New(map[string]string{"restore": "one-day", "writer": "w"})
	t.Cleanup(srv.Close)
	srv.AddBucket("repo-region-a", "region-a", 30, map[string][]string{"writer": {s3test.Put, s3test.Get, s3test.List}, "restore": {s3test.Get, s3test.List}})
	return &repo{srv: srv, escrow: escrow}
}

// seal writes a captured point as a seal does: the tar of the catalog, the evidence and the point's files, encrypted
// to the escrowed key, with the manifest that vouches for the catalog and records the capture's outputs.
func (rp *repo) seal(t *testing.T, ds repository.DataSet, run string, catalog []byte, captured replay.Captured) {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	add := func(name string, body []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	evidence, err := json.Marshal(captured.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	add(repository.CatalogName, catalog)
	add(repository.EvidenceName, evidence)
	err = filepath.WalkDir(captured.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(p)
		rel, _ := filepath.Rel(captured.Dir, p)
		add("point/"+filepath.ToSlash(rel), body)
		return err
	})
	if err != nil || tw.Close() != nil {
		t.Fatal(err)
	}
	recipients, _ := repository.ParseRecipients([]string{rp.escrow.Recipient().String()})
	c := rp.srv.Client("region-a", "writer")
	upload := func(ctx context.Context, name string, body []byte) error {
		key, _ := ds.ObjectKey(run, name)
		return c.Put(ctx, "repo-region-a", key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)})
	}
	payload, err := repository.Write(t.Context(), &b, recipients, upload, 1<<20, repository.PointArchive)
	if err != nil {
		t.Fatal(err)
	}
	m := &repository.Manifest{Kind: repository.KindProcedure, DataSet: ds, Run: run, Tier: "standard", Recipients: []string{rp.escrow.Recipient().String()},
		Payload: payload, Checks: map[string]string{"catalog": fmt.Sprintf("sha256:%x", sha256Sum(catalog)), "files": fmt.Sprint(len(captured.Evidence))}}
	for k, v := range captured.Outputs {
		m.Checks[repository.OutputCheckPrefix+k] = v
	}
	if err := repository.Commit(t.Context(), m, upload); err != nil {
		t.Fatal(err)
	}
}

// offline runs `yoink --offline <args>` against the repository and returns its exit code and output.
func (rp *repo) offline(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	env := &offline.Env{
		Out: &out, Err: &errOut, Version: "test", Now: time.Now,
		Client: func(region string, _ func(string) string, creds store.Credentials) *s3.Client {
			c := rp.srv.Client(region, creds.AccessKey)
			c.Creds = creds
			return c
		},
		Secret: func(string) (string, error) { return "", nil },
		Getenv: func(k string) string {
			return map[string]string{"AWS_ACCESS_KEY_ID": "restore", "AWS_SECRET_ACCESS_KEY": "one-day"}[k]
		},
	}
	code := offline.Main(t.Context(), args, env)
	return code, out.String() + errOut.String()
}

// restore writes the newest point of ds with the offline restore and returns the tar's path.
func (rp *repo) restore(t *testing.T, ds repository.DataSet, dir string) string {
	t.Helper()
	identity := filepath.Join(dir, "escrow")
	if err := os.WriteFile(identity, []byte(rp.escrow.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := rp.offline(t, "restore", ds.Namespace+"/"+ds.Name, "--bucket", "region-a/repo-region-a", "--s3-endpoint", "region-a=https://s3.region-a.example.com",
		"--to", dir, "--identity", identity)
	if code != 0 {
		t.Fatalf("offline restore: exit %d\n%s", code, out)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*.tar"))
	if len(matches) != 1 {
		t.Fatalf("the offline restore wrote %v", matches)
	}
	return matches[0]
}

// writeDeclarations writes the rendered declarations as the YAML documents a chart renders.
func writeDeclarations(t *testing.T, dir string, objs []*unstructured.Unstructured) string {
	t.Helper()
	var b strings.Builder
	for _, o := range objs {
		raw, err := yaml.Marshal(o.Object)
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString("---\n" + string(raw))
	}
	path := filepath.Join(dir, "declarations.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeKeys(t *testing.T, dir, name string, keys map[string]string) string {
	t.Helper()
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		b.WriteString(k + "=" + keys[k] + "\n")
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readReport(t *testing.T, out string) replay.Report {
	t.Helper()
	i := strings.LastIndex(out, "the report: ")
	if i < 0 {
		t.Fatalf("no report:\n%s", out)
	}
	path := strings.TrimSpace(strings.SplitN(out[i+len("the report: "):], "\n", 2)[0])
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r replay.Report
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func phases(r replay.Report) map[string]int {
	out := map[string]int{}
	for _, s := range r.Steps {
		if s.State == api.Succeeded && s.ExitCode != nil && *s.ExitCode == 0 {
			out[s.Phase]++
		}
	}
	return out
}

func TestAPostgreSQLPointReplaysIntoItsRecoveryServiceAndIntoAnExistingServer(t *testing.T) {
	l := newLab(t)
	objs := rendered(t, "../../procedures/postgres/values.yaml")
	server := find(t, objs, "ClusterBackupRuntime", "postgres-17-server")
	var rt struct {
		Image struct {
			Digest  string `json:"digest"`
			Sources []struct {
				Registry string `json:"registry"`
			} `json:"sources"`
		} `json:"image"`
	}
	if err := api.Decode(server.Object, &rt, "spec"); err != nil {
		t.Fatal(err)
	}
	image := rt.Image.Sources[0].Registry + "@" + rt.Image.Digest
	password := rand.Text()
	source := l.postgres(image, password)
	l.sql(source, "postgres", "CREATE ROLE shop_owner NOLOGIN; CREATE DATABASE orders OWNER shop_owner;")
	l.sql(source, "orders", `SET ROLE shop_owner;
CREATE TABLE orders (id serial PRIMARY KEY, item text NOT NULL, placed timestamptz NOT NULL DEFAULT now());
INSERT INTO orders (item) SELECT 'item ' || g FROM generate_series(1, 500) g;`)
	catalog := frozenCatalog(t, objs, "orders", "postgres-logical-v2", nil)
	captured, err := replay.Capture(t.Context(), replay.CaptureOptions{
		Catalog: catalog, Parent: l.dir, Worker: l.worker, Engine: l.engine, Network: l.network, Out: testWriter{t}, Err: testWriter{t},
		Current:  declarations(t, objs),
		Bindings: map[string]map[string]string{"sourceReader": {"host": source, "port": "5432", "dbname": "orders", "username": "postgres", "password": password, "sslmode": "disable"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rp := newRepo(t)
	ds := repository.DataSet{Cluster: "region-a-cluster", Namespace: "shop", Name: "orders"}
	rp.seal(t, ds, "20261130t040000z", catalog, captured)
	restored := t.TempDir()
	point := rp.restore(t, ds, restored)
	decls := writeDeclarations(t, restored, objs)
	work := t.TempDir()

	// into the target profile's recovery service, started from its frozen runtime on a network without a way out
	code, out := rp.offline(t, "replay", point, "--in", work, "--catalog", decls, "--worker", l.worker, "--engine", filepath.Base(l.engine.Program))
	t.Log(out)
	if code != 0 {
		t.Fatalf("replay: exit %d", code)
	}
	report := readReport(t, out)
	if report.Outcome != replay.Succeeded || report.Target != "services" || phases(report)["restore"] != 4 || phases(report)["verify"] != 8 || report.Kept {
		t.Fatalf("report: %+v", report)
	}
	if entries, _ := os.ReadDir(filepath.Join(report.Directory, "point")); len(entries) != 0 {
		t.Fatal("the replay left the point's plaintext behind")
	}

	// into an existing, empty server the person names
	empty := l.postgres(image, password)
	l.sql(empty, "postgres", "CREATE DATABASE restored;")
	conn := map[string]string{"host": empty, "port": "5432", "dbname": "restored", "username": "postgres", "password": password, "sslmode": "disable"}
	keys := writeKeys(t, work, "target.env", conn)
	code, out = rp.offline(t, "replay", point, "--in", work, "--catalog", decls, "--worker", l.worker, "--engine", filepath.Base(l.engine.Program),
		"--bind", "targetWriter="+keys, "--bind", "targetReader="+keys, "--value", "database=restored", "--network", l.network)
	t.Log(out)
	if code != 0 {
		t.Fatalf("replay into the existing server: exit %d", code)
	}
	if report := readReport(t, out); report.Outcome != replay.Succeeded || report.Target != "existing" || len(report.Services) != 0 {
		t.Fatalf("report: %+v", report)
	}
	if got := l.sql(empty, "restored", "SELECT count(*) FROM orders;"); got != "500" {
		t.Fatalf("the existing server holds %s orders", got)
	}

	// a point whose restore fails is the report's outcome, and the command's exit code
	l.sql(empty, "restored", "DROP TABLE orders; CREATE TABLE orders (id int);")
	code, out = rp.offline(t, "replay", point, "--in", work, "--catalog", decls, "--worker", l.worker, "--engine", filepath.Base(l.engine.Program),
		"--bind", "targetWriter="+keys, "--bind", "targetReader="+keys, "--value", "database=restored", "--network", l.network)
	if report := readReport(t, out); code != 1 || report.Outcome != replay.Failed {
		t.Fatalf("a restore into a database that is not empty: exit %d, %+v", code, report)
	}
}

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
	l := newLab(t)
	objs := rendered(t, "../../procedures/postgres/values.yaml", "../../procedures/opentofu-states/values.yaml")
	python := find(t, objs, "ClusterBackupRuntime", "opentofu-states")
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
	script := filepath.Join(l.dir, "gitlab.py")
	if err := os.WriteFile(script, []byte(fakeGitLab), 0o644); err != nil {
		t.Fatal(err)
	}
	l.engineDo("run", "-d", "--name", "gitlab-"+l.network, "--network", l.network, "--network-alias", "gitlab", "-v", script+":/gitlab.py:ro",
		rt.Image.Sources[0].Registry+"@"+rt.Image.Digest, "python3", "/gitlab.py")
	t.Cleanup(func() { _ = exec.Command(l.engine.Program, "rm", "-f", "gitlab-"+l.network).Run() })
	// the operator's parameter source: their GitLab and project
	catalog := frozenCatalog(t, objs, "states", "opentofu-states-v1", func(p *unstructured.Unstructured) {
		if err := unstructured.SetNestedStringSlice(p.Object, []string{"--url", "http://gitlab:8080", "--project", "group/project"}, "spec", "parameters", "source"); err != nil {
			t.Fatal(err)
		}
	})
	var captured replay.Captured
	var err error
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		captured, err = replay.Capture(t.Context(), replay.CaptureOptions{
			Catalog: catalog, Parent: l.dir, Worker: l.worker, Engine: l.engine, Network: l.network, Out: testWriter{t}, Err: testWriter{t},
			Current: declarations(t, objs), Bindings: map[string]map[string]string{"stateReader": {"token": "token"}},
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
	rp := newRepo(t)
	ds := repository.DataSet{Cluster: "region-a-cluster", Namespace: "shop", Name: "states"}
	rp.seal(t, ds, "20261130t040000z", catalog, captured)
	restored := t.TempDir()
	point := rp.restore(t, ds, restored)
	// the PostgreSQL image from a retained recovery bundle: an OCI layout of the image by its digest, as skopeo copies it
	server := find(t, objs, "ClusterBackupRuntime", "postgres-17-server")
	if err := api.Decode(server.Object, &rt, "spec"); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(l.dir, "bundle")
	if out, err := exec.Command("skopeo", "copy", "--quiet", "docker://"+rt.Image.Sources[0].Registry+"@"+rt.Image.Digest, "oci:"+bundle).CombinedOutput(); err != nil {
		t.Fatalf("skopeo copies the image into a bundle layout: %v\n%s", err, out)
	}
	code, out := rp.offline(t, "replay", point, "--in", t.TempDir(), "--catalog", writeDeclarations(t, restored, objs), "--worker", l.worker,
		"--engine", filepath.Base(l.engine.Program), "--bundle", bundle)
	t.Log(out)
	report := readReport(t, out)
	if code != 0 || report.Outcome != replay.Succeeded || report.Target != "services" || phases(report)["restore"] != 1 || phases(report)["verify"] != 1 {
		t.Fatalf("replay: exit %d, %+v", code, report)
	}
	if !strings.Contains(out, "image "+rt.Image.Digest+" from the recovery bundle 1, verified") {
		t.Fatal("the image did not come from the bundle")
	}
}

func declarations(t *testing.T, objs []*unstructured.Unstructured) *replay.Declarations {
	t.Helper()
	d, err := replay.ParseDeclarations([]byte(writeDeclarationsString(t, objs)), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func writeDeclarationsString(t *testing.T, objs []*unstructured.Unstructured) string {
	t.Helper()
	path := writeDeclarations(t, t.TempDir(), objs)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func sha256Sum(b []byte) [32]byte { return sha256.Sum256(b) }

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

// liveDeclarations reads a file of declarations as a cluster holds them, each with its identity.
func liveDeclarations(t *testing.T, file string) []*unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var out []*unstructured.Unstructured
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatal(err)
		}
		out = append(out, live(&unstructured.Unstructured{Object: obj}))
	}
	return out
}

func TestARaftSecretsStorePointReplaysIntoAThrowawayServerUnsealedByAKeyManager(t *testing.T) {
	l := newLab(t)
	objs := liveDeclarations(t, "testdata/secrets-raft.yaml")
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
	conf := filepath.Join(l.dir, "source")
	if err := os.MkdirAll(conf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conf, "source.hcl"), []byte(strings.ReplaceAll(storeConfig, "file:///tmp/seal-key", "file:///source/seal-key")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conf, "seal-key"), []byte(sealHex), 0o644); err != nil {
		t.Fatal(err)
	}
	source := "store-" + l.network
	l.engineDo("run", "-d", "--name", source, "--network", l.network, "--network-alias", "store", "--tmpfs", "/openbao/raft:mode=1777",
		"-v", conf+":/source:ro", "-e", "BAO_ADDR=http://127.0.0.1:8200", "--entrypoint", "bao", image, "server", "-config=/source/source.hcl")
	t.Cleanup(func() { _ = exec.Command(l.engine.Program, "rm", "-f", source).Run() })
	var initOut string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		out, err := exec.Command(l.engine.Program, "exec", "-e", "BAO_ADDR=http://127.0.0.1:8200", source, "bao", "operator", "init",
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
		if exec.Command(l.engine.Program, "exec", "-e", "BAO_ADDR=http://127.0.0.1:8200", source, "sh", "-c", "bao status | grep -Eq '^HA Mode +active'").Run() == nil {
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
	ds = live(ds)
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
		Catalog: catalog, Parent: l.dir, Worker: l.worker, Engine: l.engine, Network: l.network, Out: testWriter{t}, Err: testWriter{t}, Current: decls,
		Bindings: map[string]map[string]string{"snapshotReader": {"address": "http://store:8200", "token": initialized.RootToken}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rp := newRepo(t)
	point := repository.DataSet{Cluster: "region-a-cluster", Namespace: "vault", Name: "secrets-raft"}
	rp.seal(t, point, "20261130t040000z", catalog, captured)
	restored := t.TempDir()
	tarPath := rp.restore(t, point, restored)

	// the key manager's stand-in, which only the prepare step reaches, and the target's configuration
	l.engineDo("run", "-d", "--name", "km-"+l.network, "--network", l.network, "--network-alias", "km", "-e", "TOKEN=km-token",
		"-e", "CIPHERTEXT=sealed-ciphertext", "-e", "PLAINTEXT="+sealHex, "-v", writeFile(t, l.dir, "km.py", keyManager)+":/km.py:ro", python, "python3", "/km.py")
	t.Cleanup(func() { _ = exec.Command(l.engine.Program, "rm", "-f", "km-"+l.network).Run() })
	configMap := filepath.Join(l.dir, "store-restore")
	if err := os.MkdirAll(configMap, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, configMap, "restore.hcl", storeConfig)
	keys := writeKeys(t, l.dir, "seal.env", map[string]string{"endpoint": "http://km:8080", "token": "km-token", "keyID": "seal", "ciphertext": "sealed-ciphertext"})
	var code int
	var out string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		code, out = rp.offline(t, "replay", tarPath, "--in", t.TempDir(), "--catalog", "testdata/secrets-raft.yaml", "--worker", l.worker,
			"--engine", filepath.Base(l.engine.Program), "--bind", "sealKey="+keys, "--config-map", "store-restore="+configMap, "--network", l.network)
		// the stand-in may not listen yet when the first prepare step asks it
		if code == 0 || !strings.Contains(out, "prepare-1 failed") || time.Now().After(deadline) {
			break
		}
	}
	t.Log(out)
	report := readReport(t, out)
	if code != 0 || report.Outcome != replay.Succeeded || report.Target != "services" || phases(report)["prepare"] != 1 || phases(report)["restore"] != 1 || phases(report)["verify"] != 2 {
		t.Fatalf("replay: exit %d, %+v", code, report)
	}

	// a key manager that answers another key: the target never unseals and the replay fails
	keys = writeKeys(t, l.dir, "wrong.env", map[string]string{"endpoint": "http://km:8080", "token": "another-token", "keyID": "seal", "ciphertext": "sealed-ciphertext"})
	code, out = rp.offline(t, "replay", tarPath, "--in", t.TempDir(), "--catalog", "testdata/secrets-raft.yaml", "--worker", l.worker,
		"--engine", filepath.Base(l.engine.Program), "--bind", "sealKey="+keys, "--config-map", "store-restore="+configMap, "--network", l.network)
	if report := readReport(t, out); code != 1 || report.Outcome != replay.Failed || !strings.Contains(report.Message, "prepare-1") {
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

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// namespacedCatalog freezes a procedure of one namespace's declarations as a capture does: the DataSet of subject and
// procedure, the procedure, its target profile, the profile's recovery services and every runtime they name.
func namespacedCatalog(t *testing.T, objs []*unstructured.Unstructured, ns, dataSet, procedureName string, edit func(*unstructured.Unstructured)) []byte {
	t.Helper()
	find := func(kind, name string) *unstructured.Unstructured {
		for _, o := range objs {
			if o.GetKind() == kind && o.GetName() == name {
				return o
			}
		}
		t.Fatalf("no %s %s", kind, name)
		return nil
	}
	proc := find("BackupProcedure", procedureName).DeepCopy()
	if edit != nil {
		edit(proc)
	}
	var spec struct {
		Subjects []struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
		} `json:"subjectTypes"`
		Runtime enrollment.Procedure `json:"runtimeRef"`
		Target  string               `json:"targetProfileRef"`
		Actions api.Actions[struct {
			Runtime *enrollment.Procedure `json:"runtimeRef"`
		}] `json:"actions"`
	}
	if err := api.Decode(proc.Object, &spec, "spec"); err != nil {
		t.Fatal(err)
	}
	profile := find("RecoveryTargetProfile", spec.Target)
	var target struct {
		Services map[string]struct {
			ImageRef string `json:"imageRef"`
		} `json:"services"`
	}
	if err := api.Decode(profile.Object, &target, "spec"); err != nil {
		t.Fatal(err)
	}
	runtimes := map[string]bool{spec.Runtime.Name: true}
	for _, steps := range spec.Actions {
		for _, s := range steps {
			if s.Runtime != nil {
				runtimes[s.Runtime.Name] = true
			}
		}
	}
	var services []*unstructured.Unstructured
	for _, svc := range target.Services {
		obj := find("RecoveryService", svc.ImageRef)
		services = append(services, obj)
		var refs struct {
			Runtime    enrollment.Procedure `json:"runtimeRef"`
			Containers []struct {
				Runtime enrollment.Procedure `json:"runtimeRef"`
			} `json:"containers"`
		}
		if err := api.Decode(obj.Object, &refs, "spec"); err != nil {
			t.Fatal(err)
		}
		runtimes[refs.Runtime.Name] = true
		for _, c := range refs.Containers {
			runtimes[c.Runtime.Name] = true
		}
	}
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "DataSet", "spec": map[string]any{
		"subjectRef":   map[string]any{"apiVersion": spec.Subjects[0].APIVersion, "kind": spec.Subjects[0].Kind, "name": dataSet},
		"procedureRef": map[string]any{"kind": "BackupProcedure", "name": procedureName},
	}}}
	ds.SetNamespace(ns)
	ds.SetName(dataSet)
	c := enrollment.CaptureCatalog{Version: 1, Cluster: "region-a-cluster", SubjectUID: "uid-subject", DataSet: live(ds), Procedure: proc, Profile: profile, RecoveryServices: services}
	for _, name := range slices.Sorted(maps.Keys(runtimes)) {
		c.Runtimes = append(c.Runtimes, find("BackupRuntime", name))
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// platformDeclarations are a file's declarations of the platform's API group, as a cluster holds them in namespace ns.
func platformDeclarations(t *testing.T, file, ns string) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	for _, o := range liveDeclarations(t, file) {
		if o.GroupVersionKind().Group != api.Group {
			continue
		}
		if !strings.HasPrefix(o.GetKind(), "Cluster") {
			o.SetNamespace(ns)
		}
		out = append(out, o)
	}
	return out
}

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
	l := newLab(t)
	const ns = "yoink"
	manifests := "../../procedures/cluster-state/manifests.yaml"
	objs := platformDeclarations(t, manifests, ns)
	var svc struct {
		Args       []string `json:"args"`
		Containers []struct {
			Args []string `json:"args"`
		} `json:"containers"`
	}
	images := map[string]string{}
	for _, o := range objs {
		switch {
		case o.GetKind() == "RecoveryService":
			if err := api.Decode(o.Object, &svc, "spec"); err != nil {
				t.Fatal(err)
			}
		case o.GetKind() == "BackupRuntime":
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
	creds := filepath.Join(l.dir, "source-credentials")
	if err := os.MkdirAll(creds, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, creds, "tls.crt", string(certs["tls.crt"]))
	writeFile(t, creds, "tls.key", string(certs["tls.key"]))
	writeFile(t, creds, "tokens.csv", token+",yoink-restore,yoink-restore,system:masters\n")
	etcd, apiServer := "source-etcd-"+l.network, "source-api-"+l.network
	l.engineDo(append([]string{"run", "-d", "--name", etcd, "--network", l.network, "--network-alias", "source", "--tmpfs", "/var/lib/etcd:rw,mode=1777", images["etcd"]}, svc.Containers[0].Args...)...)
	t.Cleanup(func() { _ = exec.Command(l.engine.Program, "rm", "-f", etcd).Run() })
	l.engineDo(append([]string{"run", "-d", "--name", apiServer, "--network", "container:" + etcd, "-v", creds + ":/credentials:ro", images["kube-apiserver"]}, svc.Args...)...)
	t.Cleanup(func() { _ = exec.Command(l.engine.Program, "rm", "-f", apiServer).Run() })
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := exec.Command(l.engine.Program, "logs", apiServer).CombinedOutput()
			t.Logf("source API server: %s", lastN(string(out), 30))
		}
	})
	script := writeFile(t, l.dir, "seed.py", seedObjects)
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
		out, err := exec.Command(l.engine.Program, "run", "--rm", "--network", l.network, "-e", "SERVER=https://source:6443", "-e", "TOKEN="+token,
			"-v", creds+":/source:ro", "-v", script+":/seed.py:ro", images["cluster-state"], "python3", "/seed.py").CombinedOutput()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the source API server took no objects: %s", out)
		}
	}

	// the capture, a point of it, the offline restore, and the replay into the throwaway API server with its etcd
	catalog := namespacedCatalog(t, objs, ns, "cluster-state", "cluster-state-v1", func(p *unstructured.Unstructured) {
		if err := unstructured.SetNestedStringSlice(p.Object, []string{"--server", "https://source:6443"}, "spec", "parameters", "server"); err != nil {
			t.Fatal(err)
		}
	})
	decls, err := replay.ParseDeclarations(mustRead(t, manifests), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	captured, err := replay.Capture(t.Context(), replay.CaptureOptions{
		Catalog: catalog, Parent: l.dir, Worker: l.worker, Engine: l.engine, Network: l.network, Out: testWriter{t}, Err: testWriter{t}, Current: decls,
		Bindings: map[string]map[string]string{"clusterReader": {"server": "https://source:6443", "token": token, "ca.crt": string(certs["tls.crt"])}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rp := newRepo(t)
	point := repository.DataSet{Cluster: "region-a-cluster", Namespace: ns, Name: "cluster-state"}
	rp.seal(t, point, "20261130t040000z", catalog, captured)
	tarPath := rp.restore(t, point, t.TempDir())
	code, out := rp.offline(t, "replay", tarPath, "--in", t.TempDir(), "--catalog", manifests, "--worker", l.worker, "--engine", filepath.Base(l.engine.Program))
	t.Log(out)
	report := readReport(t, out)
	if code != 0 || report.Outcome != replay.Succeeded || report.Target != "services" || len(report.Services) != 1 || phases(report)["restore"] != 1 || phases(report)["verify"] != 1 {
		t.Fatalf("replay: exit %d, %+v", code, report)
	}

	// the procedure's extra action classify, through the program: the dry run of a fresh restore, from the point alone
	code, out = rp.offline(t, "replay", tarPath, "--in", t.TempDir(), "--catalog", manifests, "--worker", l.worker, "--engine", filepath.Base(l.engine.Program),
		"--action", "classify", "--keep", "--set", `mode=["--mode","fresh"]`, "--set", `unmatched=["--unmatched","fail"]`)
	t.Log(out)
	report = readReport(t, out)
	if code != 0 || report.Outcome != replay.Succeeded || report.Target != "none" || len(report.Services) != 0 || phases(report)["extra.classify"] != 1 {
		t.Fatalf("classify: exit %d, %+v", code, report)
	}
	var classified struct {
		Mode      string   `json:"mode"`
		Restore   []string `json:"restore"`
		Unmatched []string `json:"unmatched"`
	}
	if err := json.Unmarshal(mustRead(t, filepath.Join(report.Directory, "work", "classify.json")), &classified); err != nil {
		t.Fatal(err)
	}
	if classified.Mode != "fresh" || !slices.Equal(classified.Restore, []string{"carried"}) || !slices.Contains(classified.Unmatched, "core/secrets app/db") {
		t.Fatalf("classify: %+v", classified)
	}

	// the same point as a switchover's: classified in the plan's review, then restored and verified by the run's
	// procedure steps into the source's API server, which the run holds with its Lease
	plan := writeFile(t, l.dir, "switchover.yaml", fmt.Sprintf(switchoverPlan, l.network, l.network))
	keys := writeFile(t, l.dir, "source.keys", "server=https://source:6443\ntoken="+token+"\nca.crt=@source-credentials/tls.crt\n")
	engineName := filepath.Base(l.engine.Program)
	code, out = rp.offline(t, "switchover", "plan", "--plan", plan, "--plan", manifests, "--point", tarPath, "--catalog", manifests, "--worker", l.worker, "--engine", engineName)
	if code != 0 || !strings.Contains(out, "object classes (classify):") || !strings.Contains(out, "carried") {
		t.Fatalf("switchover plan: exit %d\n%s", code, out)
	}
	run := filepath.Join(l.dir, "switchover-run")
	if err := os.Mkdir(run, 0o700); err != nil {
		t.Fatal(err)
	}
	code, out = rp.offline(t, "switchover", "run", "--plan", plan, "--plan", manifests, "--in", run, "--until", "precheck", "--bind", "api="+keys,
		"--point", "yoink/cluster-state="+tarPath, "--catalog", manifests, "--worker", l.worker, "--engine", engineName, "--lease-namespace", "default")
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
  source: {cluster: region-a-cluster, apiBinding: api, clusterState: {dataSet: yoink/cluster-state}}
  target: {cluster: region-a-cluster, apiBinding: api}
  repositories: [{site: a, bucket: region-a/unused}]
  bindings: [{name: api, formatRef: kubernetes-api}]
  objects: {policy: [/procedure/policy-base.json, /procedure/policy-crossplane.json], unmatched: carry}
  phases:
    restore:
      steps: [{name: objects, type: procedure, dataSet: yoink/cluster-state, action: restore, bind: {targetWriter: api}, network: %s}]
    precheck:
      steps: [{name: verified, type: procedure, dataSet: yoink/cluster-state, action: verify, bind: {targetWriter: api}, network: %s}]
`

func lastN(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
