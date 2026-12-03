package contentdigest

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const platform = "registry.example/yoink@sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"

// fixture reads testdata/fixture.yaml: a procedure and the runtimes it references, as a deployment renders them.
func fixture(t *testing.T) (Object, []Object) {
	t.Helper()
	raw, err := os.ReadFile("testdata/fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var proc Object
	var runtimes []Object
	for _, doc := range strings.Split(string(raw), "---\n") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatal(err)
		}
		if m == nil {
			continue
		}
		meta, _ := m["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		spec, _ := m["spec"].(map[string]any)
		o := Object{Kind: m["kind"].(string), Name: name, Spec: spec}
		if strings.HasSuffix(o.Kind, "Procedure") {
			proc = o
		} else {
			runtimes = append(runtimes, o)
		}
	}
	return proc, runtimes
}

// Golden is the digest of testdata/fixture.yaml with the platform image above. A deployment that computes the digest
// on its own (a chart's annotation) proves it agrees on this fixture; changing the definition changes it. An
// independent implementation (Python's json.dumps with sort_keys, compact separators, ensure_ascii=False and <, >, &
// escaped as \u003c, \u003e, \u0026) gives the same value.
const golden = "sha256:c57cef0becab7aa1850639f5fe2bbec4d23f264549c9051fd083b887e9341b82"

func TestGolden(t *testing.T) {
	proc, runtimes := fixture(t)
	got, err := Of(proc, runtimes, platform)
	if err != nil {
		t.Fatal(err)
	}
	if got != golden {
		t.Fatalf("digest of the fixture: %s, want %s", got, golden)
	}
}

func TestEveryPartCounts(t *testing.T) {
	proc, runtimes := fixture(t)
	base, err := Of(proc, runtimes, platform)
	if err != nil {
		t.Fatal(err)
	}
	other := "registry.example/yoink@sha256:" + strings.Repeat("2", 64)
	if d, _ := Of(proc, runtimes, other); d == base {
		t.Error("the platform image is not in the digest")
	}
	changed := clone(runtimes)
	changed[0].Spec["files"].(map[string]any)["items"].(map[string]any)["run.sh"] = "exit 1\n"
	if d, _ := Of(proc, changed, platform); d == base {
		t.Error("a runtime's file is not in the digest")
	}
	changed = clone(runtimes)
	changed[0].Spec["image"].(map[string]any)["digest"] = "sha256:" + strings.Repeat("3", 64)
	if d, _ := Of(proc, changed, platform); d == base {
		t.Error("a runtime's image is not in the digest")
	}
	p := proc
	p.Spec = cloneMap(proc.Spec)
	p.Spec["points"] = "External"
	if d, _ := Of(p, runtimes, platform); d == base {
		t.Error("the procedure's spec is not in the digest")
	}
}

func TestStableAndDefaulted(t *testing.T) {
	proc, runtimes := fixture(t)
	base, _ := Of(proc, runtimes, platform)
	// the order runtimes are given in, the registry of the platform image and a reference without a digest's repository
	reversed := []Object{runtimes[1], runtimes[0]}
	if d, _ := Of(proc, reversed, "elsewhere.example/mirror/yoink:main-1@sha256:"+strings.Repeat("1", 64)); d != base {
		t.Error("the digest depends on the runtimes' order or the image's registry")
	}
	// where a cluster pulls a runtime's image from
	mirrored := clone(runtimes)
	mirrored[0].Spec["image"].(map[string]any)["sources"] = []any{map[string]any{"registry": "mirror.example/postgres"}}
	if d, _ := Of(proc, mirrored, platform); d != base {
		t.Error("a runtime image's sources changed the digest")
	}
	// the API server's default of points
	p := proc
	p.Spec = cloneMap(proc.Spec)
	p.Spec["points"] = "Sealed"
	if d, _ := Of(p, runtimes, platform); d != base {
		t.Error("an explicit points: Sealed differs from the default")
	}
	// an unreferenced runtime does not count
	extra := append(clone(runtimes), Object{Kind: "ClusterBackupRuntime", Name: "unused", Spec: map[string]any{"image": map[string]any{"digest": "sha256:" + strings.Repeat("4", 64)}}})
	if d, _ := Of(proc, extra, platform); d != base {
		t.Error("a runtime the procedure does not reference changed the digest")
	}
}

func TestRefusals(t *testing.T) {
	proc, runtimes := fixture(t)
	if _, err := Of(proc, runtimes[:1], platform); err == nil {
		t.Error("a missing runtime was not refused")
	}
	if _, err := Of(proc, runtimes, "registry.example/yoink:latest"); err == nil {
		t.Error("a platform image without a digest was not refused")
	}
}

func TestRuntimeRefs(t *testing.T) {
	proc, _ := fixture(t)
	refs := RuntimeRefs(proc.Spec)
	if len(refs) != 2 || refs[0] != (Ref{Kind: "ClusterBackupRuntime", Name: "fixture-db"}) || refs[1] != (Ref{Kind: "ClusterBackupRuntime", Name: "fixture-tools"}) {
		t.Fatalf("refs: %v", refs)
	}
}

func clone(in []Object) []Object {
	out := make([]Object, len(in))
	for i, o := range in {
		out[i] = Object{Kind: o.Kind, Namespace: o.Namespace, Name: o.Name, Spec: cloneMap(o.Spec)}
	}
	return out
}

func cloneMap(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		if inner, ok := v.(map[string]any); ok {
			v = cloneMap(inner)
		}
		out[k] = v
	}
	return out
}
