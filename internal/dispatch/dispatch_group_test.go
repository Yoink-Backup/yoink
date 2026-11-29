package dispatch

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A Job of several steps runs each in its own init container, in order, after the claim of the group's ticket and the
// install, and ends with the done container; the approval pins every step and the group's digest.
func TestAGroupJobRunsItsStepsInOrder(t *testing.T) {
	first, second := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	runtimeA, runtimeB := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	platform := "registry.example/yoink@" + runtimeA
	suspended, token, deadline := true, false, int64(120)
	job := batch.Job{TypeMeta: metav1.TypeMeta{Kind: "Job", APIVersion: "batch/v1"}, ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "group", UID: "uid"}}
	job.Spec.Suspend, job.Spec.ActiveDeadlineSeconds = &suspended, &deadline
	job.Spec.Template.Spec = core.PodSpec{
		ServiceAccountName: "yoink-step", AutomountServiceAccountToken: &token, RestartPolicy: core.RestartPolicyNever,
		InitContainers: []core.Container{
			{Name: ClaimContainer, Image: platform, Command: []string{"/yoink"}, Args: []string{"procedure-claim", "--journal", "journal", "--ticket", "ticket", "--digest", GroupDigest(first, second)}},
			{Name: InstallContainer, Image: platform, Command: []string{"/yoink"}, Args: []string{"install", "/tools/yoink"}},
			{Name: "capture-1", Image: "registry.example/db@" + runtimeA, Command: []string{"/tools/yoink"}, Args: []string{"procedure-step", "--digest", first}},
			{Name: "capture-2", Image: "registry.example/py@" + runtimeB, Command: []string{"/tools/yoink"}, Args: []string{"procedure-step", "--digest", second}},
		},
		Containers: doneContainers(platform),
	}
	a := Approval{Version: 1, Cluster: "cluster", SubjectUID: "subject", Job: job, Journal: "journal", Ticket: "ticket", ExpiresAt: time.Now().Add(time.Minute),
		Steps: []ApprovedStep{{Container: "capture-1", StepDigest: first}, {Container: "capture-2", StepDigest: second}}, StepDigest: GroupDigest(first, second)}
	steps := []procedure.Step{
		{Version: 2, Phase: "capture", Index: 1, RuntimeDigest: runtimeA, DataSetName: "orders", DataSetNamespace: "shop", DataSetUID: "ds", DataSetGeneration: 7},
		{Version: 2, Phase: "capture", Index: 2, RuntimeDigest: runtimeB, DataSetName: "orders", DataSetNamespace: "shop", DataSetUID: "ds", DataSetGeneration: 7},
	}
	if err := a.Validate(steps); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Approval, []procedure.Step){
		"steps swapped": func(a *Approval, _ []procedure.Step) {
			inits := a.Job.Spec.Template.Spec.InitContainers
			inits[2], inits[3] = inits[3], inits[2]
		},
		"an extra init container": func(a *Approval, _ []procedure.Step) {
			a.Job.Spec.Template.Spec.InitContainers = append(a.Job.Spec.Template.Spec.InitContainers, core.Container{Name: "extra", Image: platform, Command: []string{"/bin/sh"}})
		},
		"a step left out": func(a *Approval, _ []procedure.Step) {
			a.Job.Spec.Template.Spec.InitContainers = a.Job.Spec.Template.Spec.InitContainers[:3]
		},
		"another image": func(a *Approval, _ []procedure.Step) {
			a.Job.Spec.Template.Spec.InitContainers[3].Image = "registry.example/py@" + runtimeA
		},
		"the steps in other phases": func(_ *Approval, s []procedure.Step) { s[1].Phase = "restore" },
		"another data set":          func(_ *Approval, s []procedure.Step) { s[1].DataSetUID = "other" },
		"another grant":             func(_ *Approval, s []procedure.Step) { s[1].Grant.GrantRef = "other" },
		"a claim of one step":       func(a *Approval, _ []procedure.Step) { a.StepDigest = GroupDigest(first) },
		"a done container with a mount": func(a *Approval, _ []procedure.Step) {
			a.Job.Spec.Template.Spec.Containers[0].VolumeMounts = []core.VolumeMount{{Name: "run", MountPath: "/point"}}
		},
		"a step as the main container": func(a *Approval, _ []procedure.Step) {
			a.Job.Spec.Template.Spec.Containers = []core.Container{a.Job.Spec.Template.Spec.InitContainers[3]}
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := a
			changed.Job = *a.Job.DeepCopy()
			changed.Steps = slices.Clone(a.Steps)
			s := slices.Clone(steps)
			change(&changed, s)
			if changed.Validate(s) == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestGroupDigestDependsOnEveryStepAndItsOrder(t *testing.T) {
	a, b := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	if GroupDigest(a, b) == GroupDigest(b, a) || GroupDigest(a) == GroupDigest(a, b) || GroupDigest(a) == a || !digestPattern.MatchString(GroupDigest(a, b)) {
		t.Fatal("the group digest does not pin its steps in order")
	}
}

// A step's credentials stay in its own container: the dispatcher refuses a credential mounted at or below a
// directory another step of the Pod shares (the run volume's /work and /point, /tmp, the program), where a step
// without the binding could read it.
func TestCredentialsNeverLandOnASharedDirectory(t *testing.T) {
	pod := func(at string) core.PodSpec {
		shared := []core.VolumeMount{{Name: "run", MountPath: "/work", SubPath: "work"}, {Name: "tmp", MountPath: "/tmp"}}
		bound := append(slices.Clone(shared), core.VolumeMount{Name: "binding", MountPath: at, ReadOnly: true})
		return core.PodSpec{
			Volumes: []core.Volume{
				{Name: "run", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
				{Name: "tmp", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
				{Name: "binding", VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: "grant"}}},
			},
			InitContainers: []core.Container{
				{Name: "capture-1", Command: []string{"/tools/yoink"}, Args: []string{"procedure-step"}, VolumeMounts: bound},
				{Name: "capture-2", Command: []string{"/tools/yoink"}, Args: []string{"procedure-step"}, VolumeMounts: shared},
			},
		}
	}
	if err := credentialsApart(pod("/bindings/db")); err != nil {
		t.Fatalf("refused a binding in its own directory: %v", err)
	}
	for _, at := range []string{"/work/db", "/tmp", "/tmp/db", "/work"} {
		if credentialsApart(pod(at)) == nil {
			t.Errorf("admitted a credential at %s", at)
		}
	}
}
