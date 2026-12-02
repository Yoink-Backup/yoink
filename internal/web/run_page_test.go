package web

import (
	"testing"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

func TestRunPageListsPodsOncePerGroupedJobPerRequest(t *testing.T) {
	run := statusview.Run{Namespace: "demo", UID: "run", Engine: statusview.EngineProcedure, DataSet: "orders",
		Steps: []statusview.RunStep{{Key: "restore"}, {Key: "verify"}}}
	controller := true
	job := &batch.Job{ObjectMeta: meta.ObjectMeta{Name: "attempt", Namespace: run.Namespace, UID: "job",
		Labels: map[string]string{labelRun: run.UID}, OwnerReferences: []meta.OwnerReference{{UID: "run", Controller: &controller}}}}
	job.Spec.Template.Spec.InitContainers = []core.Container{
		{Name: "restore", Args: []string{"procedure-step"}},
		{Name: "verify", Args: []string{"procedure-step"}},
	}
	client := fake.NewClientset(job)
	dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
	for request := 1; request <= 2; request++ {
		if request == 2 {
			pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "attempt-pod", Namespace: run.Namespace,
				Labels:          map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID)},
				OwnerReferences: []meta.OwnerReference{{UID: job.UID, Controller: &controller}}}, Spec: job.Spec.Template.Spec}
			pod.Spec.Containers = []core.Container{{Name: "finish"}}
			if _, err := client.CoreV1().Pods(run.Namespace).Create(t.Context(), pod, meta.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		page := runPage{Run: runView{Run: run}}
		page.complete(t.Context(), client, dyn, nil)
		for _, step := range page.Phases[0].Steps {
			if request == 1 && !step.PodsGone {
				t.Fatalf("step %s missed the Job's empty Pod list", step.Key)
			}
			if request == 2 && (step.LogPod != "attempt-pod" || step.LogContainer != step.Key) {
				t.Fatalf("step %s read logs from %s/%s", step.Key, step.LogPod, step.LogContainer)
			}
		}
		lists := 0
		for _, a := range client.Actions() {
			if a.Matches("list", "pods") {
				lists++
			}
		}
		if lists != request {
			t.Fatalf("after %d requests: listed Pods %d times", request, lists)
		}
	}
}
