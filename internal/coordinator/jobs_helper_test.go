package coordinator

import (
	"encoding/json"
	"testing"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// finishJob ends a Job with a Pod whose container left report as its termination message.
func finishJob(t *testing.T, e *env, ns, name, container string, report map[string]any, failed bool) {
	t.Helper()
	j, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(report)
	if _, err := e.kube.CoreV1().Pods(ns).Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(j, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	condition := batch.JobComplete
	if failed {
		condition = batch.JobFailed
	}
	j.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}
