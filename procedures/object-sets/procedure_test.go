// Package objectsets_test checks the object-set recipe (the chart's recipe object-sets): its runtime embeds object_sets.py byte for byte,
// and, with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job), its capture, restore and verify steps run as their
// Jobs run them, each in its runtime's image on a read-only root file system as the step's user: the capture reads a
// versioned bucket of versitygw, the restore test writes its sample into the recovery service private-s3, as the
// coordinator starts it, and the verify step checks it there; the into steps write every object into an empty bucket.
// DOCKER or YOINK_ENGINE names another docker-compatible CLI, such as podman.
package objectsets_test

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

type image struct {
	Digest  string `json:"digest"`
	Sources []struct {
		Registry string `json:"registry"`
	} `json:"sources"`
}

func (i image) ref() string { return i.Sources[0].Registry + "@" + i.Digest }

type step struct {
	Bind  string   `json:"bind"`
	Exec  []string `json:"exec"`
	Stdin *struct {
		Artifact string `json:"artifact"`
	} `json:"stdin"`
	Stdout *struct {
		Artifact string `json:"artifact"`
		File     string `json:"file"`
	} `json:"stdout"`
}

type values struct {
	ProcedureCatalog struct {
		SharedRuntimes map[string]struct {
			Image image `json:"image"`
			Files struct {
				MountPath string            `json:"mountPath"`
				Items     map[string]string `json:"items"`
			} `json:"files"`
		} `json:"sharedRuntimes"`
		SharedRecoveryServices map[string]struct {
			DataPath string            `json:"dataPath"`
			Writable []string          `json:"writablePaths"`
			Env      map[string]string `json:"env"`
			Outputs  map[string]struct {
				Binding map[string]string `json:"binding"`
			} `json:"outputs"`
			Readiness struct {
				Exec []string `json:"exec"`
			} `json:"readiness"`
		} `json:"sharedRecoveryServices"`
		SharedBindingFormats map[string]struct {
			Env map[string]string `json:"env"`
		} `json:"sharedBindingFormats"`
		SharedProcedures map[string]struct {
			Artifacts map[string]struct {
				Path string `json:"path"`
			} `json:"artifacts"`
			Actions map[string][]step `json:"actions"`
		} `json:"sharedProcedures"`
	} `json:"procedureCatalog"`
}

