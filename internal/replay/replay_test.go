package replay_test

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/chart"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// fakeEngine records what a replay asks of the engine; its step containers succeed as procedure-step does, publishing
// the result of the step whose digest they were given, unless fail names the step's container label.
type fakeEngine struct {
	mu         sync.Mutex
	pulled     []string
	loaded     []string
	networks   map[string]bool
	runs       []replay.Container
	envs       map[string]string
	started    []replay.Container
	removed    []string
	netRemoved []string
	fail       string
	// outputs are the string outputs a step's container reports, by a part of its name, as fail names it
	outputs map[string]map[string]string
	// read is what each step's container read on its standard input: its length and SHA-256
	read map[string]string
}

func (f *fakeEngine) Pull(_ context.Context, ref string) error {
	f.pulled = append(f.pulled, ref)
	return nil
}

func (f *fakeEngine) Load(_ context.Context, archive, manifest, _ string) (string, error) {
	if _, err := os.Stat(archive); err != nil {
		return "", err
	}
	f.loaded = append(f.loaded, manifest)
	return "loaded-" + manifest, nil
}

func (f *fakeEngine) CreateNetwork(_ context.Context, name string, internal bool) error {
	if f.networks == nil {
		f.networks = map[string]bool{}
	}
	f.networks[name] = internal
	return nil
}

func (f *fakeEngine) RemoveNetwork(_ context.Context, name string) error {
	f.netRemoved = append(f.netRemoved, name)
	return nil
}

func (f *fakeEngine) env(c replay.Container) {
	if len(c.Secrets) == 0 {
		return
	}
	if f.envs == nil {
		f.envs = map[string]string{}
	}
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(c.Secrets)) {
		b.WriteString(k + "=" + c.Secrets[k] + "\n")
	}
	f.envs[c.Name] = b.String()
}

func (f *fakeEngine) Run(_ context.Context, c replay.Container, stdin io.Reader, _, stderr io.Writer) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, c)
	if stdin != nil {
		// a step that reads an artifact reads it whole, as its runner checks it
		h := sha256.New()
		n, err := io.Copy(h, stdin)
		if err != nil {
			return 0, err
		}
		if f.read == nil {
			f.read = map[string]string{}
		}
		f.read[c.Name] = fmt.Sprintf("%d sha256:%x", n, h.Sum(nil))
	}
	f.env(c)
	if f.fail != "" && strings.Contains(c.Name, "-"+f.fail+"-") {
		fmt.Fprintln(stderr, "the tool failed")
		return 3, nil
	}
	if len(c.Args) == 4 && c.Args[0] == "procedure-step" && c.Args[3] == "--stdio-streams" {
		for _, m := range c.Mounts {
			if m.Target == api.AttemptDir {
				result := map[string]any{"stepDigest": c.Args[2]}
				for part, outputs := range f.outputs {
					if strings.Contains(c.Name, "-"+part+"-") {
						result["outputs"] = outputs
					}
				}
				raw, _ := json.Marshal(result)
				return 0, os.WriteFile(filepath.Join(m.Source, "result.json"), raw, 0o600)
			}
		}
	}
	return 0, nil
}

func (f *fakeEngine) Start(_ context.Context, c replay.Container) error {
	f.started = append(f.started, c)
	f.env(c)
	return nil
}

func (f *fakeEngine) Exec(context.Context, string, []string) (int, error) { return 0, nil }
func (f *fakeEngine) Running(context.Context, string) (bool, error)       { return true, nil }
func (f *fakeEngine) Logs(context.Context, string) string                 { return "" }
func (f *fakeEngine) Remove(_ context.Context, name string) error {
	f.removed = append(f.removed, name)
	return nil
}

// rendered are the declarations a chart renders from a file of values' procedureCatalog (chart.Catalog), as `helm
// template` writes them: without a live identity.
func rendered(t *testing.T, file string) []*unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	objs, err := chart.Catalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	return objs
}

// fixture is a sealed and offline-restored point of postgres-logical-v2, whose files are stand-ins: the fake engine
// runs no tool.
type fixture struct {
	point, decls, worker string
	objs                 []*unstructured.Unstructured
	rp                   *replaytest.Repo
}

func newFixture(t *testing.T, edit func([]*unstructured.Unstructured)) fixture {
	t.Helper()
	return newFixtureWith(t, edit, map[string]string{"database.dump": "PGDMP stand-in", "database.json": `{"format":2}`})
}

