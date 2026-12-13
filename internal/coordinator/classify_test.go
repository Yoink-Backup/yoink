package coordinator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	kt "k8s.io/client-go/testing"
)

// endCapture ends the run's first capture step's Job with one Pod in the given state and the given report.
func endCapture(t *testing.T, e *env, state core.ContainerState, report *api.StepReport, failed bool) {
	t.Helper()
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), e.status().Steps[0].Job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report != nil {
		raw, _ := json.Marshal(report)
		state.Terminated.Message = string(raw)
	}
	pod := stepPod(job.Name+"-x1", func(p *core.Pod) {
		p.Namespace, p.Labels = "shop", podLabels(job)
		p.Status.ContainerStatuses[0].Name, p.Status.ContainerStatuses[0].State = stepContainer(job, "step"), state
	})
	if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	condition := batch.JobComplete
	if failed {
		condition = batch.JobFailed
	}
	job.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
}

// A failed step and its run carry the class of the failure: what Kubernetes saw of the step's Pod first, since a killed
// program reports nothing, then what the program reported.
func TestAFailedCaptureCarriesItsClass(t *testing.T) {
	for _, c := range []struct {
		name   string
		state  core.ContainerState
		report *api.StepReport
		want   failure.Class
	}{
		{"out of memory", core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}}, nil, failure.OutOfMemory},
		{"the tool failed", core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
			&api.StepReport{Error: "native command exited with code 1", Class: string(failure.ToolFailed)}, failure.ToolFailed},
		{"an unclassed report", core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
			&api.StepReport{Error: "something"}, failure.PlatformError},
		{"no image", core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "ImagePullBackOff"}}, nil, failure.ImageUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			endCapture(t, e, c.state, c.report, true)
			s := e.status()
			if s.Phase != PhaseFailed || s.Steps[0].Reason != string(c.want) || s.Reason != string(c.want) {
				t.Fatalf("step %q, run %q, want %s: %+v", s.Steps[0].Reason, s.Reason, c.want, s)
			}
		})
	}
}

// A capture whose declarations do not resolve fails as such.
func TestACaptureWithoutItsGrantFailsAsAnInvalidDeclaration(t *testing.T) {
	e := newEnv(t)
	if err := e.platform.Resource(Grants).Delete(t.Context(), "database-backup-reader", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		_ = e.reconcile()
	}
	s := e.status()
	if s.Phase != PhaseFailed || s.Reason != string(failure.InvalidDeclaration) || s.Steps[0].Reason != string(failure.InvalidDeclaration) {
		t.Fatalf("run %q step %q: %+v", s.Reason, s.Steps[0].Reason, s)
	}
}

