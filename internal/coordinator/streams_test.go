package coordinator

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// beside is the run's stream server a Pod must share its node with, by its required Pod affinity.
func beside(spec core.PodSpec) map[string]string {
	if spec.Affinity == nil || spec.Affinity.PodAffinity == nil || len(spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 1 {
		return nil
	}
	term := spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0]
	if term.TopologyKey != core.LabelHostname || term.LabelSelector == nil {
		return nil
	}
	return term.LabelSelector.MatchLabels
}

// mountsAt is where a container mounts the run volume's subdirectory sub, "" for nowhere.
func mountsAt(c core.Container, sub string) string {
	for _, m := range c.VolumeMounts {
		if m.Name == "run" && m.SubPath == sub {
			return m.MountPath
		}
	}
	return ""
}

// A capture whose steps stream their artifacts starts its stream server, a Job of the seal's account, before its first
// step, and every step Pod runs on the server's node, where they meet in the run volume's streams directory. The seal
// removes the server and reads its records.
func TestACaptureStreamsItsArtifactsThroughItsStreamServer(t *testing.T) {
	e := newEnv(t)
	previous := e.image
	e.image = "registry.example/yoink@sha256:" + strings.Repeat("d", 64)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	b := e.get()
	server, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), streamJobName(b), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := server.Spec.Template.Spec
	c := pod.Containers[0]
	args := strings.Join(c.Args, " ")
	if pod.ServiceAccountName != SealAccount || server.Labels[api.Key("step")] != streamStep || server.Labels[api.Key("run")] != string(b.GetUID()) ||
		!strings.HasPrefix(args, "worker stream --data-set orders --backup "+b.GetName()) || !strings.Contains(args, `--compression {"algorithm":"zstd","level":3}`) ||
		mountsAt(c, streamSubPath) != api.StreamDir || mountsAt(c, streamRecordSubPath) != api.StreamRecordDir {
		t.Fatalf("the stream server: %s, %+v", args, c.VolumeMounts)
	}
	if d := *server.Spec.ActiveDeadlineSeconds; d != 3600*3 {
		t.Fatalf("the stream server ends after %ds, not after the deadlines of its two steps and its own", d)
	}
	s := e.status()
	step, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{api.Key("run"): string(b.GetUID()), api.Key("step"): streamStep}
	if got := beside(step.Spec.Template.Spec); !equalLabels(got, want) {
		t.Fatalf("the step Pod runs beside %v, want %v", got, want)
	}
	for _, c := range step.Spec.Template.Spec.InitContainers {
		if strings.HasPrefix(c.Name, "capture-") && mountsAt(c, streamSubPath) != api.StreamDir {
			t.Fatalf("%s mounts %+v", c.Name, c.VolumeMounts)
		}
	}
	// Roll back the leader while the stream server is active.
	e.image = previous
	// the capture ends: the seal removes the server and reads its records
	finish := func(st StepStatus, outputs string) {
		endGroup(t, e, st.Job, map[string]core.ContainerState{fmt.Sprintf("capture-%d", st.Index): reported(t, st.Digest, outputs)}, false)
		for range 3 {
			if err := e.reconcile(); err != nil {
				t.Fatal(err)
			}
		}
	}
	finish(s.Steps[0], `"stdout":{"path":"/point/database.dump","bytes":4711,"digest":"sha256:`+strings.Repeat("f", 64)+`"},"outputs":{"server":"17"}`)
	s = e.status()
	finish(s.Steps[1], `"outputs":{}`)
	if s = e.status(); s.Phase != PhaseCaptured {
		t.Fatalf("the capture did not end: %+v", s)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), streamJobName(b), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the stream server outlives the capture: %v", err)
	}
	seal, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), sealJobName(b), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sc := seal.Spec.Template.Spec.Containers[0]
	if sc.Image != c.Image || sc.Image == previous {
		t.Fatalf("stream used %s but seal after rollback used %s", c.Image, sc.Image)
	}
	if !slices.Contains(sc.Args, "--records") || mountsAt(sc, streamRecordSubPath) != api.StreamRecordDir {
		t.Fatalf("the seal reads no records: %v %+v", sc.Args, sc.VolumeMounts)
	}
}

