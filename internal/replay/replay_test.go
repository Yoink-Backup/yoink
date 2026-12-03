package replay_test

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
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

func (f *fakeEngine) Run(_ context.Context, c replay.Container, _ io.Reader, _, stderr io.Writer) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, c)
	f.env(c)
	if f.fail != "" && strings.Contains(c.Name, "-"+f.fail+"-") {
		fmt.Fprintln(stderr, "the tool failed")
		return 3, nil
	}
	if len(c.Args) == 3 && c.Args[0] == "procedure-step" {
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

// fixture is a sealed and offline-restored point of postgres-logical-v2, whose files are stand-ins: the fake engine
// runs no tool.
type fixture struct {
	point, decls, worker string
	objs                 []*unstructured.Unstructured
	rp                   *repo
}

func newFixture(t *testing.T, edit func([]*unstructured.Unstructured)) fixture {
	t.Helper()
	objs := rendered(t, "../../procedures/postgres/values.yaml")
	if edit != nil {
		edit(objs)
	}
	catalog := frozenCatalog(t, objs, "orders", "postgres-logical-v2", nil)
	dir := t.TempDir()
	point := filepath.Join(dir, "point")
	if err := os.Mkdir(point, 0o700); err != nil {
		t.Fatal(err)
	}
	var evidence []procedure.Input
	for name, body := range map[string]string{"database.dump": "PGDMP stand-in", "database.json": `{"format":2}`} {
		if err := os.WriteFile(filepath.Join(point, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		evidence = append(evidence, procedure.Input{Path: "/point/" + name, Bytes: int64(len(body)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body)))})
	}
	rp := newRepo(t)
	ds := repository.DataSet{Cluster: "region-a-cluster", Namespace: "shop", Name: "orders"}
	rp.seal(t, ds, "20261130t040000z", catalog, replay.Captured{Dir: point, Evidence: evidence})
	restored := t.TempDir()
	f := fixture{point: rp.restore(t, ds, restored), objs: objs, rp: rp, worker: filepath.Join(dir, "yoink")}
	f.decls = writeDeclarations(t, restored, objs)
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
	code, out := f.rp.offline(t, append([]string{"replay", f.point, "--in", work, "--catalog", f.decls, "--worker", f.worker}, args...)...)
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
	report := readReport(t, out)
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
	report := readReport(t, out)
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
	keys := writeKeys(t, t.TempDir(), "target.env", map[string]string{"host": "db.example.com", "port": "5432", "dbname": "restored", "username": "u", "password": "p", "sslmode": "require"})
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine, "--bind", "targetWriter="+keys, "--value", "database=restored")
	if code != 1 || !strings.Contains(out, "targetReader") || len(engine.runs) != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out, _ = f.replay(t, engine, "--bind", "targetWriter="+keys, "--bind", "targetReader="+keys, "--value", "database=restored", "--network", "lab")
	report := readReport(t, out)
	if code != 0 || report.Target != "existing" || len(engine.started) != 0 || len(engine.networks) != 0 || engine.runs[0].Network != "lab" {
		t.Fatalf("exit %d, %+v", code, report)
	}
}

func TestAReplayWithoutTheBindingFormatsNamesThem(t *testing.T) {
	f := newFixture(t, nil)
	before := offline.NewEngine
	offline.NewEngine = func(string) (replay.Engine, error) { return &fakeEngine{}, nil }
	t.Cleanup(func() { offline.NewEngine = before })
	code, out := f.rp.offline(t, "replay", f.point, "--in", t.TempDir(), "--worker", f.worker)
	if code != 1 || !strings.Contains(out, "libpq-environment") || !strings.Contains(out, "--catalog") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestRenderedDeclarationsReplaceEarlierGenerationsButNotTheirOwnSpec(t *testing.T) {
	objs := rendered(t, "../../procedures/postgres/values.yaml")
	catalog := frozenCatalog(t, objs, "orders", "postgres-logical-v2", nil)
	var c struct {
		Procedure *unstructured.Unstructured `json:"procedure"`
	}
	if err := json.Unmarshal(catalog, &c); err != nil {
		t.Fatal(err)
	}
	decls, err := replay.ParseDeclarations([]byte(writeDeclarationsString(t, objs)), time.Now())
	if err != nil {
		t.Fatal(err)
	}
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
	f.decls = writeDeclarations(t, t.TempDir(), f.objs)
	code, out, _ := f.replay(t, &fakeEngine{})
	report := readReport(t, out)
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
	keys := writeKeys(t, dir, "target.env", map[string]string{"host": "db", "port": "5432", "dbname": "restored", "username": "u", "password": "@password", "sslmode": "require"})
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine, "--bind", "targetWriter="+keys, "--bind", "targetReader="+keys, "--value", "database=restored")
	if code != 0 || !strings.Contains(engine.envs[engine.runs[0].Name], "PGPASSWORD=line one\nline two\n") {
		t.Fatalf("exit %d %q\n%s", code, engine.envs[engine.runs[0].Name], out)
	}
}

