package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/isolation"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// testIsolation is what the tests' coordinator knows of the cluster and what else its targets must not reach.
func testIsolation() TargetIsolation {
	return TargetIsolation{
		ClusterDNS: []string{"10.32.0.10:53"}, APIServers: []string{"10.32.0.1:443"},
		Endpoints: []Endpoint{{Name: "cloud-api", Host: "api.provider.example", Port: 443}, {Name: "storage", Host: "s3.region.example", Port: 9000}},
		Resolve: func(_ context.Context, host string) ([]string, error) {
			switch host {
			case "api.provider.example":
				return []string{"192.0.2.20", "2001:db8::20"}, nil
			case "s3.region.example":
				return []string{"192.0.2.30"}, nil
			}
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		},
	}
}

// isolationReport is a termination message of the check.
func isolationReport(t *testing.T, reached string) string {
	t.Helper()
	r := isolation.Report{Checks: []isolation.Check{
		{Name: isolation.DNSUDP, Address: "10.32.0.10:53", Result: isolation.Unreachable},
		{Name: isolation.DNSTCP, Address: "10.32.0.10:53", Result: isolation.Unreachable},
		{Name: isolation.APIServer, Address: "10.32.0.1:443", Result: isolation.Unreachable},
		{Name: "cloud-api", Address: "192.0.2.20:443", Result: isolation.Unreachable},
		{Name: "storage", Address: "192.0.2.30:9000", Result: isolation.Unreachable},
		{Name: isolation.Token, Result: isolation.Absent},
	}}
	for i, c := range r.Checks {
		if c.Name == reached {
			r.Checks[i].Result = isolation.Reached
		}
	}
	r.Isolated = reached == ""
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// checked ends a target Pod's isolation check with an exit code and a termination message.
func checked(pod *core.Pod, exit int32, message string) {
	pod.Status.InitContainerStatuses = []core.ContainerStatus{{Name: IsolationContainer, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
		ExitCode: exit, Message: message, FinishedAt: metav1.Now(),
	}}}}
}

// serviceUp is a target Pod whose isolation check passed and whose service is ready.
func serviceUp(t *testing.T, pod *core.Pod) {
	checked(pod, 0, isolationReport(t, ""))
	pod.Status.Conditions = []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}
}

type drill struct {
	t       *testing.T
	e       *env
	restore *unstructured.Unstructured
	cat     catalogs
	runner  func() *Runner
}

func newDrill(t *testing.T) *drill {
	e, restore, cat := restoreEnv(t)
	d := &drill{t: t, e: e, restore: restore, cat: cat}
	d.runner = func() *Runner { r := e.runner(); r.Catalogs = cat; return r }
	return d
}

func (d *drill) reconcile() error {
	d.t.Helper()
	b, err := d.e.platform.Resource(Restores).Namespace("shop").Get(d.t.Context(), d.restore.GetName(), metav1.GetOptions{})
	if err != nil {
		d.t.Fatal(err)
	}
	return d.runner().ReconcileRestore(d.t.Context(), b)
}

func (d *drill) status() restoreStatus {
	b, _ := d.e.platform.Resource(Restores).Namespace("shop").Get(d.t.Context(), d.restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	return s
}

// fetched runs the restore test to its target: the fetch Job restored the point.
func (d *drill) fetched() *core.Pod {
	d.t.Helper()
	if err := d.reconcile(); err != nil {
		d.t.Fatal(err)
	}
	d.fetchDone()
	if err := d.reconcile(); err != nil {
		d.t.Fatal(err)
	}
	return d.target()
}

// fetchDone completes the fetch Job with its report of the point.
func (d *drill) fetchDone() {
	t, e, ns := d.t, d.e, "shop"
	t.Helper()
	fetch := shortName(string(d.restore.GetUID()), "fetch")
	j, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// a Restore that failed before its fetch ended removed it
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"result": map[string]any{"point": point, "run": "20261127t120000z", "files": 1}})
	if _, err := e.kube.CoreV1().Pods(ns).Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fetch + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (d *drill) target() *core.Pod {
	d.t.Helper()
	pod, err := d.e.kube.CoreV1().Pods("shop").Get(d.t.Context(), shortName(string(d.restore.GetUID()), "target-postgres"), metav1.GetOptions{})
	if err != nil {
		d.t.Fatalf("target Pod: %v", err)
	}
	return pod
}