func readValues(t *testing.T) values {
	t.Helper()
	raw, err := os.ReadFile(recipe.Path("object-sets"))
	if err != nil {
		t.Fatal(err)
	}
	var v values
	if err := yaml.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestTheRuntimeEmbedsItsScript(t *testing.T) {
	want, err := os.ReadFile("object_sets.py")
	if err != nil {
		t.Fatal(err)
	}
	if readValues(t).ProcedureCatalog.SharedRuntimes["object-sets"].Files.Items["object_sets.py"] != string(want) {
		t.Error("the recipe object-sets embeds another object_sets.py than procedures/object-sets holds")
	}
}

// lab runs the recipe's steps and stores.
type lab struct {
	t        *testing.T
	v        values
	platform *containertest.Platform
	network  string
	files    string
	dir      string
	// replace is the Restore's $(restore.replace) an into step reads, false unless a test replaces
	replace string
}

// gateway starts versitygw as the recovery service private-s3 runs, extra environment added, and returns its host.
func (l *lab) gateway(extra map[string]string) string {
	svc := l.v.ProcedureCatalog.SharedRecoveryServices["private-s3"]
	env := map[string]string{}
	for k, v := range svc.Env {
		env[k] = strings.NewReplacer("$(credentials.accessKey)", "access", "$(credentials.secretKey)", "secret").Replace(v)
	}
	for k, v := range extra {
		env[k] = v
	}
	host := "s3-" + strings.ToLower(rand.Text()[:8])
	tmpfs := append([]string{svc.DataPath}, svc.Writable...)
	if d := extra["VGW_VERSIONING_DIR"]; d != "" {
		tmpfs = append(tmpfs, d)
	}
	name := l.platform.Start(replay.Container{Image: l.v.ProcedureCatalog.SharedRuntimes["object-store-server"].Image.ref(),
		Network: l.network, Alias: host, Tmpfs: tmpfs, Secrets: env})
	l.platform.Ready(name, svc.Readiness.Exec, 2*time.Minute)
	return host
}

// binding is the step environment of the format s3-environment for a bucket of a gateway.
func (l *lab) binding(host, bucket string) map[string]string {
	keys := map[string]string{"endpoint": "http://" + host + ":7070", "region": "local", "bucket": bucket, "access-key-id": "access", "secret-access-key": "secret"}
	env := map[string]string{}
	for name, key := range l.v.ProcedureCatalog.SharedBindingFormats["s3-environment"].Env {
		env[name] = keys[key]
	}
	return env
}

// python runs a program in the recipe's runtime with object_sets.py importable, as the step's user.
func (l *lab) python(env map[string]string, program string) string {
	l.t.Helper()
	out, err := l.platform.Run(replay.Container{Image: l.v.ProcedureCatalog.SharedRuntimes["object-sets"].Image.ref(), Network: l.network,
		Tmpfs: []string{"/tmp"}, Secrets: env, Entrypoint: "python3", Args: []string{"-c", program},
		Mounts: []replay.Mount{{Source: l.files, Target: "/procedure", ReadOnly: true}}}, nil)
	if err != nil {
		l.t.Fatal(err)
	}
	return out
}

// run executes a phase's steps as their Jobs do, in a run directory with /point and /work.
func (l *lab) run(phase string, point, work string, binding map[string]string) {
	l.t.Helper()
	proc := l.v.ProcedureCatalog.SharedProcedures["object-set-v1"]
	for _, s := range proc.Actions[phase] {
		args := slices.Clone(s.Exec[1:])
		for i, a := range args {
			args[i] = strings.ReplaceAll(a, "$(restore.replace)", cmp.Or(l.replace, "false"))
		}
		c := replay.Container{Image: l.v.ProcedureCatalog.SharedRuntimes["object-sets"].Image.ref(), Network: l.network, Tmpfs: []string{"/tmp"},
			Workdir: "/work", Entrypoint: s.Exec[0], Args: args, Mounts: []replay.Mount{{Source: point, Target: "/point"}, {Source: work, Target: "/work"},
				{Source: l.files, Target: "/procedure", ReadOnly: true}}}
		if s.Bind != "" {
			c.Secrets = binding
		}
		var stdin []byte
		if s.Stdin != nil {
			var err error
			if stdin, err = os.ReadFile(filepath.Join(point, strings.TrimPrefix(proc.Artifacts[s.Stdin.Artifact].Path, "/point/"))); err != nil {
				l.t.Fatal(err)
			}
		}
		out, err := l.platform.Run(c, stdin)
		if err != nil {
			l.t.Fatalf("%s step %v: %v", phase, s.Exec, err)
		}
		if s.Stdout != nil {
			target := filepath.Join(work, strings.TrimPrefix(s.Stdout.File, "/work/"))
			if s.Stdout.Artifact != "" {
				target = filepath.Join(point, strings.TrimPrefix(proc.Artifacts[s.Stdout.Artifact].Path, "/point/"))
			}
			if err := os.WriteFile(target, []byte(out), 0o644); err != nil {
				l.t.Fatal(err)
			}
		}
	}
}

// writable is a directory every step user may write, as a run volume is.
func (l *lab) writable(name string) string {
	dir := filepath.Join(l.dir, name)
	if err := os.Mkdir(dir, 0o777); err != nil {
		l.t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		l.t.Fatal(err)
	}
	return dir
}

// seed is the program that fills the source bucket: versioning on, objects of every form, one overwritten, one
// deleted.
const seed = `
import os, sys
sys.path.insert(0, "/procedure")
import object_sets as s
b = s.Bucket(os.environ)
b.create()
b.call("PUT", query={"versioning": ""}, body=b'<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>')
for key, body, headers in [
    ("a/old", b"first", {}),
    ("a/old", b"second write", {"content-type": "text/plain", "x-amz-meta-owner": "ops"}),
    ("@scope/pkg/-/pkg-1.0.0.tgz", b"tarball", {"content-type": "application/gzip"}),
    ("with space+plus/ü", b"unicode", {}),
    ("empty", b"", {}),
    ("gone", b"deleted later", {}),
]:
    b.call("PUT", key, headers=headers, body=body)
b.call("DELETE", "gone")
`

func TestTheStepsRunInTheirUpstreamImages(t *testing.T) {
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to run the recipe's steps in their images")
	}
	l := &lab{t: t, v: readValues(t), platform: containertest.New(t), dir: t.TempDir()}
	l.network = l.platform.Network(false)
	l.files = filepath.Join(l.dir, "files")
	if err := os.Mkdir(l.files, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range l.v.ProcedureCatalog.SharedRuntimes["object-sets"].Files.Items {
		if err := os.WriteFile(filepath.Join(l.files, name), []byte(content), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	source := l.gateway(map[string]string{"VGW_VERSIONING_DIR": "/versions"})
	l.python(l.binding(source, "source"), seed)

	point, capture := l.writable("point"), l.writable("capture")
	l.run("capture", point, capture, l.binding(source, "source"))
	if entries, _ := os.ReadDir(capture); len(entries) != 0 {
		t.Errorf("the capture left %d scratch files in /work", len(entries))
	}

	// a restore test: the private store gets the sample, and verify finds exactly it
	target := l.gateway(nil)
	work := l.writable("restore")
	l.run("restore", point, work, l.binding(target, "restore"))
	l.run("verify", point, work, l.binding(target, "restore"))
	verified, err := os.ReadFile(filepath.Join(work, "verified"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(verified)) != "4" {
		t.Errorf("verify checked %q objects, want the 4 current ones", verified)
	}

	// an into: every object into an existing, empty bucket
	into := l.gateway(nil)
	l.python(l.binding(into, "copy"), `import os, sys; sys.path.insert(0, "/procedure"); import object_sets as s; s.Bucket(os.environ).create()`)
	work = l.writable("into")
	l.run("into", point, work, l.binding(into, "copy"))
	keys := l.python(l.binding(into, "copy"), `import os, sys, json; sys.path.insert(0, "/procedure"); import object_sets as s; print(json.dumps(sorted(s.Bucket(os.environ).keys())))`)
	var got []string
	if err := json.Unmarshal([]byte(keys), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{"@scope/pkg/-/pkg-1.0.0.tgz", "a/old", "empty", "with space+plus/ü"}
	if !slices.Equal(got, want) {
		t.Errorf("the into wrote %q, want %q", got, want)
	}

	// a replacing into (a switchover rerun's) deletes what the bucket holds, an app's later object among it, first
	l.python(l.binding(into, "copy"), `import os, sys; sys.path.insert(0, "/procedure"); import object_sets as s; s.Bucket(os.environ).call("PUT", "written-later", body=b"x")`)
	l.replace = "true"
	l.run("into", point, l.writable("into-replace"), l.binding(into, "copy"))
	keys = l.python(l.binding(into, "copy"), `import os, sys, json; sys.path.insert(0, "/procedure"); import object_sets as s; print(json.dumps(sorted(s.Bucket(os.environ).keys())))`)
	got = nil
	if err := json.Unmarshal([]byte(keys), &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the replacing into left %q, want %q", got, want)
	}
}