// A step that puts an object set back into /work copies the objects the offline restore wrote beside the point, each
// checked against the point's index, and writes the inventory of what it wrote; the steps after it read them there.
func TestAReplayPutsAnObjectSetBackIntoWork(t *testing.T) {
	objs := rendered(t, "../../procedures/postgres/values.yaml")
	for _, o := range objs {
		if o.GetKind() == "ClusterBackupProcedure" && o.GetName() == "postgres-logical-v2" {
			spec := o.Object["spec"].(map[string]any)
			spec["artifacts"] = map[string]any{
				"set":       map[string]any{"type": "versionedObjectSet", "source": "bucket", "inventory": "/point/objects.json"},
				"inventory": map[string]any{"type": "file", "path": "/point/objects.json"},
			}
			spec["actions"].(map[string]any)["restore"] = []any{
				map[string]any{"materialize": map[string]any{"artifact": "set", "destination": "work/objects", "preserveObjectKeys": true, "writtenInventory": "/work/written.json"}},
				map[string]any{"runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "python-3"}, "exec": []any{"python3", "-c", "pass"}},
			}
			spec["actions"].(map[string]any)["verify"] = []any{map[string]any{"runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "python-3"}, "exec": []any{"python3", "-c", "pass"}}}
		}
	}
	catalog := frozenCatalog(t, objs, "files", "postgres-logical-v2", nil)
	objects := map[string]string{"a.txt": "first", "dir/b.bin": "second object"}
	var index repository.BucketIndex
	var inventory []map[string]any
	for _, k := range []string{"a.txt", "dir/b.bin"} {
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(objects[k])))
		index.Objects = append(index.Objects, repository.BucketObject{Key: k, SourceVersion: "v1", Size: int64(len(objects[k])), SHA256: sum})
		inventory = append(inventory, map[string]any{"key": k, "versionId": "v1", "size": len(objects[k]), "sha256": sum})
	}
	rawIndex, _ := json.Marshal(index)
	rawInventory, _ := json.Marshal(map[string]any{"objects": inventory})
	dir := t.TempDir()
	point := filepath.Join(dir, "point")
	if err := os.Mkdir(point, 0o700); err != nil || os.WriteFile(filepath.Join(point, "objects.json"), rawInventory, 0o600) != nil {
		t.Fatal(err)
	}
	evidence := []procedure.Input{{Path: "/point/objects.json", Bytes: int64(len(rawInventory)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(rawInventory))}}
	// the point as the offline restore writes it: its tar with the set's index, its manifest and the set's objects
	tarPath := filepath.Join(dir, "region-a-cluster-shop-files-20261130t040000z.tar")
	writeTar(t, tarPath, map[string][]byte{repository.CatalogName: catalog, repository.EvidenceName: mustJSON(t, evidence),
		repository.ObjectSetEntry("set"): rawIndex, "point/objects.json": rawInventory})
	m := repository.Manifest{Format: repository.Format, Kind: repository.KindProcedure, DataSet: repository.DataSet{Cluster: "region-a-cluster", Namespace: "shop", Name: "files"},
		Run: "20261130t040000z", Recipients: []string{"age1stand-in"},
		Payload: repository.Payload{Format: repository.PointArchive, Parts: []repository.Part{{Name: repository.PartName(0), Size: 1, SHA256: "stand-in"}}},
		Checks:  map[string]string{"catalog": fmt.Sprintf("sha256:%x", sha256.Sum256(catalog)), repository.ObjectSetCheck("set"): repository.Digest(rawIndex)}}
	rawManifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strings.TrimSuffix(tarPath, ".tar")+".manifest.json", rawManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range objects {
		p := filepath.Join(strings.TrimSuffix(tarPath, ".tar")+".objectsets", "set", filepath.FromSlash(k))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil || os.WriteFile(p, []byte(v), 0o600) != nil {
			t.Fatal(err)
		}
	}
	f := fixture{point: tarPath, decls: writeDeclarations(t, dir, objs), worker: filepath.Join(dir, "yoink"), rp: newRepo(t)}
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine, "--keep")
	report := readReport(t, out)
	if code != 0 || len(report.Steps) != 3 || report.Steps[0].ExitCode != nil {
		t.Fatalf("exit %d, %+v\n%s", code, report, out)
	}
	got, err := os.ReadFile(filepath.Join(report.Directory, "work", "objects", "dir", "b.bin"))
	if err != nil || string(got) != "second object" {
		t.Fatalf("%q %v", got, err)
	}
	written, err := os.ReadFile(filepath.Join(report.Directory, "work", "written.json"))
	if err != nil || !strings.Contains(string(written), `"key":"a.txt"`) {
		t.Fatalf("%s %v", written, err)
	}
	// an object that differs from the index fails the step, and the replay
	if err := os.WriteFile(filepath.Join(strings.TrimSuffix(tarPath, ".tar")+".objectsets", "set", "a.txt"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ = f.replay(t, &fakeEngine{}, "--keep")
	report = readReport(t, out)
	if code != 1 || report.Outcome != replay.Failed || !strings.Contains(report.Message, "object 0 of set set") {
		t.Fatalf("exit %d, %+v", code, report)
	}
	if _, err := os.Stat(filepath.Join(report.Directory, "work", "objects", "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed replay left an unverified object in the work directory: %v", err)
	}
}

func writeTar(t *testing.T, path string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(files[name])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(files[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A recovery service with a further container, a generated certificate and credential files starts as its Pod does:
// the server on the target's network, its further container in the server's network namespace with the same data and
// file directories, the certificate for the service's host, the files rendered from the generated credentials, and
// the binding the steps receive made of the same credentials.
func TestAReplayStartsAServicesFurtherContainersCertificatesAndCredentialFiles(t *testing.T) {
	const ns = "yoink"
	manifests := "../../procedures/cluster-state/manifests.yaml"
	objs := replaytest.PlatformDeclarations(t, manifests, ns)
	catalog := replaytest.Catalog(t, objs, "region-a-cluster", ns, "cluster-state", "cluster-state-v1", nil)
	dir := t.TempDir()
	point := filepath.Join(dir, "point")
	if err := os.Mkdir(point, 0o700); err != nil || os.WriteFile(filepath.Join(point, "cluster-state.tar"), []byte("stand-in"), 0o600) != nil {
		t.Fatal(err)
	}
	evidence := []procedure.Input{{Path: "/point/cluster-state.tar", Bytes: 8, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("stand-in")))}}
	rp := newRepo(t)
	ds := repository.DataSet{Cluster: "region-a-cluster", Namespace: ns, Name: "cluster-state"}
	rp.seal(t, ds, "20261130t040000z", catalog, replay.Captured{Dir: point, Evidence: evidence})
	f := fixture{point: rp.restore(t, ds, t.TempDir()), decls: manifests, worker: filepath.Join(dir, "yoink"), rp: rp}
	engine := &fakeEngine{}
	code, out, _ := f.replay(t, engine, "--keep")
	report := readReport(t, out)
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
	report := readReport(t, out)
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
	report = readReport(t, out)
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
	if report := readReport(t, out); code != 0 || len(report.Steps) == 0 || slices.ContainsFunc(report.Steps, func(s replay.StepReport) bool { return s.Phase != "verify" }) {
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
	report := readReport(t, out)
	if code != 0 || report.Outcome != replay.RestoredNothing || !strings.Contains(report.Message, "restored nothing: restore-1 reported 0 objects") {
		t.Fatalf("exit %d, %+v\n%s", code, report, out)
	}
	if !strings.Contains(out, "Succeeded, restored nothing: 0 objects") {
		t.Fatalf("the end line: %s", out)
	}
	engine = &fakeEngine{outputs: map[string]map[string]string{"restore-1": {"restored": "7"}}}
	code, out, _ = f.replay(t, engine)
	if report := readReport(t, out); code != 0 || report.Outcome != replay.Succeeded {
		t.Fatalf("exit %d, %+v", code, report)
	}
}