// newFixtureWith is a fixture whose point holds files.
func newFixtureWith(t *testing.T, edit func([]*unstructured.Unstructured), files map[string]string) fixture {
	t.Helper()
	objs := rendered(t, "testdata/database-catalog.yaml")
	if edit != nil {
		edit(objs)
	}
	catalog := replaytest.Catalog(t, objs, "region-a-cluster", "shop", "orders", "postgres-logical-v2", nil)
	dir := t.TempDir()
	point := filepath.Join(dir, "point")
	if err := os.Mkdir(point, 0o700); err != nil {
		t.Fatal(err)
	}
	var evidence []procedure.Input
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(point, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		evidence = append(evidence, procedure.Input{Path: "/point/" + name, Bytes: int64(len(body)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body)))})
	}
	rp := replaytest.NewRepo(t)
	ds := repository.DataSet{Cluster: "region-a-cluster", Namespace: "shop", Name: "orders"}
	rp.Seal(t, ds, "20261130t040000z", catalog, replay.Captured{Dir: point, Evidence: evidence})
	restored := t.TempDir()
	f := fixture{point: rp.Restore(t, ds, restored), objs: objs, rp: rp, worker: filepath.Join(dir, "yoink")}
	f.decls = replaytest.WriteDeclarations(t, restored, objs)
	if err := os.WriteFile(f.worker, []byte("#!/bin/false\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fixture) replay(t *testing.T, engine *fakeEngine, args ...string) (int, string, string) {
	t.Helper()
	before := offline.NewEngine
	offline.NewEngine = func(string) (replay.Engine, error) { return engine, nil }
	t.Cleanup(func() { offline.NewEngine = before })
	work := t.TempDir()
	code, out := f.rp.Offline(t, append([]string{"replay", f.point, "--in", work, "--catalog", f.decls, "--worker", f.worker}, args...)...)
	return code, out, work
}

func TestReplayFromRelativeWorkDirectory(t *testing.T) {
	f := newFixture(t, nil)
	t.Chdir(t.TempDir())
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine, "--in", ".")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, c := range append(slices.Clone(engine.started), engine.runs...) {
		for _, m := range c.Mounts {
			if !filepath.IsAbs(m.Source) {
				t.Fatalf("container %s mounts relative host path %q", c.Name, m.Source)
			}
		}
	}
}

func TestAReplayStartsTheTargetWithoutAWayOutAndRunsEachStepInItsOwnContainer(t *testing.T) {
	f := newFixture(t, nil)
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	report := replaytest.ReadReport(t, out)
	if report.Outcome != replay.Succeeded || report.Target != "services" || len(report.Steps) != 12 || len(report.Services) != 1 {
		t.Fatalf("%+v", report)
	}
	// the rendered procedure declares allEarlier replaced, but it is the frozen spec: it replaces nothing
	if report.Replaced != nil {
		t.Fatalf("replaced by its own spec: %+v", report.Replaced)
	}
	if len(engine.networks) != 1 {
		t.Fatalf("networks %v", engine.networks)
	}
	var network string
	for name, internal := range engine.networks {
		if !internal {
			t.Fatal("the target's network has a way out")
		}
		network = name
	}
	svc := engine.started[0]
	if svc.Network != network || svc.Alias != "target-postgres" || !strings.Contains(engine.envs[svc.Name], "POSTGRES_PASSWORD=") || slices.ContainsFunc(svc.Args, func(a string) bool { return strings.Contains(a, "PASSWORD") }) {
		t.Fatalf("the service: %+v, env %q", svc, engine.envs[svc.Name])
	}
	password := strings.TrimSpace(strings.SplitN(strings.SplitN(engine.envs[svc.Name], "POSTGRES_PASSWORD=", 2)[1], "\n", 2)[0])
	for i, c := range engine.runs {
		if c.Network != network || c.Entrypoint != "/tools/yoink" || c.Args[0] != "procedure-step" {
			t.Fatalf("step %d: %+v", i+1, c)
		}
		mounts := map[string]replay.Mount{}
		for _, m := range c.Mounts {
			mounts[m.Target] = m
		}
		for _, target := range []string{"/tools/yoink", api.PlanDir + "/step.json", "/point", "/work", api.AttemptDir, "/tmp", "/procedure"} {
			if _, ok := mounts[target]; !ok {
				t.Fatalf("step %d lacks %s: %+v", i+1, target, c.Mounts)
			}
		}
		if !mounts["/tools/yoink"].ReadOnly || !mounts["/procedure"].ReadOnly || !mounts[api.PlanDir+"/step.json"].ReadOnly {
			t.Fatalf("step %d: its program, files or plan are writable", i+1)
		}
		_, bound := mounts["/bindings/targetWriter"]
		_, reads := mounts["/bindings/targetReader"]
		if (bound || reads) != (len(c.Secrets) > 0) {
			t.Fatalf("step %d: a binding's files without its environment, or the reverse", i+1)
		}
		if bound && !strings.Contains(engine.envs[c.Name], "PGPASSWORD="+password+"\n") {
			t.Fatalf("step %d binds the target without its credential: %q", i+1, engine.envs[c.Name])
		}
	}
	// the restore steps run in one Pod (one binding, and steps without one), the verify steps in another: each Pod's
	// steps share its /tmp
	tmp := func(c replay.Container) string {
		for _, m := range c.Mounts {
			if m.Target == "/tmp" {
				return m.Source
			}
		}
		return ""
	}
	if tmp(engine.runs[0]) != tmp(engine.runs[3]) || tmp(engine.runs[3]) == tmp(engine.runs[4]) {
		t.Fatal("the steps' /tmp is not shared as their Pods share it")
	}
	if len(engine.removed) != 1 || len(engine.netRemoved) != 1 {
		t.Fatalf("the target stays: %v %v", engine.removed, engine.netRemoved)
	}
	if _, err := os.Stat(filepath.Join(report.Directory, "point")); !os.IsNotExist(err) {
		t.Fatal("the point's plaintext stays")
	}
	if _, err := os.Stat(filepath.Join(report.Directory, "report.json")); err != nil {
		t.Fatal(err)
	}
}

