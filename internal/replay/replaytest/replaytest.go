// Package replaytest builds what the offline program's tests need from a procedure's declarations: declarations as a
// cluster holds them, the catalog a capture freezes, the static step program, a sealed point in a repository, and the
// lab of an end-to-end test (kit.go). The replay's tests (internal/replay), the recipes' (procedures/...) and the
// switchover's end-to-end tests (procedures/switchover/e2e) share it.
package replaytest

import (
	"archive/tar"
	"bytes"
	"context"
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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/chart"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// Live is a declaration as the cluster holds it, with its identity.
func Live(obj *unstructured.Unstructured) *unstructured.Unstructured {
	out := obj.DeepCopy()
	out.SetUID(types.UID("uid-" + strings.ToLower(obj.GetKind()) + "-" + obj.GetName()))
	out.SetGeneration(1)
	return out
}

// LiveDeclarations reads a file of declarations as a cluster holds them, each with its identity.
func LiveDeclarations(t *testing.T, file string) []*unstructured.Unstructured {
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
		out = append(out, Live(&unstructured.Unstructured{Object: obj}))
	}
	return out
}

// PlatformDeclarations are a file's declarations of the platform's API group, as a cluster holds them in namespace ns.
func PlatformDeclarations(t *testing.T, file, ns string) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	for _, o := range LiveDeclarations(t, file) {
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

// Catalog freezes a procedure of the declarations as a capture of the cluster does: the DataSet dataSet in namespace
// ns of the procedure's first subject type, the procedure (changed by edit, when given), its target profile, the
// profile's recovery services and every runtime they name. A procedure of one namespace (BackupProcedure) takes the
// namespace's kinds, a ClusterBackupProcedure the cluster's.
func Catalog(t *testing.T, objs []*unstructured.Unstructured, cluster, ns, dataSet, procedureName string, edit func(*unstructured.Unstructured)) []byte {
	t.Helper()
	prefix := "Cluster"
	if slices.ContainsFunc(objs, func(o *unstructured.Unstructured) bool {
		return o.GetKind() == "BackupProcedure" && o.GetName() == procedureName
	}) {
		prefix = ""
	}
	find := func(kind, name string) *unstructured.Unstructured { return Find(t, objs, prefix+kind, name) }
	proc := find("BackupProcedure", procedureName)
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
	for _, name := range slices.Sorted(maps.Keys(target.Services)) {
		obj := find("RecoveryService", target.Services[name].ImageRef)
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
		"procedureRef": map[string]any{"kind": prefix + "BackupProcedure", "name": procedureName},
	}}}
	ds.SetNamespace(ns)
	ds.SetName(dataSet)
	c := enrollment.CaptureCatalog{Version: 1, Cluster: cluster, SubjectUID: "uid-subject", DataSet: Live(ds), Procedure: proc, Profile: profile, RecoveryServices: services}
	for _, name := range slices.Sorted(maps.Keys(runtimes)) {
		c.Runtimes = append(c.Runtimes, find("BackupRuntime", name))
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// CatalogDeclarations are the objects of a file of chart values' procedureCatalog (chart.Catalog), as a cluster holds
// them (Live).
func CatalogDeclarations(t *testing.T, file string) []*unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	objs, err := chart.Catalog(raw)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	for i, o := range objs {
		objs[i] = Live(o)
	}
	return objs
}

// Worker builds the static Linux program that the replay's steps run, cmd/yoink of the module at root, into dir.
func Worker(t *testing.T, root, dir string) string {
	t.Helper()
	worker := filepath.Join(dir, "yoink")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", worker, "./cmd/yoink")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the step program: %v\n%s", err, out)
	}
	return worker
}

// Upload writes one object of a point under its key in the repository's bucket.
type Upload func(ctx context.Context, key string, body []byte) error

// Seal writes a captured point of ds as a seal does: the tar of the catalog, the evidence and the point's files,
// encrypted to the escrowed key's recipient, with the manifest that vouches for the catalog and records the capture's
// outputs.
func Seal(t *testing.T, ds repository.DataSet, run string, catalog []byte, captured replay.Captured, recipient string, put Upload) {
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
	recipients, err := repository.ParseRecipients([]string{recipient})
	if err != nil {
		t.Fatal(err)
	}
	upload := func(ctx context.Context, name string, body []byte) error {
		key, err := ds.ObjectKey(run, name)
		if err != nil {
			return err
		}
		return put(ctx, key, body)
	}
	payload, err := repository.Write(t.Context(), &b, recipients, upload, 1<<20, repository.PointArchive)
	if err != nil {
		t.Fatal(err)
	}
	m := &repository.Manifest{Kind: repository.KindProcedure, DataSet: ds, Run: run, Tier: "standard", Recipients: []string{recipient},
		Payload: payload, Checks: map[string]string{"catalog": fmt.Sprintf("sha256:%x", sha256.Sum256(catalog)), "files": fmt.Sprint(len(captured.Evidence))}}
	for k, v := range captured.Outputs {
		m.Checks[repository.OutputCheckPrefix+k] = v
	}
	if err := repository.Commit(t.Context(), m, upload); err != nil {
		t.Fatal(err)
	}
}
