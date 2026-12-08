package replaytest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// ModuleRoot is the directory of the module this package belongs to.
func ModuleRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

// Lab is an end-to-end test's container engine, step program and network.
type Lab struct {
	T       *testing.T
	Engine  *replay.CLI
	Worker  string
	Network string
	Dir     string
}

// NewLab is a lab with the engine YOINK_ENGINE names (podman or docker), the step program built from the module and a
// network of its own, removed when the test ends. It skips the test unless YOINK_PROCEDURE_IMAGES=1 (the pipeline's
// procedures job), since it runs the procedures' images.
func NewLab(t *testing.T) *Lab {
	t.Helper()
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to capture and replay the procedures in their images")
	}
	engine, err := replay.NewCLI(os.Getenv("YOINK_ENGINE"))
	if err != nil {
		t.Fatal(err)
	}
	l := &Lab{T: t, Engine: engine, Dir: t.TempDir()}
	l.Worker = Worker(t, ModuleRoot(), l.Dir)
	l.Network = "yoink-e2e-" + strings.ToLower(rand.Text()[:8])
	l.Do("network", "create", l.Network)
	t.Cleanup(func() { _ = exec.Command(engine.Program, "network", "rm", "-f", l.Network).Run() })
	return l
}

// Do runs the engine's CLI with args and returns its output; it fails the test when the command fails.
func (l *Lab) Do(args ...string) string {
	l.T.Helper()
	out, err := exec.Command(l.Engine.Program, args...).CombinedOutput()
	if err != nil {
		l.T.Fatalf("%s %s: %v\n%s", l.Engine.Program, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// Repo is a repository of one region (region-a, bucket repo-region-a) and the escrowed key its points are encrypted to.
type Repo struct {
	Server *s3test.Server
	Escrow *age.X25519Identity
}

// NewRepo is a repository in a test store, closed when the test ends.
func NewRepo(t *testing.T) *Repo {
	escrow, _ := age.GenerateX25519Identity()
	srv := s3test.New(map[string]string{"restore": "one-day", "writer": "w"})
	t.Cleanup(srv.Close)
	srv.AddBucket("repo-region-a", "region-a", 30, map[string][]string{"writer": {s3test.Put, s3test.Get, s3test.List}, "restore": {s3test.Get, s3test.List}})
	return &Repo{Server: srv, Escrow: escrow}
}

// Seal writes a captured point as a seal does: the tar of the catalog, the evidence and the point's files, encrypted
// to the escrowed key, with the manifest that vouches for the catalog and records the capture's outputs.
func (rp *Repo) Seal(t *testing.T, ds repository.DataSet, run string, catalog []byte, captured replay.Captured) {
	t.Helper()
	c := rp.Server.Client("region-a", "writer")
	Seal(t, ds, run, catalog, captured, rp.Escrow.Recipient().String(), func(ctx context.Context, key string, body []byte) error {
		return c.Put(ctx, "repo-region-a", key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)})
	})
}

// Offline runs `yoink --offline <args>` against the repository and returns its exit code and output.
func (rp *Repo) Offline(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	env := &offline.Env{
		Out: &out, Err: &errOut, Version: "test", Now: time.Now,
		Open: func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
			c := rp.Server.Client(spec.Region, creds.AccessKey)
			c.Creds = creds
			return c.Bucket(spec.Bucket), nil
		},
		Secret: func(string) (string, error) { return "", nil },
		Getenv: func(k string) string {
			return map[string]string{"AWS_ACCESS_KEY_ID": "restore", "AWS_SECRET_ACCESS_KEY": "one-day"}[k]
		},
	}
	code := offline.Main(t.Context(), args, env)
	return code, out.String() + errOut.String()
}

// Restore writes the newest point of ds with the offline restore into dir and returns the tar's path.
func (rp *Repo) Restore(t *testing.T, ds repository.DataSet, dir string) string {
	t.Helper()
	identity := filepath.Join(dir, "escrow")
	if err := os.WriteFile(identity, []byte(rp.Escrow.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := rp.Offline(t, "restore", ds.Namespace+"/"+ds.Name, "--bucket", "region-a/repo-region-a", "--region-endpoint", "region-a=https://s3.region-a.example.com",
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

// Find is the object of kind and name among objs, as the cluster holds it (Live).
func Find(t *testing.T, objs []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			return Live(o)
		}
	}
	t.Fatalf("no %s %s", kind, name)
	return nil
}

// WriteDeclarations writes the declarations as the YAML documents a chart renders into dir and returns the file's path.
func WriteDeclarations(t *testing.T, dir string, objs []*unstructured.Unstructured) string {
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

// Declarations are the declarations as the replay reads them from a file (WriteDeclarations).
func Declarations(t *testing.T, objs []*unstructured.Unstructured) *replay.Declarations {
	t.Helper()
	raw, err := os.ReadFile(WriteDeclarations(t, t.TempDir(), objs))
	if err != nil {
		t.Fatal(err)
	}
	d, err := replay.ParseDeclarations(raw, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// WriteKeys writes a binding's keys as a keys file (<key>=<value> lines, sorted) into dir and returns its path.
func WriteKeys(t *testing.T, dir, name string, keys map[string]string) string {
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

// WriteFile writes content as dir/name and returns its path.
func WriteFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// ReadReport reads the report whose path a replay's output names last ("the report: <path>").
func ReadReport(t *testing.T, out string) replay.Report {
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

// Phases counts a report's steps that succeeded with exit code 0, by phase.
func Phases(r replay.Report) map[string]int {
	out := map[string]int{}
	for _, s := range r.Steps {
		if s.State == api.Succeeded && s.ExitCode != nil && *s.ExitCode == 0 {
			out[s.Phase]++
		}
	}
	return out
}

// Writer writes each write to the test's log, line by line.
type Writer struct{ T *testing.T }

func (w Writer) Write(p []byte) (int, error) {
	w.T.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// LastN is the last n lines of s.
func LastN(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