func equalLabels(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A stream server that fails fails its capture with its reason, since no step after it could stream, and the run's
// Jobs that would run on go with it.
func TestAFailedStreamServerFailsTheCapture(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	b := e.get()
	server, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), streamJobName(b), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(api.StepReport{Error: "the repository refused a chunk", Class: string(failure.StorageQuotaExceeded)})
	if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: server.Name + "-x", Labels: podLabels(server)},
		Status: core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "stream", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
			ExitCode: 1, Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	server.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), server, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if s.Phase != PhaseFailed || s.Reason != string(failure.StorageQuotaExceeded) || !strings.Contains(s.Message, "refused a chunk") {
		t.Fatalf("%+v", s)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), server.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the failed server's Job stays: %v", err)
	}
}

// A restore test's fetch serves the point's artifacts once it fetched: its Job runs the fetch in an init container and
// then the server, the restore and verify steps run on its node, and a server that fails fails the Restore. The
// Restore's end removes the server.
func TestADrillsFetchServesItsArtifactsToItsSteps(t *testing.T) {
	d := newDrill(t)
	pod := d.fetched()
	fetch := shortName(string(d.restore.GetUID()), fetchStep)
	job, err := d.e.kube.BatchV1().Jobs("shop").Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	if len(spec.InitContainers) != 1 || spec.InitContainers[0].Name != "fetch" || len(spec.Containers) != 1 || spec.Containers[0].Name != "serve" ||
		!strings.HasPrefix(strings.Join(spec.Containers[0].Args, " "), "worker serve --data-set orders") || mountsAt(spec.Containers[0], streamSubPath) != api.StreamDir {
		t.Fatalf("the fetch Job: %+v", spec)
	}
	// it serves while every step of the Restore may run, each within the step deadline
	if d := *job.Spec.ActiveDeadlineSeconds; d <= 3600*2 {
		t.Fatalf("the fetch's server ends after %ds", d)
	}
	serviceUp(t, pod)
	d.update(pod)
	for range 2 {
		if err := d.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	step, err := d.e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(string(d.restore.GetUID()), "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{api.Key("run"): string(d.restore.GetUID()), api.Key("step"): fetchStep}
	if got := beside(step.Spec.Template.Spec); !equalLabels(got, want) {
		t.Fatalf("the restore step runs beside %v, want %v", got, want)
	}
	// the server fails while the steps run
	raw, _ := json.Marshal(api.StepReport{Error: "the broker refused the point's read", Class: string(failure.PlatformError)})
	if _, err := d.e.kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: fetch + "-served", Labels: podLabels(job)},
		Status: core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "serve", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
			ExitCode: 1, Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	job, _ = d.e.kube.BatchV1().Jobs("shop").Get(t.Context(), fetch, metav1.GetOptions{})
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue}}
	if _, err := d.e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := d.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s := d.status()
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); s.Phase != api.Failed || c == nil || !strings.Contains(c.Message, "refused the point's read") {
		t.Fatalf("%+v", s)
	}
	if _, err := d.e.kube.BatchV1().Jobs("shop").Get(t.Context(), fetch, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the fetch's server outlives the Restore: %v", err)
	}
}

// An into writes a store people use: its fetch reads every chunk of the point's artifacts once and checks it before it
// serves any, so a point found broken fails the Restore before its first step starts and the target stays untouched. A
// restore test's private target keeps the single pass.
func TestAnIntoVerifiesThePointBeforeItsFirstStepAndADrillDoesNot(t *testing.T) {
	e, restore, cat := intoEnv(t)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	uid := string(restore.GetUID())
	run.reconcile()
	run.reconcile()
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	fetch := shortName(uid, fetchStep)
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if init := job.Spec.Template.Spec.InitContainers[0]; init.Name != "fetch" || !slices.Contains(init.Args, "--verify-artifacts") {
		t.Fatalf("the into's fetch does not verify the point first: %v", init.Args)
	}
	raw, _ := json.Marshal(api.StepReport{Error: "file objects.tar: a stored chunk is not as indexed", Class: string(failure.VerifyMismatch)})
	if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: fetch + "-pod", Labels: podLabels(job)},
		Status: core.PodStatus{InitContainerStatuses: []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
			ExitCode: 1, Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	run.reconcile()
	s := run.status()
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); s.Phase != api.Failed || c == nil || c.Reason != string(failure.VerifyMismatch) {
		t.Fatalf("%+v", s)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "i1"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("an into step ran on a point found broken: %v", err)
	}

	d := newDrill(t)
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	drill, err := d.e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(string(d.restore.GetUID()), fetchStep), metav1.GetOptions{})
	if err != nil || slices.Contains(drill.Spec.Template.Spec.InitContainers[0].Args, "--verify-artifacts") {
		t.Fatalf("a restore test's fetch reads its artifacts twice: %v", err)
	}
}
