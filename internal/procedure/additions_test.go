package procedure

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

func pythonTool() map[string]any {
	return map[string]any{
		"name":      "python",
		"image":     map[string]any{"digest": digest([]byte("python")), "platform": "linux/" + runtime.GOARCH, "sources": []any{map[string]any{"registry": "registry.example.com/python"}, map[string]any{"recoveryBundle": true}}},
		"from":      "/usr/local",
		"mountPath": "/opt/python",
	}
}

// A runtime adds directories of other images (tools), files declared inline and the PATH its steps' commands are found
// on to its image: every step that runs the runtime carries them in its digest-pinned document.
func TestARuntimesToolsFilesAndPathReachItsSteps(t *testing.T) {
	catalog, req := additionsCatalog(t, map[string]any{
		"tools": []any{pythonTool()},
		"files": map[string]any{"mountPath": "/procedure", "items": map[string]any{"check.py": "print('ok')\n"}},
		"path":  []string{"/opt/python/bin", "/usr/bin", "/bin"},
	})
	raw, pin, err := Prepare(catalog, digest(catalog), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	step, err := Inspect(raw, pin)
	if err != nil {
		t.Fatal(err)
	}
	want := []Tool{{Name: "python", Digest: digest([]byte("python")), Image: "registry.example.com/python@" + digest([]byte("python")), From: "/usr/local", MountPath: "/opt/python"}}
	if !slices.Equal(step.Tools, want) {
		t.Fatalf("tools %+v", step.Tools)
	}
	if step.Files == nil || step.Files.MountPath != "/procedure" || step.Files.Items["check.py"] != "print('ok')\n" {
		t.Fatalf("files %+v", step.Files)
	}
	if !slices.Equal(step.Path, []string{"/opt/python/bin", "/usr/bin", "/bin"}) {
		t.Fatalf("path %v", step.Path)
	}
	// a runtime without additions runs its image alone
	catalog, req = additionsCatalog(t, nil)
	raw, pin, err = Prepare(catalog, digest(catalog), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if step, err := Inspect(raw, pin); err != nil || step.Tools != nil || step.Files != nil || step.Path != nil {
		t.Fatalf("%+v %v", step, err)
	}
}

// A runtime's additions prepare no step when a mount would shadow the step runner's directories, another mount or a
// writable path, when a tool's image is not pinned for the step's platform or names no registry, or when a file or a
// PATH entry is no plain name or absolute directory.
func TestInvalidRuntimeAdditionsPrepareNoStep(t *testing.T) {
	tool := func(change func(map[string]any)) map[string]any {
		t := pythonTool()
		change(t)
		return t
	}
	files := func(mount string, items map[string]any) map[string]any {
		return map[string]any{"mountPath": mount, "items": items}
	}
	for name, spec := range map[string]map[string]any{
		"reserved mount": {"tools": []any{tool(func(t map[string]any) { t["mountPath"] = "/work/python" })}},
		"job directory":  {"tools": []any{tool(func(t map[string]any) { t["mountPath"] = "/run/yoink" })}},
		"root mount":     {"tools": []any{tool(func(t map[string]any) { t["mountPath"] = "/" })}},
		"relative mount": {"tools": []any{tool(func(t map[string]any) { t["mountPath"] = "opt/python" })}},
		"unclean from":   {"tools": []any{tool(func(t map[string]any) { t["from"] = "/usr/../usr/local" })}},
		"whole image":    {"tools": []any{tool(func(t map[string]any) { t["from"] = "/" })}},
		"duplicate name": {"tools": []any{pythonTool(), tool(func(t map[string]any) { t["mountPath"] = "/opt/other" })}},
		"nested mounts":  {"tools": []any{pythonTool(), tool(func(t map[string]any) { t["name"] = "other"; t["mountPath"] = "/opt/python/lib" })}},
		"invalid name":   {"tools": []any{tool(func(t map[string]any) { t["name"] = "Py thon" })}},
		"unpinned image": {"tools": []any{tool(func(t map[string]any) { t["image"].(map[string]any)["digest"] = "latest" })}},
		"other platform": {"tools": []any{tool(func(t map[string]any) { t["image"].(map[string]any)["platform"] = "linux/other" })}},
		"no registry": {"tools": []any{tool(func(t map[string]any) {
			t["image"].(map[string]any)["sources"] = []any{map[string]any{"recoveryBundle": true}}
		})}},
		"writable path shadowed":  {"tools": []any{tool(func(t map[string]any) { t["mountPath"] = "/var/cache" })}},
		"files over a tool":       {"tools": []any{pythonTool()}, "files": files("/opt/python", map[string]any{"a": "x"})},
		"files in reserved":       {"files": files("/tmp/procedure", map[string]any{"a": "x"})},
		"file name with a slash":  {"files": files("/procedure", map[string]any{"a/b": "x"})},
		"dot file name":           {"files": files("/procedure", map[string]any{"..": "x"})},
		"no files":                {"files": files("/procedure", map[string]any{})},
		"files too large":         {"files": files("/procedure", map[string]any{"a": strings.Repeat("x", 200<<10), "b": strings.Repeat("x", 100<<10)})},
		"relative PATH entry":     {"path": []string{"bin"}},
		"PATH entry with a colon": {"path": []string{"/usr/bin:/bin"}},
	} {
		t.Run(name, func(t *testing.T) {
			catalog, req := additionsCatalog(t, spec)
			if _, _, err := Prepare(catalog, digest(catalog), req, nil); err == nil {
				t.Fatal("prepared a step of an invalid runtime")
			}
		})
	}
}

// A runtime that replaces a point's frozen image brings its own additions: the point's frozen steps run the replacing
// image with the replacing runtime's tools, files and PATH, so an earlier point's commands keep finding what they run.
func TestAReplacementRuntimeBringsItsAdditions(t *testing.T) {
	catalog, req := additionsCatalog(t, nil)
	frozenDigest := digest([]byte("server"))
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": "ClusterBackupRuntime",
		"metadata": map[string]any{"name": "tools", "uid": "uid-tools", "generation": int64(2)},
		"spec": map[string]any{
			"image":    map[string]any{"digest": digest([]byte("upstream")), "platform": "linux/" + runtime.GOARCH, "sources": []any{map[string]any{"registry": "registry.example.com/upstream"}, map[string]any{"recoveryBundle": true}}},
			"replaces": []any{map[string]any{"digest": frozenDigest, "reason": "upstream image"}},
			"tools":    []any{pythonTool()},
			"files":    map[string]any{"mountPath": "/procedure", "items": map[string]any{"check.py": "print('ok')\n"}},
			"path":     []any{"/opt/python/bin", "/usr/bin"},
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
	if step.RuntimeDigest != digest([]byte("upstream")) || len(step.Tools) != 1 || step.Files == nil || step.Files.Items["check.py"] == "" || len(step.Path) != 2 {
		t.Fatalf("%+v", step)
	}
}

// A step runs only when the files its runtime declares are mounted as frozen, and finds its command on the runtime's
// PATH, which is also the command's own.
func TestAStepChecksItsFilesAndUsesTheRuntimesPath(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("procedure steps run on Linux")
	}
	point, work := t.TempDir(), t.TempDir()
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(tool, filepath.Join(bin, "fixture-tool")); err != nil {
		t.Fatal(err)
	}
	mounted := t.TempDir()
	if err := os.WriteFile(filepath.Join(mounted, "check.py"), []byte("print('ok')\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	plan := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("runtime")), Phase: "verify", Timeout: "10s",
		Argv: []string{"fixture-tool", "-test.run=^TestFixtureTool$", "--", "path"}, Env: map[string]string{"YOINK_FIXTURE": "yes", "YOINK_WANT_PATH": bin + ":/usr/bin"},
		Files: &Files{MountPath: mounted, Items: map[string]string{"check.py": "print('ok')\n"}}, Path: []string{bin, "/usr/bin"}}
	t.Setenv("PATH", "/nonexistent")
	if err := runStep(t.Context(), plan, digest([]byte("step")), point, work, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	plan.Files.Items["check.py"] = "print('changed')\n"
	if err := runStep(t.Context(), plan, digest([]byte("step")), point, work, t.TempDir()); err == nil || !strings.Contains(err.Error(), "check.py") {
		t.Fatalf("ran with a file that differs from the frozen runtime's: %v", err)
	}
	plan.Files.Items = map[string]string{"check.py": "print('ok')\n", "missing.py": ""}
	if err := runStep(t.Context(), plan, digest([]byte("step")), point, work, t.TempDir()); err == nil {
		t.Fatal("ran without a declared file")
	}
}
