package dispatch

import (
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The dispatcher releases a step whose procedure declares its resources only when the Job's step container runs with
// exactly those bounds: a Job prepared with other sizes than the frozen catalog's is no approved step.
func TestTheDispatcherHoldsTheStepContainerToItsDeclaredResources(t *testing.T) {
	pin := "sha256:" + strings.Repeat("a", 64)
	image := "registry.example/tool@" + pin
	suspended, token, deadline := true, false, int64(60)
	job := batch.Job{TypeMeta: metav1.TypeMeta{Kind: "Job", APIVersion: "batch/v1"}, ObjectMeta: metav1.ObjectMeta{Namespace: "execution", Name: "test", UID: "original"}}
	job.Spec.Suspend, job.Spec.ActiveDeadlineSeconds = &suspended, &deadline
	declared := &api.Resources{Requests: map[string]string{"cpu": "100m", "memory": "256Mi"}, Limits: map[string]string{"cpu": "1", "memory": "768Mi"}}
	bounds := core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("100m"), core.ResourceMemory: resource.MustParse("256Mi")},
		Limits:   core.ResourceList{core.ResourceCPU: resource.MustParse("1"), core.ResourceMemory: resource.MustParse("768Mi")},
	}
	job.Spec.Template.Spec = core.PodSpec{
		ServiceAccountName: "attempt", AutomountServiceAccountToken: &token, RestartPolicy: core.RestartPolicyNever,
		InitContainers: []core.Container{{Image: image, Command: []string{"/yoink"}, Args: []string{"procedure-claim", "--journal", "journal", "--ticket", "ticket", "--digest", pin}}},
		Containers:     []core.Container{{Image: image, Command: []string{"/worker", "procedure-step", "--digest", pin}, Resources: bounds}},
	}
	a := Approval{Version: 1, Cluster: "cluster", SubjectUID: "subject", Job: job, StepDigest: pin, Journal: "journal", Ticket: "ticket", ExpiresAt: time.Now().Add(time.Minute)}
	step := procedure.Step{Version: 2, RuntimeDigest: pin, DataSetName: "orders", DataSetNamespace: "shop", DataSetUID: "ds", DataSetGeneration: 7, Resources: declared}
	if err := a.Validate(step); err != nil {
		t.Fatalf("refused the declared sizes: %v", err)
	}
	larger := a
	larger.Job = *job.DeepCopy()
	larger.Job.Spec.Template.Spec.Containers[0].Resources.Limits[core.ResourceMemory] = resource.MustParse("4Gi")
	if larger.Validate(step) == nil {
		t.Fatal("released a step container larger than its declaration")
	}
	unbounded := a
	unbounded.Job = *job.DeepCopy()
	unbounded.Job.Spec.Template.Spec.Containers[0].Resources = core.ResourceRequirements{}
	if unbounded.Validate(step) == nil {
		t.Fatal("released a step container without its declared bounds")
	}
}