// A restore test whose quota refuses its target's Pod fails as QuotaExceeded, on its condition and its target step.
func TestADrillRefusedByItsQuotaFailsAsQuotaExceeded(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns := "shop"
	reconcile := func() {
		t.Helper()
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		r := e.runner()
		r.Catalogs = cat
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	// the target starts beside the fetch, so its first pass meets the quota
	refuseTargetPods(e)
	reconcile()
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Failed || c == nil || c.Reason != string(failure.QuotaExceeded) || stepReason(s, "target") != string(failure.QuotaExceeded) {
		t.Fatalf("condition %+v, steps %+v", c, s.Steps)
	}
}

func stepReason(s restoreStatus, name string) string {
	for _, step := range s.Steps {
		if step.Name == name {
			return step.Reason
		}
	}
	return ""
}

// A step a failed restore left running fails with the restore's cause and carries its class; a step stopped because
// another one failed first carries none, since the failing step and the Restore's condition say why.
func TestARunningStepEndsWithTheRestoresClassOnlyWhenItCarriesTheCause(t *testing.T) {
	cause := failure.Classed(failure.QuotaExceeded, errors.New("pods is forbidden: exceeded quota"))
	s := restoreStatus{Steps: []api.Step{{Name: "fetch", State: api.Succeeded}, {Name: "target", State: api.Running}}}
	stopRunningSteps(&s, cause, t0)
	if s.Steps[1].State != api.Failed || s.Steps[1].Reason != string(failure.QuotaExceeded) || s.Steps[1].Message != cause.Error() {
		t.Fatalf("the cause's step: %+v", s.Steps[1])
	}
	s = restoreStatus{Steps: []api.Step{{Name: "restore-1", State: api.Failed, Reason: "ToolFailed"}, {Name: "verify-1", State: api.Running}}}
	stopRunningSteps(&s, cause, t0)
	if s.Steps[1].State != api.Failed || s.Steps[1].Reason != "" || s.Steps[1].Message != "stopped: the restore failed" {
		t.Fatalf("a stopped step: %+v", s.Steps[1])
	}
}

// A target whose image cannot be pulled never gets ready: what Kubernetes saw of its Pod explains the wait, not the
// readiness deadline.
func TestATargetWithoutItsImageFailsAsImageUnavailable(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns, uid := "shop", string(restore.GetUID())
	reconcile := func() {
		t.Helper()
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		r := e.runner()
		r.Catalogs = cat
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	fetch := shortName(uid, "fetch")
	j, _ := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	raw, _ := json.Marshal(api.StepReport{Result: json.RawMessage(`{"point":"` + point + `","run":"20261127t120000z","files":1}`)})
	pod := stepPod(fetch+"-x1", func(p *core.Pod) {
		p.Namespace, p.Labels, p.Status.InitContainerStatuses = ns, podLabels(j), nil
		p.Status.ContainerStatuses = []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Completed", Message: string(raw)}}}}
	})
	_, _ = e.kube.CoreV1().Pods(ns).Create(t.Context(), &pod, metav1.CreateOptions{})
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{})
	reconcile()
	target, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	target.Status.ContainerStatuses = []core.ContainerStatus{{Name: "service", State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), target, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(time.Hour) // past the service's readiness timeout
	reconcile()
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); c == nil || c.Reason != string(failure.ImageUnavailable) || stepReason(s, "target") != string(failure.ImageUnavailable) {
		t.Fatalf("condition %+v, steps %+v", c, s.Steps)
	}
}

// A target's failure is classed by what Kubernetes saw of the failing service's own Pod, not by the newest Pod of the
// target, which may be another service's.
func TestATargetServicesFailureIsClassedByItsOwnPod(t *testing.T) {
	attempts := []api.Attempt{
		{Pod: "yk-1-target-a", StartedAt: ptr(at(0)), Reason: "OOMKilled"},
		{Pod: "yk-1-target-b", StartedAt: ptr(at(1)), Reason: "ImagePullBackOff"},
	}
	stopped := failure.Classed(failure.ToolFailed, errors.New("recovery service a stopped"))
	late := failure.Classed(failure.Timeout, errors.New("recovery service a was not ready within 5m"))
	if c := targetClass(stopped, attempts, "yk-1-target-a"); c != failure.OutOfMemory {
		t.Errorf("a stopped service out of memory: %s", c)
	}
	attempts[0].Reason = ""
	if c := targetClass(late, attempts, "yk-1-target-a"); c != failure.Timeout {
		t.Errorf("another service's missing image does not explain this one's wait: %s", c)
	}
	if c := targetClass(late, attempts, "yk-1-target-b"); c != failure.ImageUnavailable {
		t.Errorf("a service without its image: %s", c)
	}
}

// Only a declaration that is missing or does not fit is InvalidDeclaration: a read the network, the client or the API
// server failed is the platform's.
func TestAFailedReadIsNoInvalidDeclaration(t *testing.T) {
	notFound := apierrors.NewNotFound(schema.GroupResource{Group: api.Group, Resource: "clusterbackupgrants"}, "reader")
	for err, want := range map[error]failure.Class{
		notFound:                           failure.InvalidDeclaration,
		errors.New("binding has no grant"): failure.InvalidDeclaration,
		&url.Error{Op: "Get", URL: "https://api", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}: failure.PlatformError,
		context.Canceled: failure.PlatformError,
		fmt.Errorf("grant reader: %w", context.DeadlineExceeded):                                 failure.PlatformError,
		apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "x", errors.New("no")): failure.PlatformError,
	} {
		if got := classOf(declaration(err), failure.PlatformError); got != want {
			t.Errorf("%v: %s, want %s", err, got, want)
		}
	}
}