func (d *drill) update(pod *core.Pod) {
	d.t.Helper()
	if _, err := d.e.kube.CoreV1().Pods("shop").UpdateStatus(d.t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		d.t.Fatal(err)
	}
}

func (d *drill) noRestoreStep() {
	d.t.Helper()
	if _, err := d.e.kube.BatchV1().Jobs("shop").Get(d.t.Context(), shortName(string(d.restore.GetUID()), "r1"), metav1.GetOptions{}); err == nil {
		d.t.Fatal("a restore step was released into a target that did not prove its isolation")
	}
}

// Every target service Pod runs the platform's isolation check first, with the platform's image and security context,
// no volume, and the addresses the coordinator resolved itself, since the target cannot resolve them.
func TestATargetPodChecksItsIsolationFirst(t *testing.T) {
	d := newDrill(t)
	pod := d.fetched()
	if len(pod.Spec.InitContainers) == 0 {
		t.Fatal("the target Pod has no init container")
	}
	c := pod.Spec.InitContainers[0]
	r := d.runner()
	if c.Name != IsolationContainer || c.Image != r.PlatformImage || !slices.Equal(c.Command, []string{"/yoink"}) {
		t.Fatalf("the first init container is the platform's check: %+v", c)
	}
	want := []string{"isolation-check", "--dns", "10.32.0.10:53", "--api-server", "10.32.0.1:443",
		"--endpoint", "cloud-api=192.0.2.20:443", "--endpoint", "cloud-api=[2001:db8::20]:443", "--endpoint", "storage=192.0.2.30:9000"}
	if !slices.Equal(c.Args, want) {
		t.Fatalf("args %q, want %q", c.Args, want)
	}
	sc := c.SecurityContext
	if sc == nil || *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem || !*sc.RunAsNonRoot || !slices.Equal(sc.Capabilities.Drop, []core.Capability{"ALL"}) {
		t.Fatalf("the check runs as restricted as the platform's containers: %+v", sc)
	}
	if len(c.VolumeMounts) != 0 || len(c.Env) != 0 || c.Resources.Limits.Memory().IsZero() || c.Resources.Requests.Cpu().IsZero() {
		t.Fatalf("the check mounts nothing, takes no environment and is bounded: %+v", c)
	}
	if c.TerminationMessagePolicy != core.TerminationMessageReadFile || c.TerminationMessagePath != core.TerminationMessagePathDefault {
		t.Fatalf("the check reports through its termination message: %+v", c)
	}
	if *pod.Spec.AutomountServiceAccountToken || pod.Spec.ServiceAccountName != TargetAccount {
		t.Fatal("the target holds no token")
	}
}

// A check that reached something fails the restore test as TargetNotIsolated before any restore step, and the Restore's
// status says which check reached what.
func TestAReachableTargetFailsTheDrillBeforeAnyRestoreStep(t *testing.T) {
	d := newDrill(t)
	pod := d.fetched()
	checked(pod, 1, isolationReport(t, "cloud-api"))
	pod.Status.Phase = core.PodFailed
	d.update(pod)
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := d.status()
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Failed || c == nil || c.Reason != string(failure.TargetNotIsolated) || !strings.Contains(c.Message, "cloud-api 192.0.2.20:443 reached") {
		t.Fatalf("a reachable target fails the restore test as TargetNotIsolated: %+v", s)
	}
	if stepReasonOf(s, "target") != string(failure.TargetNotIsolated) {
		t.Fatalf("the target step names the class: %+v", s.Steps)
	}
	if s.Isolation == nil || s.Isolation.Result != IsolationFailed || s.Isolation.CheckedAt == nil ||
		!slices.Contains(s.Isolation.Checks, IsolationCheck{Service: "postgres", Name: "cloud-api", Address: "192.0.2.20:443", Result: isolation.Reached}) {
		t.Fatalf("the status carries the check's result: %+v", s.Isolation)
	}
	d.noRestoreStep()
}

