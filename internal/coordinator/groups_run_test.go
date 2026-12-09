package coordinator

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// groupedEnv is a capture of three steps of one binding: the first two run in one Pod, and the third, which reads the
// first's output, in a Pod of its own.
func groupedEnv(t *testing.T) *env {
	e := newEnv(t)
	actions := e.reg.catalog.Procedure.Object["spec"].(map[string]any)["actions"].(map[string]any)
	actions["capture"] = []any{
		map[string]any{"bind": "sourceReader", "exec": []any{"pg_dump", "--format=custom"}, "stdout": map[string]any{"artifact": "dump"},
			"outputs": map[string]any{"server": map[string]any{"type": "string", "file": "/work/server"}}},
		map[string]any{"bind": "sourceReader", "exec": []any{"psql", "-c", "select 1"}, "stdout": map[string]any{"discard": true}},
		map[string]any{"bind": "sourceReader", "exec": []any{"psql", "-c", "select 2", "--server=$(point.outputs.server)"}, "stdout": map[string]any{"discard": true}},
	}
	return e
}

// endGroup ends a group's Pod: each of its step containers with the state given, in order, and the Job as complete or
// failed.
func endGroup(t *testing.T, e *env, job string, states map[string]core.ContainerState, failed bool) {
	t.Helper()
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: job + "-x1", Labels: podLabels(j)}, Spec: core.PodSpec{NodeName: "node-a", Volumes: j.Spec.Template.Spec.Volumes}}
	for _, c := range j.Spec.Template.Spec.InitContainers {
		state, ok := states[c.Name]
		if !ok {
			state = core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Completed"}}
			if len(c.Args) > 0 && c.Args[0] == "procedure-step" {
				state = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}
			}
		}
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, core.ContainerStatus{Name: c.Name, State: state})
	}
	if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	condition := batch.JobComplete
	if failed {
		condition = batch.JobFailed
	}
	j.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func reported(t *testing.T, digest string, extra ...string) core.ContainerState {
	result := `{"stepDigest":"` + digest + `"`
	for _, e := range extra {
		result += "," + e
	}
	raw, err := json.Marshal(api.StepReport{Result: json.RawMessage(result + "}")})
	if err != nil {
		t.Fatal(err)
	}
	return core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Completed", Message: string(raw)}}
}

// Consecutive capture steps of one binding run in one Pod, each in its own init container in order; a step that reads
// what its group would produce starts the next Pod.
func TestCaptureStepsOfOneBindingShareAPod(t *testing.T) {
	e := groupedEnv(t)
	for range 4 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s := e.status()
	if len(s.Steps) != 2 || s.Steps[0].Job != s.Steps[1].Job || s.Steps[0].State != StepReleased || s.Steps[1].State != StepReleased {
		t.Fatalf("the first two steps are released in one Job: %+v", s.Steps)
	}
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range job.Spec.Template.Spec.InitContainers {
		names = append(names, c.Name)
	}
	if want := []string{"claim", "install", "capture-1", "capture-2"}; !slices.Equal(names, want) || len(job.Spec.Template.Spec.Containers) != 1 ||
		job.Spec.Template.Spec.Containers[0].Name != "done" || *job.Spec.Suspend {
		t.Fatalf("init containers %v, containers %+v", names, job.Spec.Template.Spec.Containers)
	}
	plan, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), job.Name, metav1.GetOptions{})
	if err != nil || plan.Data[PlanKey("capture-1")] == "" || plan.Data[PlanKey("capture-2")] == "" {
		t.Fatalf("the group's plan holds each step's document: %v", err)
	}
	endGroup(t, e, job.Name, map[string]core.ContainerState{"capture-1": reported(t, s.Steps[0].Digest, `"stdout":{"path":"/point/database.dump","bytes":4711,"digest":"sha256:`+strings.Repeat("f", 64)+`"}`, `"outputs":{"server":"17"}`), "capture-2": reported(t, s.Steps[1].Digest)}, false)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s = e.status()
	if len(s.Steps) != 3 || s.Steps[0].State != StepSucceeded || s.Steps[1].State != StepSucceeded || s.Steps[2].State != StepReleased || s.Steps[2].Job == job.Name {
		t.Fatalf("the third step runs in a Pod of its own after the group: %+v", s.Steps)
	}
	// the next group prefers the node that holds the run volume, which then needs no new attach
	next, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), s.Steps[2].Job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := preferredNode(next.Spec.Template.Spec.Affinity); got != "node-a" {
		t.Fatalf("the next group prefers node %q, want node-a", got)
	}
	if a := s.Steps[1].Attempts; len(a) != 1 || a[0].Container != "capture-2" || a[0].ExitCode == nil || *a[0].ExitCode != 0 {
		t.Fatalf("a step's attempt is its own container's: %+v", a)
	}
}

// When a step of a group fails, the Pod stops there: the step fails with its class and the steps after it never ran.
func TestAFailedStepEndsItsGroup(t *testing.T) {
	e := groupedEnv(t)
	for range 4 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s := e.status()
	failedReport, _ := json.Marshal(api.StepReport{Error: "native command exited with code 1", Class: "ToolFailed"})
	endGroup(t, e, s.Steps[0].Job, map[string]core.ContainerState{
		"capture-1": {Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "Error", Message: string(failedReport)}},
	}, true)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s = e.status()
	if s.Phase != PhaseFailed || s.Reason != "ToolFailed" || s.Steps[0].State != StepFailed || s.Steps[0].Reason != "ToolFailed" ||
		s.Steps[1].State != StepStopped || s.Steps[1].Message != "not run: capture-1 failed before it" {
		t.Fatalf("%+v", s)
	}
}

