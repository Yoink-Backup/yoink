package v1alpha2

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// crdDir is where controller-gen writes the CRDs, which the chart ships unchanged.
const crdDir = "../../../deploy/charts/yoink/files/crds"

// TestTheGeneratedFilesAreCurrent: the CRDs and the deep copies are what controller-gen makes of the types now, so
// nobody edits a generated file by hand and no change to a type ships without its CRD. Run
// `go generate ./internal/api/v1alpha2` after changing a type.
func TestTheGeneratedFilesAreCurrent(t *testing.T) {
	out := t.TempDir()
	cmd := exec.Command("go", "tool", "controller-gen", "object", "paths=.", "output:object:dir="+out,
		"crd:crdVersions=v1", "output:crd:dir="+filepath.Join(out, "crds"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("controller-gen: %v: %s", err, stderr.String())
	}
	same(t, filepath.Join(out, "zz_generated.deepcopy.go"), "zz_generated.deepcopy.go")
	want, _ := filepath.Glob(filepath.Join(out, "crds", "*.yaml"))
	got, _ := filepath.Glob(filepath.Join(crdDir, "*.yaml"))
	if len(want) == 0 || len(want) != len(got) {
		t.Fatalf("controller-gen makes %d CRDs, %s holds %d: run go generate ./internal/api/v1alpha2", len(want), crdDir, len(got))
	}
	for _, w := range want {
		same(t, w, filepath.Join(crdDir, filepath.Base(w)))
	}
}

func same(t *testing.T, generated, committed string) {
	t.Helper()
	a, err := os.ReadFile(generated)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(committed)
	if err != nil || !bytes.Equal(a, b) {
		t.Errorf("%s is not what controller-gen makes of the types: run go generate ./internal/api/v1alpha2", committed)
	}
}

// TestTheResourcesReferenceIsCurrent: the pages of docs/resources and their index docs/resources.md are what
// cmd/crd-docs makes of the CRDs now, so the reference of every kind is its schema's and nobody writes one by hand. Run
// `go generate ./internal/api/v1alpha2` after changing a type.
func TestTheResourcesReferenceIsCurrent(t *testing.T) {
	const docs = "../../../docs"
	out := t.TempDir()
	cmd := exec.Command("go", "run", "../../../cmd/crd-docs", "--crds", crdDir, "--output", filepath.Join(out, "resources"),
		"--index", filepath.Join(out, "resources.md"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("crd-docs: %v: %s", err, stderr.String())
	}
	sameDocs(t, filepath.Join(out, "resources.md"), filepath.Join(docs, "resources.md"))
	want, _ := filepath.Glob(filepath.Join(out, "resources", "*.md"))
	got, _ := filepath.Glob(filepath.Join(docs, "resources", "*.md"))
	if len(want) == 0 || len(want) != len(got) {
		t.Fatalf("crd-docs makes %d pages, docs/resources holds %d: run go generate ./internal/api/v1alpha2", len(want), len(got))
	}
	for _, w := range want {
		sameDocs(t, w, filepath.Join(docs, "resources", filepath.Base(w)))
	}
}

func sameDocs(t *testing.T, generated, committed string) {
	t.Helper()
	a, err := os.ReadFile(generated)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(committed)
	if err != nil || !bytes.Equal(a, b) {
		t.Errorf("%s is not what crd-docs makes of the CRDs: run go generate ./internal/api/v1alpha2", committed)
	}
}

// TestARunsRequestDoesNotChange: the rule on a Backup's and a Restore's spec that keeps its request once it is made
// names every field of the spec but stop, so a field added to the spec is not left open to change.
func TestARunsRequestDoesNotChange(t *testing.T) {
	unchanged := regexp.MustCompile(`has\(self\.([A-Za-z]+)\) \? has\(oldSelf\.`)
	for _, plural := range []string{"backups", "restores"} {
		raw, err := os.ReadFile(filepath.Join(crdDir, "backup.yoink-backup.org_"+plural+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var crd struct {
			Spec struct {
				Versions []struct {
					Schema struct {
						OpenAPIV3Schema struct {
							Properties map[string]struct {
								Properties  map[string]any `json:"properties"`
								Validations []struct {
									Rule string `json:"rule"`
								} `json:"x-kubernetes-validations"`
							} `json:"properties"`
						} `json:"openAPIV3Schema"`
					} `json:"schema"`
				} `json:"versions"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		for _, v := range crd.Spec.Versions {
			spec := v.Schema.OpenAPIV3Schema.Properties["spec"]
			var fields, kept []string
			for f := range spec.Properties {
				if f != "stop" {
					fields = append(fields, f)
				}
			}
			for _, r := range spec.Validations {
				if strings.Contains(r.Rule, "oldSelf.stop") {
					for _, m := range unchanged.FindAllStringSubmatch(r.Rule, -1) {
						kept = append(kept, m[1])
					}
				}
			}
			slices.Sort(fields)
			slices.Sort(kept)
			if !slices.Equal(fields, kept) {
				t.Errorf("%s: the request's rule keeps %v, the spec has %v", plural, kept, fields)
			}
		}
	}
}
