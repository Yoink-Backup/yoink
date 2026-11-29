package coordinator

import (
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/dispatch"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func additionsJob() StepJob {
	s := stepJob()
	s.Steps[0].Files = &procedure.Files{MountPath: "/procedure", Items: map[string]string{"check.py": "print('ok')\n"}}
	return s
}

// A runtime's files come from the group's plan, mounted read-only in the step's container, beside no other init
// container than the platform's own.
func TestAStepJobRunsItsRuntimesFiles(t *testing.T) {
	job, err := additionsJob().Build()
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	if len(spec.InitContainers) != 3 {
		t.Fatalf("init containers %d", len(spec.InitContainers))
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
	step := mounts(spec.InitContainers[2])
	files := step["/procedure"]
	cm := volumes[files.Name].ConfigMap
	if !files.ReadOnly || cm == nil || cm.Name != "orders-run-c1" || len(cm.Items) != 1 || cm.Items[0] != (core.KeyToPath{Key: "capture-1.file.check.py", Path: "check.py"}) {
		t.Fatalf("the step's files: %+v %+v", files, volumes[files.Name])
	}
	job.UID = "job-uid"
	approval := func(job core.PodSpec) dispatch.Approval {
		j := *job.DeepCopy()
		built, _ := additionsJob().Build()
		built.UID = "job-uid"
		built.Spec.Template.Spec = j
		return dispatch.Approval{Version: 1, Cluster: "east", SubjectUID: "subject-uid", Job: *built, Steps: []dispatch.ApprovedStep{{Container: "capture-1", StepDigest: stepDigest}}, StepDigest: additionsJob().Digest(), Journal: "yoink-journal", Ticket: "orders-run-c1", ExpiresAt: time.Now().Add(time.Minute)}
	}
	frozen := []procedure.Step{{Version: 2, Phase: "verify", RuntimeDigest: runtimeDigest, Binding: "sourceReader"}}
	a := approval(spec)
	a.Identity = &enrollment.Identity{}
	if err := a.Validate(frozen); err != nil {
		t.Fatalf("dispatcher refuses the built Job: %v", err)
	}
}

// A step's part of its group's plan carries its runtime's files beside its document, each under a key of the step.
func TestAStepPlanCarriesItsRuntimesFiles(t *testing.T) {
	data := planData("verify-1", []byte(`{}`), &procedure.Files{MountPath: "/procedure", Items: map[string]string{"check.py": "x"}})
	if len(data) != 2 || data["verify-1.json"] != "{}" || data["verify-1.file.check.py"] != "x" {
		t.Fatalf("%v", data)
	}
}

// A recovery service runs its runtime's image with the image's own entrypoint: a runtime that adds files, which only
// procedure steps take, starts no service rather than one without them.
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
	for _, field := range []string{"files"} {
		with := rt.DeepCopy()
		with.Object["spec"].(map[string]any)[field] = []any{"x"}
		c := enrollment.CaptureCatalog{Runtimes: []*unstructured.Unstructured{with}}
		if _, err := (&Runner{Platform: dynfakeWith(t)}).serviceImage(t.Context(), c, "shop", "ClusterRecoveryService", svc); err == nil {
			t.Errorf("a service runs a runtime with %s", field)
		}
	}
}