// A service that stopped fails the Restore with its own cause even when its Pods cannot be listed: only a transient
// list failure waits for the next pass.
func TestAStoppedServiceKeepsItsCauseWhenItsPodsCannotBeListed(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns, uid := "shop", string(restore.GetUID())
	reconcile := func() {
		t.Helper()
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		r := e.runner()
		r.Catalogs = cat
		_ = r.ReconcileRestore(t.Context(), b)
	}
	reconcile()
	fetch := shortName(uid, "fetch")
	j, _ := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	raw, _ := json.Marshal(api.StepReport{Result: json.RawMessage(`{"point":"` + point + `","run":"20261127t120000z","files":1}`)})
	pod := stepPod(fetch+"-x1", func(p *core.Pod) {
		p.Namespace, p.Labels, p.Status.InitContainerStatuses = ns, podLabels(j), nil
		p.Status.ContainerStatuses = []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Completed", Message: string(raw)}}}}
	})
	_, _ = e.kube.CoreV1().Pods(ns).Create(t.Context(), &pod, metav1.CreateOptions{})
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{})
	reconcile()
	target, _ := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	checked(target, 0, isolationReport(t, "")) // the service stopped after its target showed its isolation
	target.Status.Phase = core.PodFailed
	_, _ = e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), target, metav1.UpdateOptions{})
	e.kube.PrependReactor("list", "pods", func(a kt.Action) (bool, kruntime.Object, error) {
		if strings.Contains(a.(kt.ListAction).GetListRestrictions().Labels.String(), api.Key("target")) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("no list"))
		}
		return false, nil, nil
	})
	reconcile()
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if c == nil || c.Reason != string(failure.ToolFailed) || !strings.Contains(c.Message, "recovery service postgres stopped") {
		t.Fatalf("condition %+v", c)
	}
}

// A service whose container ended stopped, even while another container of its Pod keeps the Pod running: its Pod
// never restarts a container, so the Restore fails now with that container's end, not later as a service that was
// never ready.
func TestAServiceWhoseContainerEndedStoppedWhileItsPodRuns(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns, uid := "shop", string(restore.GetUID())
	reconcile := func() {
		t.Helper()
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		r := e.runner()
		r.Catalogs = cat
		_ = r.ReconcileRestore(t.Context(), b)
	}
	reconcile()
	fetch := shortName(uid, "fetch")
	j, _ := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	raw, _ := json.Marshal(api.StepReport{Result: json.RawMessage(`{"point":"` + point + `","run":"20261127t120000z","files":1}`)})
	pod := stepPod(fetch+"-x1", func(p *core.Pod) {
		p.Namespace, p.Labels, p.Status.InitContainerStatuses = ns, podLabels(j), nil
		p.Status.ContainerStatuses = []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Completed", Message: string(raw)}}}}
	})
	_, _ = e.kube.CoreV1().Pods(ns).Create(t.Context(), &pod, metav1.CreateOptions{})
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{})
	reconcile()
	target, _ := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	checked(target, 0, isolationReport(t, ""))
	target.Status.Phase = core.PodRunning
	target.Status.ContainerStatuses = []core.ContainerStatus{
		{Name: "service", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}}},
		{Name: "sidecar", State: core.ContainerState{Running: &core.ContainerStateRunning{}}},
	}
	_, _ = e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), target, metav1.UpdateOptions{})
	reconcile()
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != string(failure.OutOfMemory) ||
		!strings.Contains(c.Message, "recovery service postgres stopped: its container service ended (OOMKilled, exit code 137)") {
		t.Fatalf("condition %+v", c)
	}
}

