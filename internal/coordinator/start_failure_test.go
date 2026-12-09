package coordinator

import (
	"errors"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// runcRefusal is what the kubelet leaves in a container's termination message when the runtime could not start it.
const runcRefusal = `failed to create containerd task: failed to create shim task: OCI runtime create failed: runc create failed: ` +
	`unable to start container process: error during container init: error mounting "/var/lib/kubelet/pods/x/volume-subpaths/run/fetch/2" ` +
	`to rootfs at "/out/fetch": create mountpoint for /out/fetch mount: Not a directory`

func startFailure(container string) []core.Pod {
	return []core.Pod{{Status: core.PodStatus{ContainerStatuses: []core.ContainerStatus{{
		Name:  container,
		State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "StartError", ExitCode: 128, Message: runcRefusal}},
	}}}}}
}

func TestAContainerThatCouldNotStartIsReportedAsSuch(t *testing.T) {
	_, err := reportOf(startFailure("seal"), "seal")
	if err == nil {
		t.Fatal("a container that never started left no report, but reportOf returned none of an error")
	}
	if strings.Contains(err.Error(), "invalid character") || !strings.Contains(err.Error(), "seal container did not start") ||
		!strings.Contains(err.Error(), "create mountpoint for /out/fetch mount: Not a directory") {
		t.Fatalf("the error must say the container did not start and quote the runtime: %v", err)
	}
}

func TestATerminationMessageThatIsNoReportIsNamedSo(t *testing.T) {
	pods := []core.Pod{{Status: core.PodStatus{ContainerStatuses: []core.ContainerStatus{{
		Name:  "step",
		State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Error", ExitCode: 2, Message: "panic: out of range"}},
	}}}}}
	_, err := reportOf(pods, "step")
	if err == nil || strings.Contains(err.Error(), "invalid character") || !strings.Contains(err.Error(), "panic: out of range") {
		t.Fatalf("the error must quote the message that is no report, not the JSON decoder: %v", err)
	}
}

func TestADrillWhoseFetchCouldNotStartFailsWithTheRuntimesReason(t *testing.T) {
	d := newDrill(t)
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	ns, fetch := "shop", shortName(string(d.restore.GetUID()), "fetch")
	j, err := d.e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := startFailure("fetch")[0]
	pod.ObjectMeta = metav1.ObjectMeta{Namespace: ns, Name: fetch + "-pod", Labels: podLabels(j)}
	if _, err := d.e.kube.CoreV1().Pods(ns).Create(t.Context(), &pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue, Reason: "BackoffLimitExceeded"}}
	if _, err := d.e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	for _, s := range d.status().Steps {
		if s.Name == "fetch" {
			if !strings.Contains(s.Message, "fetch container did not start") || !strings.Contains(s.Message, "Not a directory") {
				t.Fatalf("fetch step message %q does not say the container did not start and why", s.Message)
			}
			return
		}
	}
	t.Fatal("the restore test has no fetch step")
}

func TestAFailedJobReportsWhyItsContainerLeftNoReport(t *testing.T) {
	_, err := reportOf(startFailure("seal"), "seal")
	if got := failureOf(api.StepReport{}, err, "the seal Job failed"); !strings.Contains(got, "seal container did not start") {
		t.Fatalf("a seal that never started must say so, not %q", got)
	}
	if got := failureOf(api.StepReport{Error: "the store refused"}, err, "the seal Job failed"); got != "the store refused" {
		t.Fatalf("a report's own error comes first, not %q", got)
	}
	if got := failureOf(api.StepReport{}, errors.New("seal container left no report"), "the seal Job failed"); got != "the seal Job failed" {
		t.Fatalf("without a readable termination message the fallback stays, not %q", got)
	}
}