// A check that left no readable report proves nothing: the restore test fails as TargetNotIsolated, even when the check
// exited 0 and the service became ready.
func TestATargetWithoutAReadableReportFailsTheDrill(t *testing.T) {
	for name, message := range map[string]string{"missing": "", "unparsable": "isolated, trust me", "claims isolation": strings.Replace(isolationReport(t, isolation.APIServer), `"isolated":false`, `"isolated":true`, 1)} {
		t.Run(name, func(t *testing.T) {
			d := newDrill(t)
			pod := d.fetched()
			checked(pod, 0, message)
			pod.Status.Conditions = []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}
			d.update(pod)
			if err := d.reconcile(); err != nil {
				t.Fatal(err)
			}
			s := d.status()
			if c := meta.FindStatusCondition(s.Conditions, Succeeded); s.Phase != api.Failed || c == nil || c.Reason != string(failure.TargetNotIsolated) {
				t.Fatalf("no readable report fails the restore test: %+v", s)
			}
			if s.Isolation == nil || s.Isolation.Result != IsolationFailed {
				t.Fatalf("the status says the check failed: %+v", s.Isolation)
			}
			d.noRestoreStep()
		})
	}
}

// A target Pod that ended without its check's result, or that runs no check at all (one an earlier coordinator
// created), is no isolated target.
func TestATargetWithoutItsCheckFailsTheDrill(t *testing.T) {
	t.Run("ended without a result", func(t *testing.T) {
		d := newDrill(t)
		pod := d.fetched()
		pod.Status.Phase = core.PodFailed
		d.update(pod)
		if err := d.reconcile(); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(d.status().Conditions, Succeeded); c == nil || c.Reason != string(failure.TargetNotIsolated) {
			t.Fatalf("%+v", d.status())
		}
		d.noRestoreStep()
	})
	t.Run("runs no check", func(t *testing.T) {
		d := newDrill(t)
		pod := d.fetched()
		if err := d.e.kube.CoreV1().Pods("shop").Delete(t.Context(), pod.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		pod.Spec.InitContainers, pod.ResourceVersion = nil, ""
		serviceUp(t, pod)
		pod.Status.InitContainerStatuses = nil
		if _, err := d.e.kube.CoreV1().Pods("shop").Create(t.Context(), pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := d.reconcile(); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(d.status().Conditions, Succeeded); c == nil || c.Reason != string(failure.TargetNotIsolated) || !strings.Contains(c.Message, "runs no isolation check") {
			t.Fatalf("%+v", d.status())
		}
		d.noRestoreStep()
	})
}

// While the check runs the restore test waits; once it passed, the status and the target step record the result and the
// restore steps run.
func TestAnIsolatedTargetIsRecordedAndRestored(t *testing.T) {
	d := newDrill(t)
	pod := d.fetched()
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s := d.status(); s.Phase != api.Running || s.Isolation != nil && s.Isolation.Result != "" {
		t.Fatalf("a running check is no result yet: %+v", s)
	}
	serviceUp(t, pod)
	d.update(pod)
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := d.status()
	if s.Isolation == nil || s.Isolation.Result != IsolationPassed || s.Isolation.CheckedAt == nil || len(s.Isolation.Checks) != 6 ||
		s.Isolation.Message != "isolated: dns, api-server, cloud-api, storage unreachable; no token" {
		t.Fatalf("the status records the isolation: %+v", s.Isolation)
	}
	i := slices.IndexFunc(s.Steps, func(s api.Step) bool { return s.Name == "target" })
	if i < 0 || s.Steps[i].State != api.Succeeded || !strings.Contains(s.Steps[i].Message, "isolated: dns") {
		t.Fatalf("the target step says it is isolated: %+v", s.Steps)
	}
	if _, err := d.e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(string(d.restore.GetUID()), "r1"), metav1.GetOptions{}); err != nil {
		t.Fatalf("the restore step runs into an isolated target: %v", err)
	}
}

// A name that does not exist is no passing failure of the network: the restore test fails as the platform's error
// instead of retrying forever, though a *net.DNSError counts as unanswered elsewhere.
func TestAnEndpointHostThatDoesNotExistFailsTheDrill(t *testing.T) {
	d := newDrill(t)
	d.runner = func() *Runner {
		r := d.e.runner()
		r.Catalogs = d.cat
		r.Isolation.Endpoints = []Endpoint{{Name: "cloud-api", Host: "api.missing.example", Port: 443}}
		return r
	}
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	d.fetchDone()
	if err := d.reconcile(); err != nil {
		t.Fatalf("a name that does not exist is not retried: %v", err)
	}
	if c := meta.FindStatusCondition(d.status().Conditions, Succeeded); c == nil || c.Reason != string(failure.PlatformError) || !strings.Contains(c.Message, "api.missing.example") {
		t.Fatalf("a missing name fails the restore test as the platform's error: %+v", d.status())
	}
	d.noRestoreStep()
}

// A coordinator that knows no endpoint its targets must not reach could prove nothing about the outside: the restore
// test fails as the platform's error and starts no target.
func TestACoordinatorWithoutEndpointsFailsTheDrill(t *testing.T) {
	d := newDrill(t)
	d.runner = func() *Runner {
		r := d.e.runner()
		r.Catalogs = d.cat
		r.Isolation.Endpoints = nil
		return r
	}
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	d.fetchDone()
	if err := d.reconcile(); err != nil {
		t.Fatalf("a coordinator without endpoints is not retried: %v", err)
	}
	if c := meta.FindStatusCondition(d.status().Conditions, Succeeded); c == nil || c.Reason != string(failure.PlatformError) || !strings.Contains(c.Message, "no endpoint") {
		t.Fatalf("no endpoint fails the restore test as the platform's error: %+v", d.status())
	}
	if _, err := d.e.kube.CoreV1().Pods("shop").Get(t.Context(), shortName(string(d.restore.GetUID()), "target-postgres"), metav1.GetOptions{}); err == nil {
		t.Fatal("a target started without endpoints to check")
	}
	d.noRestoreStep()
}

// The coordinator resolves the endpoints' names before it creates the target: a lookup that may succeed later holds
// the target back, one that cannot fails the restore test as the platform's own failure; neither starts a target.
func TestATargetWaitsForItsAddresses(t *testing.T) {
	d := newDrill(t)
	lookup := errors.New("lookup failed")
	d.runner = func() *Runner {
		r := d.e.runner()
		r.Catalogs = d.cat
		r.Isolation.Resolve = func(context.Context, string) ([]string, error) {
			return nil, &net.DNSError{Err: lookup.Error(), Name: "api.provider.example", IsTimeout: true}
		}
		return r
	}
	// the target starts beside the fetch: the lookup holds it back from the first pass on
	if err := d.reconcile(); err == nil || !transient(err) {
		t.Fatalf("a lookup that timed out is retried: %v", err)
	}
	d.fetchDone()
	if err := d.reconcile(); err == nil || !transient(err) {
		t.Fatalf("a lookup that timed out is retried: %v", err)
	}
	if _, err := d.e.kube.CoreV1().Pods("shop").Get(t.Context(), shortName(string(d.restore.GetUID()), "target-postgres"), metav1.GetOptions{}); err == nil {
		t.Fatal("a target started without its check's addresses")
	}
	if s := d.status(); s.Phase != api.Running {
		t.Fatalf("a retried lookup fails nothing: %+v", s)
	}
	d.runner = func() *Runner {
		r := d.e.runner()
		r.Catalogs = d.cat
		r.Isolation.Resolve = func(context.Context, string) ([]string, error) { return nil, nil }
		return r
	}
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(d.status().Conditions, Succeeded); c == nil || c.Reason != string(failure.PlatformError) {
		t.Fatalf("a name without addresses fails the restore test as the platform's error: %+v", d.status())
	}
	d.noRestoreStep()
}
