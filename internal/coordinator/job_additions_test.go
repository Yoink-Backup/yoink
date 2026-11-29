package coordinator

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/dispatch"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var toolDigest = "sha256:" + strings.Repeat("e", 64)

func additionsJob() StepJob {
	s := stepJob()
	s.Tools = []procedure.Tool{{Name: "python", Digest: toolDigest, Image: "registry.example/python@" + toolDigest, From: "/usr/local", MountPath: "/opt/python"}}
	s.Files = &procedure.Files{MountPath: "/procedure", Items: map[string]string{"check.py": "print('ok')\n"}}
	return s
}

// A runtime's tools are copied out of their own images by the platform's program before the step starts, each into an
// empty directory the step's container mounts read-only; its files come from the step's plan, read-only too. The
// dispatcher releases that Job only with the tools' images the frozen step names.
func TestAStepJobRunsItsRuntimesToolsAndFiles(t *testing.T) {
	job, err := additionsJob().Build()
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	if len(spec.InitContainers) != 3 {
		t.Fatalf("init containers %d", len(spec.InitContainers))
	}
	tool := spec.InitContainers[2]
	if tool.Name != "tool-python" || tool.Image != "registry.example/python@"+toolDigest ||
		!slices.Equal(tool.Command, []string{"/tools/yoink"}) || !slices.Equal(tool.Args, []string{"copy-tool", "/usr/local", api.JobDir + "/tool"}) ||
		tool.SecurityContext == nil || !*tool.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatalf("tool container %+v", tool)
	}
	volumes := map[string]core.Volume{}
	for _, v := range spec.Volumes {
		volumes[v.Name] = v
	}
	mounts := func(c core.Container) map[string]core.VolumeMount {
		out := map[string]core.VolumeMount{}
		for _, m := range c.VolumeMounts {
			out[m.MountPath] = m
		}
		return out
	}
	toolMounts := mounts(tool)
	if m := toolMounts["/tools"]; m.Name != "tools" || !m.ReadOnly {
		t.Fatalf("the tool container's program: %+v", m)
	}
	copied := toolMounts[api.JobDir+"/tool"]
	if copied.ReadOnly || volumes[copied.Name].EmptyDir == nil {
		t.Fatalf("the tool's copy: %+v", copied)
	}
	step := mounts(spec.Containers[0])
	if m := step["/opt/python"]; m.Name != copied.Name || !m.ReadOnly {
		t.Fatalf("the step's tool mount: %+v", m)
	}
	files := step["/procedure"]
	cm := volumes[files.Name].ConfigMap
	if !files.ReadOnly || cm == nil || cm.Name != "orders-run-c1" || len(cm.Items) != 1 || cm.Items[0] != (core.KeyToPath{Key: "file.check.py", Path: "check.py"}) {
		t.Fatalf("the step's files: %+v %+v", files, volumes[files.Name])
	}
	job.UID = "job-uid"
	approval := func(job core.PodSpec) dispatch.Approval {
		j := *job.DeepCopy()
		built, _ := additionsJob().Build()
		built.UID = "job-uid"
		built.Spec.Template.Spec = j
		return dispatch.Approval{Version: 1, Cluster: "east", SubjectUID: "subject-uid", Job: *built, StepDigest: stepDigest, Journal: "yoink-journal", Ticket: "orders-run-c1", ExpiresAt: time.Now().Add(time.Minute)}
	}
	frozen := procedure.Step{Version: 2, Phase: "verify", RuntimeDigest: runtimeDigest, Tools: additionsJob().Tools}
	a := approval(spec)
	a.Identity = &enrollment.Identity{}
	if err := a.Validate(frozen); err != nil {
		t.Fatalf("dispatcher refuses the built Job: %v", err)
	}
	other := spec.DeepCopy()
	other.InitContainers[2].Image = "registry.example/python@sha256:" + strings.Repeat("f", 64)
	a = approval(*other)
	a.Identity = &enrollment.Identity{}
	if err := a.Validate(frozen); err == nil {
		t.Fatal("dispatcher released a tool image the frozen step does not name")
	}
	missing := spec.DeepCopy()
	missing.InitContainers = missing.InitContainers[:2]
	a = approval(*missing)
	a.Identity = &enrollment.Identity{}
	if err := a.Validate(frozen); err == nil {
		t.Fatal("dispatcher released a Job without the frozen step's tool")
	}
}

// The plan of a step whose runtime declares files carries them beside the step document, each under its own key.
func TestAStepPlanCarriesItsRuntimesFiles(t *testing.T) {
	data := planData([]byte(`{}`), &procedure.Files{MountPath: "/procedure", Items: map[string]string{"check.py": "x"}})
	if len(data) != 2 || data[planFile] != "{}" || data["file.check.py"] != "x" {
		t.Fatalf("%v", data)
	}
}

// A recovery service runs its runtime's image with the image's own entrypoint: a runtime that adds tools, files or a
// PATH, which only procedure steps take, starts no service rather than one without them.
func TestARecoveryServiceRefusesARuntimeWithAdditions(t *testing.T) {
	rt := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": "ClusterBackupRuntime", "metadata": map[string]any{"name": "server"},
		"spec": map[string]any{"image": map[string]any{"digest": runtimeDigest, "sources": []any{map[string]any{"registry": "registry.example/pg"}}}},
	}}
	var svc ServiceSpec
	svc.RuntimeRef.Kind, svc.RuntimeRef.Name = "ClusterBackupRuntime", "server"
	c := enrollment.CaptureCatalog{Runtimes: []*unstructured.Unstructured{rt}}
	if image, err := (&Runner{Platform: dynfakeWith(t)}).serviceImage(t.Context(), c, "shop", "ClusterRecoveryService", svc); err != nil || image != "registry.example/pg@"+runtimeDigest {
		t.Fatalf("%q %v", image, err)
	}
	for _, field := range []string{"tools", "files", "path"} {
		with := rt.DeepCopy()
		with.Object["spec"].(map[string]any)[field] = []any{"x"}
		c := enrollment.CaptureCatalog{Runtimes: []*unstructured.Unstructured{with}}
		if _, err := (&Runner{Platform: dynfakeWith(t)}).serviceImage(t.Context(), c, "shop", "ClusterRecoveryService", svc); err == nil {
			t.Errorf("a service runs a runtime with %s", field)
		}
	}
}