func TestAReplayTakesItsImagesFromTheRecoveryBundleBeforeAnyRegistry(t *testing.T) {
	layout, digest := fixtureLayout(t)
	f := newFixture(t, func(objs []*unstructured.Unstructured) {
		for _, o := range objs {
			if o.GetKind() == "ClusterBackupRuntime" && o.GetName() != "python-3" {
				if err := unstructured.SetNestedField(o.Object, digest, "spec", "image", "digest"); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	engine := &fakeEngine{}
	empty := t.TempDir()
	code, out, _ := f.replay(t, engine, "--bundle", empty, "--bundle", layout)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !slices.Equal(engine.loaded, []string{digest}) || len(engine.pulled) != 1 || !strings.HasPrefix(engine.pulled[0], "docker.io/library/python@") {
		t.Fatalf("loaded %v, pulled %v", engine.loaded, engine.pulled)
	}
	if engine.started[0].Image != "loaded-"+digest {
		t.Fatalf("the service runs %s", engine.started[0].Image)
	}
}

func TestAStepThatFailsEndsTheReplayWithItsExitCode(t *testing.T) {
	f := newFixture(t, nil)
	engine := &fakeEngine{fail: "restore-3"}
	code, out, _ := f.replay(t, engine)
	report := replaytest.ReadReport(t, out)
	if code != 1 || report.Outcome != replay.Failed || len(report.Steps) != 3 {
		t.Fatalf("exit %d, %+v", code, report)
	}
	last := report.Steps[2]
	if last.State != api.Failed || last.ExitCode == nil || *last.ExitCode != 3 || !strings.Contains(report.Message, "restore-3") {
		t.Fatalf("%+v", last)
	}
	raw, err := os.ReadFile(last.Log)
	if err != nil || !strings.Contains(string(raw), "the tool failed") {
		t.Fatalf("the step's standard error: %q %v", raw, err)
	}
}

func TestAnExistingTargetNeedsEveryBindingOfTheProfile(t *testing.T) {
	f := newFixture(t, nil)
	keys := replaytest.WriteKeys(t, t.TempDir(), "target.env", map[string]string{"host": "db.example.com", "port": "5432", "dbname": "restored", "username": "u", "password": "p", "sslmode": "require"})
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine, "--bind", "targetWriter="+keys, "--value", "database=restored")
	if code != 1 || !strings.Contains(out, "targetReader") || len(engine.runs) != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out, _ = f.replay(t, engine, "--bind", "targetWriter="+keys, "--bind", "targetReader="+keys, "--value", "database=restored", "--network", "lab")
	report := replaytest.ReadReport(t, out)
	if code != 0 || report.Target != "existing" || len(engine.started) != 0 || len(engine.networks) != 0 || engine.runs[0].Network != "lab" {
		t.Fatalf("exit %d, %+v", code, report)
	}
}

func TestAReplayWithoutTheBindingFormatsNamesThem(t *testing.T) {
	f := newFixture(t, nil)
	before := offline.NewEngine
	offline.NewEngine = func(string) (replay.Engine, error) { return &fakeEngine{}, nil }
	t.Cleanup(func() { offline.NewEngine = before })
	code, out := f.rp.Offline(t, "replay", f.point, "--in", t.TempDir(), "--worker", f.worker)
	if code != 1 || !strings.Contains(out, "libpq-environment") || !strings.Contains(out, "--catalog") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestRenderedDeclarationsReplaceEarlierGenerationsButNotTheirOwnSpec(t *testing.T) {
	objs := rendered(t, "testdata/database-catalog.yaml")
	catalog := replaytest.Catalog(t, objs, "region-a-cluster", "shop", "orders", "postgres-logical-v2", nil)
	var c struct {
		Procedure *unstructured.Unstructured `json:"procedure"`
	}
	if err := json.Unmarshal(catalog, &c); err != nil {
		t.Fatal(err)
	}
	decls := replaytest.Declarations(t, objs)
	current, err := decls.Find(t.Context(), "ClusterBackupProcedure", "", "postgres-logical-v2")
	if err != nil || current == nil || current.GetUID() == "" || current.GetGeneration() != 1 {
		t.Fatalf("%v %v", current, err)
	}
	frozen := c.Procedure
	if procedure.SpecsDiffer(current, frozen) {
		t.Fatal("the rendered procedure differs from the frozen one")
	}
	// a List of a cluster's objects, beside objects of other groups, which are left out
	list := `{"apiVersion":"v1","kind":"List","items":[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"x"}},` +
		`{"apiVersion":"` + api.Group + `/v1alpha2","kind":"ClusterBindingFormat","metadata":{"name":"f","uid":"u1","generation":4},"spec":{"env":{"A":"a"}}}]}`
	decls, err = replay.ParseDeclarations([]byte(list), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := decls.Find(t.Context(), "ConfigMap", "", "x"); got != nil {
		t.Fatal("an object of another group was taken")
	}
	if got, _ := decls.Find(t.Context(), "ClusterBindingFormat", "", "f"); got == nil || got.GetUID() != "u1" || got.GetGeneration() != 4 {
		t.Fatalf("%v", got)
	}
}

// fixtureLayout is an OCI layout of one tiny linux/amd64 image, as a retained recovery bundle holds it.
func fixtureLayout(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	blobs := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0o700); err != nil {
		t.Fatal(err)
	}
	pack := func(body []byte, media string) map[string]any {
		sum := fmt.Sprintf("%x", sha256.Sum256(body))
		if err := os.WriteFile(filepath.Join(blobs, sum), body, 0o600); err != nil {
			t.Fatal(err)
		}
		return map[string]any{"digest": "sha256:" + sum, "size": len(body), "mediaType": media}
	}
	layerBody := []byte("fixture layer contents")
	layer := pack(layerBody, "application/vnd.oci.image.layer.v1.tar")
	cfg, _ := json.Marshal(map[string]any{"os": "linux", "architecture": "amd64", "rootfs": map[string]any{"type": "layers", "diff_ids": []string{fmt.Sprintf("sha256:%x", sha256.Sum256(layerBody))}}})
	config := pack(cfg, "application/vnd.oci.image.config.v1+json")
	raw, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json", "config": config, "layers": []any{layer}})
	manifest := pack(raw, "application/vnd.oci.image.manifest.v1+json")
	if err := os.WriteFile(filepath.Join(dir, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, manifest["digest"].(string)
}

func TestARenderedLaterGenerationReplacesTheFrozenProcedure(t *testing.T) {
	f := newFixture(t, nil)
	// the procedure as rendered now: another verify step, and allEarlier, as values.yaml declares it
	for _, o := range f.objs {
		if o.GetKind() == "ClusterBackupProcedure" && o.GetName() == "postgres-logical-v2" {
			verify, _, _ := unstructured.NestedSlice(o.Object, "spec", "actions", "verify")
			if err := unstructured.SetNestedSlice(o.Object, verify[:1], "spec", "actions", "verify"); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.decls = replaytest.WriteDeclarations(t, t.TempDir(), f.objs)
	code, out, _ := f.replay(t, &fakeEngine{})
	report := replaytest.ReadReport(t, out)
	if code != 0 || report.Replaced == nil || report.Replaced.Replaces.Generation != 1 || len(report.Steps) != 5 {
		t.Fatalf("exit %d, %+v", code, report)
	}
}

func TestABindingsKeysFileNamesAMultiLineValueByItsFile(t *testing.T) {
	f := newFixture(t, nil)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "password"), []byte("line one\nline two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := replaytest.WriteKeys(t, dir, "target.env", map[string]string{"host": "db", "port": "5432", "dbname": "restored", "username": "u", "password": "@password", "sslmode": "require"})
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine, "--bind", "targetWriter="+keys, "--bind", "targetReader="+keys, "--value", "database=restored")
	if code != 0 || !strings.Contains(engine.envs[engine.runs[0].Name], "PGPASSWORD=line one\nline two\n") {
		t.Fatalf("exit %d %q\n%s", code, engine.envs[engine.runs[0].Name], out)
	}
}

// A recovery service with a further container, a generated certificate and credential files starts as its Pod does:
// the server on the target's network, its further container in the server's network namespace with the same data and
// file directories, the certificate for the service's host, the files rendered from the generated credentials, and
// the binding the steps receive made of the same credentials.
func TestAReplayStartsAServicesFurtherContainersCertificatesAndCredentialFiles(t *testing.T) {
	const ns = "yoink"
	objs := rendered(t, "testdata/api-server-catalog.yaml")
	manifests := replaytest.WriteDeclarations(t, t.TempDir(), objs)
	catalog := replaytest.Catalog(t, objs, "region-a-cluster", ns, "cluster-state", "cluster-state-v1", nil)
	dir := t.TempDir()
	point := filepath.Join(dir, "point")
	if err := os.Mkdir(point, 0o700); err != nil || os.WriteFile(filepath.Join(point, "cluster-state.tar"), []byte("stand-in"), 0o600) != nil {
		t.Fatal(err)
	}
	evidence := []procedure.Input{{Path: "/point/cluster-state.tar", Bytes: 8, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("stand-in")))}}
	rp := replaytest.NewRepo(t)
	ds := repository.DataSet{Cluster: "region-a-cluster", Namespace: ns, Name: "cluster-state"}
	rp.Seal(t, ds, "20261130t040000z", catalog, replay.Captured{Dir: point, Evidence: evidence})
	f := fixture{point: rp.Restore(t, ds, t.TempDir()), decls: manifests, worker: filepath.Join(dir, "yoink"), rp: rp}
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine, "--keep")
	report := replaytest.ReadReport(t, out)
	if code != 0 || len(engine.started) != 2 || len(report.Steps) != 2 {
		t.Fatalf("exit %d, %+v\n%s", code, report, out)
	}
	server, etcd := engine.started[0], engine.started[1]
	// each as the coordinator runs its container: the platform's security context with its runtime's capabilities
	if !reflect.DeepEqual(server.Security, coordinator.ContainerSecurity(0, []string{"NET_BIND_SERVICE"})) || !reflect.DeepEqual(etcd.Security, coordinator.ContainerSecurity(0, nil)) {
		t.Fatalf("security: server %+v, further %+v", server.Security, etcd.Security)
	}
	for _, step := range engine.runs {
		if !reflect.DeepEqual(step.Security, coordinator.ContainerSecurity(0, nil)) {
			t.Fatalf("step %s runs with %+v", step.Name, step.Security)
		}
	}
	if server.Alias != "target-api" || server.Join != "" || etcd.Join != server.Name || etcd.Network != "" || etcd.Alias != "" || etcd.Args[0] != "etcd" {
		t.Fatalf("server %+v, further container %+v", server, etcd)
	}
	mounts := func(c replay.Container) map[string]string {
		out := map[string]string{}
		for _, m := range c.Mounts {
			out[m.Target] = m.Source
		}
		return out
	}
	sm, em := mounts(server), mounts(etcd)
	if sm["/var/lib/etcd"] == "" || sm["/var/lib/etcd"] != em["/var/lib/etcd"] || sm["/credentials"] == "" || sm["/credentials"] != em["/credentials"] {
		t.Fatalf("the containers share no data or file directory: %v %v", sm, em)
	}
	read := func(path string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	crt, tokens := read(filepath.Join(sm["/credentials"], "tls.crt")), read(filepath.Join(sm["/credentials"], "tokens.csv"))
	block, _ := pem.Decode([]byte(crt))
	if block == nil {
		t.Fatal("tls.crt holds no certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || cert.VerifyHostname("target-api") != nil || cert.VerifyHostname("127.0.0.1") != nil {
		t.Fatalf("the certificate does not name the service's host: %v", err)
	}
	if !strings.Contains(read(filepath.Join(sm["/credentials"], "tls.key")), "PRIVATE KEY") {
		t.Fatal("tls.key holds no key")
	}
	// the restore step's binding: the service's address, its token and its certificate as the trust anchor
	var binding string
	for _, m := range engine.runs[0].Mounts {
		if m.Target == "/bindings/targetWriter" {
			binding = m.Source
		}
	}
	token := read(filepath.Join(binding, "token"))
	if read(filepath.Join(binding, "server")) != "https://target-api:6443" || read(filepath.Join(binding, "ca.crt")) != crt ||
		!strings.HasPrefix(tokens, token+",yoink-restore,") {
		t.Fatalf("the binding differs from the service's credentials")
	}
}

// withExtraActions gives the frozen procedure a parameter and two named extra actions: count, whose step binds nothing
// and expands the parameter, and probe, whose step binds the target.
func withExtraActions(objs []*unstructured.Unstructured) {
	for _, o := range objs {
		if o.GetKind() == "ClusterBackupProcedure" && o.GetName() == "postgres-logical-v2" {
			_ = unstructured.SetNestedStringSlice(o.Object, []string{"--all"}, "spec", "parameters", "scope")
			_ = unstructured.SetNestedField(o.Object, map[string]any{
				"count": []any{map[string]any{"exec": []any{"/usr/bin/env", "$(parameters.scope[*])"}}},
				"probe": []any{map[string]any{"bind": "targetWriter", "exec": []any{"/usr/bin/env"}}},
			}, "spec", "actions", "extra")
		}
	}
}

// An extra action runs alone, with its procedure's parameters as --set replaces them: one that binds nothing works on
// the point without a target, one that binds the target starts it.
func TestAReplayRunsANamedExtraActionWithParametersReplacedForTheRun(t *testing.T) {
	f := newFixture(t, withExtraActions)
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine, "--action", "count", "--set", `scope=["--namespace","shop"]`, "--keep")
	report := replaytest.ReadReport(t, out)
	if code != 0 || report.Target != "none" || report.Action != "count" || len(engine.started) != 0 || len(engine.networks) != 0 {
		t.Fatalf("exit %d, %+v\n%s", code, report, out)
	}
	if len(report.Steps) != 1 || report.Steps[0].Phase != "extra.count" || report.Steps[0].Index != 1 || engine.runs[0].Network != "none" {
		t.Fatalf("steps %+v, container %+v", report.Steps, engine.runs)
	}
	if !reflect.DeepEqual(report.Set, map[string][]string{"scope": {"--namespace", "shop"}}) {
		t.Fatalf("the report records %v", report.Set)
	}
	raw, err := os.ReadFile(filepath.Join(report.Directory, "plans", "extra.count-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan struct {
		Phase     string                     `json:"phase"`
		Procedure *unstructured.Unstructured `json:"procedure"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	scope, _, _ := unstructured.NestedStringSlice(plan.Procedure.Object, "spec", "parameters", "scope")
	if plan.Phase != "extra.count" || !slices.Equal(scope, []string{"--namespace", "shop"}) {
		t.Fatalf("the step's plan: phase %s, scope %v", plan.Phase, scope)
	}

	engine = &fakeEngine{}
	code, out, _ = f.replay(t, engine, "--action", "probe")
	report = replaytest.ReadReport(t, out)
	if code != 0 || report.Target != "services" || len(engine.started) != 1 || len(report.Steps) != 1 || report.Steps[0].Phase != "extra.probe" {
		t.Fatalf("exit %d, %+v\n%s", code, report, out)
	}
	if _, bound := mountsOf(engine.runs[0])["/bindings/targetWriter"]; !bound {
		t.Fatalf("the probe does not bind the target: %+v", engine.runs[0].Mounts)
	}
}

// A replay runs one phase alone when --action names it, and refuses an action or a parameter the procedure lacks.
func TestAReplayRefusesAnUndeclaredActionOrParameter(t *testing.T) {
	f := newFixture(t, withExtraActions)
	code, out, _ := f.replay(t, &fakeEngine{}, "--action", "verify")
	if report := replaytest.ReadReport(t, out); code != 0 || len(report.Steps) == 0 || slices.ContainsFunc(report.Steps, func(s replay.StepReport) bool { return s.Phase != "verify" }) {
		t.Fatalf("exit %d, %+v", code, report)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--action", "compare"}, "declares no action compare (restore, verify, or one of its extra actions: count, probe)"},
		{[]string{"--action", "count", "--set", `depth=["1"]`}, "declares no parameter depth"},
		{[]string{"--action", "count", "--set", `scope="--all"`}, "no JSON list of strings"},
	} {
		engine := &fakeEngine{}
		code, out, _ := f.replay(t, engine, c.args...)
		if code == 0 || !strings.Contains(out, c.want) || len(engine.runs) != 0 {
			t.Fatalf("%v: exit %d\n%s", c.args, code, out)
		}
	}
}

func mountsOf(c replay.Container) map[string]replay.Mount {
	out := map[string]replay.Mount{}
	for _, m := range c.Mounts {
		out[m.Target] = m
	}
	return out
}

// withRestoredCount has the procedure's first restore step report how many objects it restored (spec.restoredCount).
func withRestoredCount(objs []*unstructured.Unstructured) {
	for _, o := range objs {
		if o.GetName() != "postgres-logical-v2" {
			continue
		}
		steps, _, _ := unstructured.NestedSlice(o.Object, "spec", "actions", "restore")
		steps[0].(map[string]any)["outputs"] = map[string]any{"restored": map[string]any{"type": "string", "file": "/work/restored"}}
		_ = unstructured.SetNestedSlice(o.Object, steps, "spec", "actions", "restore")
		_ = unstructured.SetNestedField(o.Object, map[string]any{"output": "restored"}, "spec", "restoredCount")
	}
}

// A replay whose procedure counts what its restore wrote ends RestoredNothing when the count is 0, with exit code 0 and
// its end line saying so; one that restored objects ends Succeeded.
func TestAReplayThatRestoredNothingSaysSo(t *testing.T) {
	f := newFixture(t, withRestoredCount)
	engine := &fakeEngine{outputs: map[string]map[string]string{"restore-1": {"restored": "0"}}}
	code, out, _ := f.replay(t, engine)
	report := replaytest.ReadReport(t, out)
	if code != 0 || report.Outcome != replay.RestoredNothing || !strings.Contains(report.Message, "restored nothing: restore-1 reported 0 objects") {
		t.Fatalf("exit %d, %+v\n%s", code, report, out)
	}
	if !strings.Contains(out, "Succeeded, restored nothing: 0 objects") {
		t.Fatalf("the end line: %s", out)
	}
	engine = &fakeEngine{outputs: map[string]map[string]string{"restore-1": {"restored": "7"}}}
	code, out, _ = f.replay(t, engine)
	if report := replaytest.ReadReport(t, out); code != 0 || report.Outcome != replay.Succeeded {
		t.Fatalf("exit %d, %+v", code, report)
	}
}

// A replay feeds each step that reads an artifact from the point's tar, as a Restore's stream server feeds it from the
// repository: its directory never holds a copy of the artifact, only the files a capture step wrote into /point itself.
func TestAReplayStreamsEachArtifactFromThePointsTar(t *testing.T) {
	dump := strings.Repeat("PGDMP rows ", 3<<20)
	f := newFixtureWith(t, nil, map[string]string{"database.dump": dump, "database.json": `{"format":2}`})
	engine := &fakeEngine{}
	code, out, work := f.replay(t, engine, "--keep")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	report := replaytest.ReadReport(t, out)
	want := fmt.Sprintf("%d sha256:%x", len(dump), sha256.Sum256([]byte(dump)))
	// restore-4 of the fixture's procedure reads the dump on its standard input
	readers := 0
	for name, got := range engine.read {
		if got != want {
			t.Errorf("%s read %s, not the dump", name, got)
		}
		readers++
	}
	if readers != 1 {
		t.Fatalf("%d steps read the dump: %v", readers, engine.read)
	}
	entries, err := os.ReadDir(filepath.Join(report.Directory, "point"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "database.json" {
		t.Fatalf("the replay's point holds %v (%v) under %s", entries, err, work)
	}
}