// A request that never got an answer (the network, the client, a canceled or expired context) is retried on the next
// pass, whatever the coordinator asked: it says nothing about the run.
func TestARequestWithoutAnAnswerIsTransient(t *testing.T) {
	for _, err := range []error{
		&url.Error{Op: "Get", URL: "https://api", Err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}},
		&url.Error{Op: "Get", URL: "https://broker", Err: &net.DNSError{Err: "no such host", Name: "broker", IsTemporary: true}},
		&url.Error{Op: "Post", URL: "https://broker", Err: io.EOF},
		&url.Error{Op: "Get", URL: "https://api", Err: timeoutError{"net/http: TLS handshake timeout"}},
		&url.Error{Op: "Get", URL: "https://api", Err: errors.New("http: server closed idle connection")},
		&url.Error{Op: "Get", URL: "https://api", Err: errors.New("http2: client connection lost")},
		timeoutError{"i/o timeout"},
		context.Canceled,
		fmt.Errorf("list pods: %w", context.DeadlineExceeded),
	} {
		if !transient(err) {
			t.Errorf("%v is not transient", err)
		}
	}
	// a request that got no answer because it could never be made, or was refused for good, stays a failure
	for _, err := range []error{
		&url.Error{Op: "parse", URL: "::broker", Err: errors.New("missing protocol scheme")},
		&url.Error{Op: "Get", URL: "https://broker", Err: x509.UnknownAuthorityError{}},
		&url.Error{Op: "Get", URL: "ftp://broker", Err: errors.New("unsupported protocol scheme")},
		&url.Error{Op: "Get", URL: "https://broker", Err: x509.HostnameError{Host: "broker"}},
		&url.Error{Op: "Get", URL: "https://broker", Err: &tls.CertificateVerificationError{Err: errors.New("expired")}},
		&url.Error{Op: "Get", URL: "https://[::1", Err: &net.AddrError{Err: "missing port", Addr: "::1"}},
	} {
		if transient(err) {
			t.Errorf("%v is transient", err)
		}
	}
	if transient(errors.New("binding has no grant")) || transient(apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("no"))) {
		t.Fatal("a refusal or a declaration's fault is no reason to wait")
	}
}

// A target whose start meets an API server that does not answer is started again on the next pass; its step stays
// running and nothing is classed.
func TestATargetThatMeetsAnUnansweredRequestIsStartedAgain(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns, uid := "shop", string(restore.GetUID())
	reconcile := func() error {
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		r := e.runner()
		r.Catalogs = cat
		return r.ReconcileRestore(t.Context(), b)
	}
	_ = reconcile()
	fetch := shortName(uid, "fetch")
	j, _ := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	raw, _ := json.Marshal(api.StepReport{Result: json.RawMessage(`{"point":"` + point + `","run":"20261127t120000z","files":1}`)})
	pod := stepPod(fetch+"-x1", func(p *core.Pod) {
		p.Namespace, p.Labels, p.Status.InitContainerStatuses = ns, podLabels(j), nil
		p.Status.ContainerStatuses = []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Completed", Message: string(raw)}}}}
	})
	_, _ = e.kube.CoreV1().Pods(ns).Create(t.Context(), &pod, metav1.CreateOptions{})
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{})
	e.kube.PrependReactor("*", "pods", func(a kt.Action) (bool, kruntime.Object, error) {
		return true, nil, &url.Error{Op: "Post", URL: "https://api", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	})
	if err := reconcile(); err == nil {
		t.Fatal("the unanswered request must be reported")
	}
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); s.Phase == api.Failed || stepState(s, "target") == api.Failed || (c != nil && c.Status == metav1.ConditionFalse) {
		t.Fatalf("an unanswered request failed the restore: %+v", s)
	}
}

// timeoutError is a net.Error that timed out, as net/http's TLS handshake timeout is.
type timeoutError struct{ text string }

func (e timeoutError) Error() string   { return e.text }
func (e timeoutError) Timeout() bool   { return true }
func (e timeoutError) Temporary() bool { return true }