// A restore test's verify steps of one binding run in one Pod after the restore step's, and each is recorded as its
// container reported.
func TestADrillsVerifyStepsShareAPod(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns, uid := "shop", string(restore.GetUID())
	verify := []any{}
	for _, q := range []string{"select 1", "select 2", "select 3"} {
		verify = append(verify, map[string]any{"bind": "targetWriter", "exec": []any{"psql", "-c", q}})
	}
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedSlice(c.Procedure.Object, verify, "spec", "actions", "verify")
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	cat.raw = raw
	reconcile := func() {
		t.Helper()
		b, err := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		r := e.runner()
		r.Catalogs = cat
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	status := func() restoreStatus {
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		var s restoreStatus
		_ = api.Decode(b.Object, &s, "status")
		return s
	}
	// the run's message follows the step it is on, so the console explains the run as it goes
	says := func(want string) {
		t.Helper()
		if c := meta.FindStatusCondition(status().Conditions, Succeeded); c == nil || c.Status != metav1.ConditionUnknown || c.Message != want {
			t.Fatalf("the running restore test says %+v, want %q", c, want)
		}
	}
	digestOf := func(job, step string) string {
		cm, err := e.kube.CoreV1().ConfigMaps(ns).Get(t.Context(), job, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(cm.Data[PlanKey(step)])))
	}
	reconcile()
	says("fetching the point")
	fetch := shortName(uid, "fetch")
	finishJob(t, e, ns, fetch, "fetch", map[string]any{"result": map[string]any{"point": cat.point, "run": "20261127t120000z", "files": 1}}, false)
	reconcile()
	says("starting the private target")
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	says("running restore-1")
	r1 := shortName(uid, "r1")
	endGroup(t, e, r1, map[string]core.ContainerState{"restore-1": reported(t, digestOf(r1, "restore-1"))}, false)
	reconcile()
	says("running verify-1")
	v1 := shortName(uid, "v1")
	job, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), v1, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if len(c.Args) > 0 && c.Args[0] == "procedure-step" {
			steps = append(steps, c.Name)
		}
	}
	if !slices.Equal(steps, []string{"verify-1", "verify-2", "verify-3"}) || *job.Spec.Suspend {
		t.Fatalf("the verify steps run in one released Job: %v", steps)
	}
	if _, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "v2"), metav1.GetOptions{}); err == nil {
		t.Fatal("a verify step got a Job of its own")
	}
	endGroup(t, e, v1, map[string]core.ContainerState{
		"verify-1": reported(t, digestOf(v1, "verify-1")), "verify-2": reported(t, digestOf(v1, "verify-2")), "verify-3": reported(t, digestOf(v1, "verify-3")),
	}, false)
	reconcile()
	s := status()
	if s.Phase != api.Succeeded || stepState(s, "verify-1") != api.Succeeded || stepState(s, "verify-2") != api.Succeeded || stepState(s, "verify-3") != api.Succeeded {
		t.Fatalf("restore test did not succeed with each verify step: %+v", s)
	}
}

// preferredNode is the node an affinity prefers by name, if any.
func preferredNode(a *core.Affinity) string {
	if a == nil || a.NodeAffinity == nil {
		return ""
	}
	for _, p := range a.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
		for _, f := range p.Preference.MatchFields {
			if f.Key == "metadata.name" && f.Operator == core.NodeSelectorOpIn && len(f.Values) == 1 {
				return f.Values[0]
			}
		}
	}
	return ""
}

// Steps that bind nothing, as a procedure that grants each step only what it needs declares them, join the steps
// that bind: one Pod for the phase, the credentials only in the binding steps' containers.
func TestCaptureStepsWithAndWithoutTheBindingShareAPod(t *testing.T) {
	e := newEnv(t)
	actions := e.reg.catalog.Procedure.Object["spec"].(map[string]any)["actions"].(map[string]any)
	actions["capture"] = []any{
		map[string]any{"bind": "sourceReader", "exec": []any{"pg_dump", "--format=custom"}, "stdout": map[string]any{"artifact": "dump"}},
		map[string]any{"exec": []any{"pg_restore", "--list", "/point/database.dump"}, "stdout": map[string]any{"discard": true}},
		map[string]any{"bind": "sourceReader", "exec": []any{"psql", "-c", "select 1"}, "stdout": map[string]any{"discard": true}},
	}
	for range 4 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s := e.status()
	if len(s.Steps) != 3 || s.Steps[0].Job != s.Steps[2].Job || s.Steps[1].State != StepReleased {
		t.Fatalf("the three steps are released in one Job: %+v", s.Steps)
	}
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if *job.Spec.Suspend {
		t.Fatal("the dispatcher did not release the group")
	}
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == "capture-2" && (len(c.Env) != 0 || slices.ContainsFunc(c.VolumeMounts, func(m core.VolumeMount) bool { return m.Name == "binding" })) {
			t.Fatalf("the step without a binding receives it: %+v", c)
		}
		if (c.Name == "capture-1" || c.Name == "capture-3") && len(c.Env) == 0 {
			t.Fatalf("%s lacks its binding's variables", c.Name)
		}
	}
}
