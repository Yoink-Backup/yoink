package procedure

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// additionsCatalog is a frozen catalog whose procedure's one capture step runs the runtime tools, whose spec is spec
// beside its image.
func additionsCatalog(t *testing.T, spec map[string]any) ([]byte, []byte) {
	t.Helper()
	obj := func(kind, name, ns string, spec any) map[string]any {
		return map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "generation": 1}, "spec": spec}
	}
	ref := map[string]string{"kind": "ClusterBackupRuntime", "name": "tools"}
	actions := map[string]any{"capture": []any{map[string]any{"exec": []string{"python3", "/procedure/check.py"}, "writablePaths": []string{"/var/cache/tool"}}}}
	proc := obj("ClusterBackupProcedure", "db", "", map[string]any{"actions": actions, "targetProfileRef": "target", "subjectTypes": []any{map[string]string{"kind": "ConfigMap", "apiVersion": "v1"}}, "runtimeRef": ref})
	ds := obj("DataSet", "orders", "shop", map[string]any{"subjectRef": map[string]string{"kind": "ConfigMap", "apiVersion": "v1", "name": "orders"}, "procedureRef": map[string]string{"kind": "ClusterBackupProcedure", "name": "db"}})
	target := obj("ClusterRecoveryTargetProfile", "target", "", map[string]any{"isolation": "private", "storage": map[string]string{"encryption": "required", "lifetime": "request"}})
	full := map[string]any{"image": map[string]any{"digest": digest([]byte("server")), "platform": "linux/" + runtime.GOARCH, "sources": []any{map[string]any{"registry": "registry.example.com/server"}, map[string]any{"recoveryBundle": true}}}}
	for k, v := range spec {
		full[k] = v
	}
	rt := obj("ClusterBackupRuntime", "tools", "", full)
	b, err := json.Marshal(map[string]any{"version": 1, "cluster": "east", "subjectUID": "source-uid", "dataSet": ds, "procedure": proc, "targetProfile": target, "runtimes": []any{rt}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(map[string]any{"runID": "run", "phase": "capture", "stepIndex": 1, "timeout": "30s"})
	if err != nil {
		t.Fatal(err)
	}
	return b, req
}

// A runtime adds files declared inline to its image: every step that runs the runtime carries them in its
// digest-pinned document.
func TestARuntimesFilesReachItsSteps(t *testing.T) {
	catalog, req := additionsCatalog(t, map[string]any{
		"files": map[string]any{"mountPath": "/procedure", "items": map[string]any{"check.py": "print('ok')\n"}},
	})
	raw, pin, err := Prepare(catalog, digest(catalog), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	step, err := Inspect(raw, pin)
	if err != nil {
		t.Fatal(err)
	}
	if step.Files == nil || step.Files.MountPath != "/procedure" || step.Files.Items["check.py"] != "print('ok')\n" {
		t.Fatalf("files %+v", step.Files)
	}
	// a runtime without additions runs its image alone
	catalog, req = additionsCatalog(t, nil)
	raw, pin, err = Prepare(catalog, digest(catalog), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if step, err := Inspect(raw, pin); err != nil || step.Files != nil {
		t.Fatalf("%+v %v", step, err)
	}
}

// A runtime's files prepare no step when their mount would shadow the step runner's directories or a writable path, or
// when a file is no plain name.
func TestInvalidRuntimeAdditionsPrepareNoStep(t *testing.T) {
	files := func(mount string, items map[string]any) map[string]any {
		return map[string]any{"mountPath": mount, "items": items}
	}
	for name, spec := range map[string]map[string]any{
		"reserved mount":         {"files": files("/work/procedure", map[string]any{"a": "x"})},
		"job directory":          {"files": files("/run/yoink", map[string]any{"a": "x"})},
		"root mount":             {"files": files("/", map[string]any{"a": "x"})},
		"relative mount":         {"files": files("procedure", map[string]any{"a": "x"})},
		"writable path shadowed": {"files": files("/var/cache", map[string]any{"a": "x"})},
		"files in reserved":      {"files": files("/tmp/procedure", map[string]any{"a": "x"})},
		"file name with a slash": {"files": files("/procedure", map[string]any{"a/b": "x"})},
		"dot file name":          {"files": files("/procedure", map[string]any{"..": "x"})},
		"no files":               {"files": files("/procedure", map[string]any{})},
		"files too large":        {"files": files("/procedure", map[string]any{"a": strings.Repeat("x", 200<<10), "b": strings.Repeat("x", 100<<10)})},
	} {
		t.Run(name, func(t *testing.T) {
			catalog, req := additionsCatalog(t, spec)
			if _, _, err := Prepare(catalog, digest(catalog), req, nil); err == nil {
				t.Fatal("prepared a step of an invalid runtime")
			}
		})
	}
}

// A runtime that replaces a point's frozen image brings its own files: the point's frozen steps run the replacing
// image with the replacing runtime's files, so an earlier point's commands keep finding what they run.
func TestAReplacementRuntimeBringsItsAdditions(t *testing.T) {
	catalog, req := additionsCatalog(t, nil)
	frozenDigest := digest([]byte("server"))
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": "ClusterBackupRuntime",
		"metadata": map[string]any{"name": "tools", "uid": "uid-tools", "generation": int64(2)},
		"spec": map[string]any{
			"image":    map[string]any{"digest": digest([]byte("upstream")), "platform": "linux/" + runtime.GOARCH, "sources": []any{map[string]any{"registry": "registry.example.com/upstream"}, map[string]any{"recoveryBundle": true}}},
			"replaces": []any{map[string]any{"digest": frozenDigest, "reason": "upstream image"}},
			"files":    map[string]any{"mountPath": "/procedure", "items": map[string]any{"check.py": "print('ok')\n"}},
		},
	}}
	raw, pin, err := Prepare(catalog, digest(catalog), req, map[ReplacementKey]Replacement{{Kind: "ClusterBackupRuntime", Name: "tools", Digest: frozenDigest}: {Runtime: live, Reason: "upstream image"}})
	if err != nil {
		t.Fatal(err)
	}
	step, err := Inspect(raw, pin)
	if err != nil {
		t.Fatal(err)
	}
	if step.RuntimeDigest != digest([]byte("upstream")) || step.Files == nil || step.Files.Items["check.py"] == "" {
		t.Fatalf("%+v", step)
	}
}

// A step runs only when the files its runtime declares are mounted as frozen.
func TestAStepChecksItsFiles(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("procedure steps run on Linux")
	}
	point, work := t.TempDir(), t.TempDir()
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mounted := t.TempDir()
	if err := os.WriteFile(filepath.Join(mounted, "check.py"), []byte("print('ok')\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	plan := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("runtime")), Phase: "verify", Timeout: "10s",
		Argv: []string{tool, "-test.run=^TestFixtureTool$", "--", "output", "ok"}, Env: map[string]string{"YOINK_FIXTURE": "yes"},
		Files: &Files{MountPath: mounted, Items: map[string]string{"check.py": "print('ok')\n"}}}
	if err := runStep(t.Context(), plan, digest([]byte("step")), points(t, point), work, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	plan.Files.Items["check.py"] = "print('changed')\n"
	if err := runStep(t.Context(), plan, digest([]byte("step")), points(t, point), work, t.TempDir()); err == nil || !strings.Contains(err.Error(), "check.py") {
		t.Fatalf("ran with a file that differs from the frozen runtime's: %v", err)
	}
	plan.Files.Items = map[string]string{"check.py": "print('ok')\n", "missing.py": ""}
	if err := runStep(t.Context(), plan, digest([]byte("step")), points(t, point), work, t.TempDir()); err == nil {
		t.Fatal("ran without a declared file")
	}
}

// A runtime whose upstream image keeps its program to its own user (such as one whose home is that user's alone) names
// that user: every step that runs the runtime carries it in its document; root, or no user, is refused or the
// platform's.
func TestARuntimesUserReachesItsSteps(t *testing.T) {
	catalog, req := additionsCatalog(t, map[string]any{"user": 1000})
	raw, pin, err := Prepare(catalog, digest(catalog), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	step, err := Inspect(raw, pin)
	if err != nil || step.User != 1000 {
		t.Fatalf("user %d %v", step.User, err)
	}
	catalog, req = additionsCatalog(t, nil)
	raw, pin, err = Prepare(catalog, digest(catalog), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if step, err := Inspect(raw, pin); err != nil || step.User != 0 {
		t.Fatalf("a runtime without a user: %d %v", step.User, err)
	}
	for _, bad := range []any{0, -1, 1 << 31} {
		catalog, req = additionsCatalog(t, map[string]any{"user": bad})
		if _, _, err := Prepare(catalog, digest(catalog), req, nil); err == nil {
			t.Fatalf("user %v prepared", bad)
		}
	}
}

// A runtime whose upstream image's program carries file capabilities (such as kube-apiserver's
// cap_net_bind_service) names them: a container that drops every capability cannot execute such a program. Only
// NET_BIND_SERVICE may be named, the one capability a restricted Pod may add.
func TestARuntimesCapabilitiesReachItsSteps(t *testing.T) {
	catalog, req := additionsCatalog(t, map[string]any{"capabilities": []any{"NET_BIND_SERVICE"}})
	raw, pin, err := Prepare(catalog, digest(catalog), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	step, err := Inspect(raw, pin)
	if err != nil || len(step.Capabilities) != 1 || step.Capabilities[0] != "NET_BIND_SERVICE" {
		t.Fatalf("capabilities %v %v", step.Capabilities, err)
	}
	catalog, req = additionsCatalog(t, nil)
	raw, pin, err = Prepare(catalog, digest(catalog), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if step, err := Inspect(raw, pin); err != nil || len(step.Capabilities) != 0 {
		t.Fatalf("a runtime without capabilities: %v %v", step.Capabilities, err)
	}
	for _, bad := range [][]any{{"SYS_ADMIN"}, {"NET_BIND_SERVICE", "NET_BIND_SERVICE"}, {"ALL"}} {
		catalog, req = additionsCatalog(t, map[string]any{"capabilities": bad})
		if _, _, err := Prepare(catalog, digest(catalog), req, nil); err == nil {
			t.Fatalf("capabilities %v prepared", bad)
		}
	}
}