// A step Job past its activeDeadlineSeconds: the Job controller deletes its Pod and fails the Job with DeadlineExceeded.
// The step's attempt keeps its start and ends with the deadline, and the step and its run are a Timeout, whether or
// not the coordinator saw the Pod before it went.
func TestAStepPastItsDeadlineIsATimeout(t *testing.T) {
	for _, seen := range []bool{true, false} {
		t.Run(fmt.Sprintf("pod seen %v", seen), func(t *testing.T) {
			e := newEnv(t)
			for range 3 {
				if err := e.reconcile(); err != nil {
					t.Fatal(err)
				}
			}
			job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), e.status().Steps[0].Job, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			pod := stepPod(job.Name+"-x1", func(p *core.Pod) { p.Namespace, p.Labels = "shop", podLabels(job) })
			if seen {
				if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &pod, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
				if err := e.reconcile(); err != nil {
					t.Fatal(err)
				}
				if err := e.kube.CoreV1().Pods("shop").Delete(t.Context(), pod.Name, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			job.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue, Reason: "DeadlineExceeded",
				Message: "Job was active longer than specified deadline", LastTransitionTime: at(3600)}}
			if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := e.reconcile(); err != nil {
				t.Fatal(err)
			}
			s := e.status()
			step := s.Steps[0]
			if s.Phase != PhaseFailed || step.Reason != string(failure.Timeout) || s.Reason != string(failure.Timeout) {
				t.Fatalf("step %q, run %q: %+v", step.Reason, s.Reason, s)
			}
			if seen {
				if len(step.Attempts) != 1 || step.Attempts[0].StartedAt == nil || !sameTime(step.Attempts[0].FinishedAt, ptr(at(3600))) || step.Attempts[0].Reason != "DeadlineExceeded" {
					t.Fatalf("the attempt keeps its start and ends at the deadline: %+v", step.Attempts)
				}
			}
		})
	}
}

// The API server answers some writes with a status of its own, such as 422 Invalid for a Service whose cluster IP it
// could not allocate, when the cause is its storage timing out (etcd's "request timed out", "leader changed"): that
// says nothing of the object, so the coordinator tries it again on the next pass instead of failing the run (a restore
// test failed with `spec.clusterIPs: Invalid value: [""]: failed to allocate IP: etcdserver: request timed out`).
func TestAnAPIAnswerCausedByItsStorageTimingOutIsTransient(t *testing.T) {
	service := schema.GroupKind{Kind: "Service"}
	for _, cause := range []string{
		"failed to allocate IP: etcdserver: request timed out",
		"etcdserver: request timed out, possibly due to previous leader failure",
		"etcdserver: leader changed",
		"etcdserver: no leader",
		"etcdserver: too many requests",
	} {
		err := apierrors.NewInvalid(service, "yk-1-target-postgres", field.ErrorList{field.Invalid(field.NewPath("spec", "clusterIPs"), []string{""}, cause)})
		if !transient(fmt.Errorf("target: %w", err)) {
			t.Errorf("%v is not transient", err)
		}
	}
	err := apierrors.NewInvalid(service, "yk-1-target-postgres", field.ErrorList{field.Invalid(field.NewPath("spec", "clusterIPs"), []string{""}, "failed to allocate IP: range is full")})
	if transient(err) {
		t.Fatalf("%v is transient", err)
	}
}

// A target whose Service the API server refuses because its storage timed out is started again on the next pass; the
// restore does not fail.
func TestATargetWhoseServiceMeetsAStorageTimeoutIsStartedAgain(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns, uid := "shop", string(restore.GetUID())
	reconcile := func() error {
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		r := e.runner()
		r.Catalogs = cat
		return r.ReconcileRestore(t.Context(), b)
	}
	e.kube.PrependReactor("create", "services", func(a kt.Action) (bool, kruntime.Object, error) {
		return true, nil, apierrors.NewInvalid(schema.GroupKind{Kind: "Service"}, shortName(uid, "target-postgres"),
			field.ErrorList{field.Invalid(field.NewPath("spec", "clusterIPs"), []string{""}, "failed to allocate IP: etcdserver: request timed out")})
	})
	for range 3 {
		_ = reconcile()
	}
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); s.Phase == api.Failed || stepState(s, "target") == api.Failed || (c != nil && c.Status == metav1.ConditionFalse) {
		t.Fatalf("a storage timeout failed the restore: %+v", s)
	}
}
