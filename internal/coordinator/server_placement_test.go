package coordinator

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"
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
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

// noRoom is the scheduler's word for a Pod that fits no node.
const noRoom = "0/4 nodes are available: 2 Insufficient cpu, 2 node(s) didn't match pod affinity rules."

// placed gives a Job a Pod the scheduler put on node at the time given; node "" leaves it waiting as unschedulable
// since then.
func placed(t *testing.T, e *env, job, node string, at time.Time) *core.Pod {
	t.Helper()
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := *j.Spec.Template.Spec.DeepCopy()
	spec.NodeName = node
	condition := core.PodCondition{Type: core.PodScheduled, Status: core.ConditionTrue, LastTransitionTime: metav1.NewTime(at)}
	phase := core.PodRunning
	if node == "" {
		condition.Status, condition.Reason, condition.Message, phase = core.ConditionFalse, core.PodReasonUnschedulable, noRoom, core.PodPending
	}
	pod, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: job + "-" + strings.ReplaceAll(cmp.Or(node, "waiting"), ".", "-"), Labels: podLabels(j),
			CreationTimestamp: metav1.NewTime(at)},
		Spec:   spec,
		Status: core.PodStatus{Phase: phase, Conditions: []core.PodCondition{condition}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return pod
}

// streamingCapture runs a capture up to its first step's released Job, its stream server on node-a.
func streamingCapture(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	placed(t, e, streamJobName(e.get()), "node-a", e.now)
	return e, e.status().Steps[0].Job
}

// serverAffinity is the required node affinity of the capture's stream server.
func serverAffinity(t *testing.T, e *env) *core.NodeSelector {
	t.Helper()
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), streamJobName(e.get()), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a := j.Spec.Template.Spec.Affinity
	if a == nil || a.NodeAffinity == nil {
		return nil
	}
	return a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
}

// avoids tells whether every term of a node selector keeps a Pod off node.
func avoids(nodes *core.NodeSelector, node string) bool {
	if nodes == nil || len(nodes.NodeSelectorTerms) == 0 {
		return false
	}
	for _, term := range nodes.NodeSelectorTerms {
		if !slices.ContainsFunc(term.MatchFields, func(r core.NodeSelectorRequirement) bool {
			return r.Key == "metadata.name" && r.Operator == core.NodeSelectorOpNotIn && slices.Equal(r.Values, []string{node})
		}) {
			return false
		}
	}
	return true
}

// invalidNodeFields is the API server's rule for a node selector's matchFields, which the fake client does not check: a
// requirement with In or NotIn names exactly one value.
func invalidNodeFields(nodes *core.NodeSelector) field.ErrorList {
	var errs field.ErrorList
	if nodes == nil {
		return errs
	}
	for i, term := range nodes.NodeSelectorTerms {
		for j, r := range term.MatchFields {
			if (r.Operator == core.NodeSelectorOpIn || r.Operator == core.NodeSelectorOpNotIn) && len(r.Values) != 1 {
				errs = append(errs, field.Required(field.NewPath("spec", "template", "spec", "affinity", "nodeAffinity",
					"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms").Index(i).Child("matchFields").Index(j).Child("values"),
					"must be only one value when `operator` is 'In' or 'NotIn' for node field selector"))
			}
		}
	}
	return errs
}

// refuseInvalidNodeFields makes the fake client refuse a Job whose required node selector the API server refuses.
func refuseInvalidNodeFields(kube *fake.Clientset) {
	kube.PrependReactor("create", "jobs", func(a kt.Action) (bool, kruntime.Object, error) {
		job := a.(kt.CreateAction).GetObject().(*batch.Job)
		affinity := job.Spec.Template.Spec.Affinity
		if affinity == nil || affinity.NodeAffinity == nil {
			return false, nil, nil
		}
		if errs := invalidNodeFields(affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution); len(errs) > 0 {
			return true, nil, apierrors.NewInvalid(batch.SchemeGroupVersion.WithKind("Job").GroupKind(), job.Name, errs)
		}
		return false, nil, nil
	})
}

// A Pod keeps off every avoided node within every term of its required nodes, in a selector the API server accepts.
func TestAvoidingSeveralNodesKeepsTheSelectorValid(t *testing.T) {
	zone := func(name string) []core.NodeSelectorRequirement {
		return []core.NodeSelectorRequirement{{Key: core.LabelTopologyZone, Operator: core.NodeSelectorOpIn, Values: []string{name}}}
	}
	volumes := &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{
		{MatchExpressions: zone("zone-1")},
		{MatchExpressions: zone("zone-2"), MatchFields: []core.NodeSelectorRequirement{{Key: "metadata.name", Operator: core.NodeSelectorOpNotIn, Values: []string{"node-z"}}}},
		{MatchExpressions: zone("zone-3")},
	}}
	for name, required := range map[string]*core.NodeSelector{"no selector": nil, "several terms": volumes} {
		for _, avoid := range [][]string{{"node-a", "node-b"}, {"node-a", "node-b", "node-c"}} {
			t.Run(fmt.Sprintf("%s, %d nodes", name, len(avoid)), func(t *testing.T) {
				before := required.DeepCopy()
				got := avoidNodes(required, avoid)
				if errs := invalidNodeFields(got); len(errs) > 0 {
					t.Fatal(errs.ToAggregate())
				}
				for _, node := range avoid {
					if !avoids(got, node) {
						t.Fatalf("a term does not exclude %s: %+v", node, got)
					}
				}
				if !reflect.DeepEqual(required, before) {
					t.Fatalf("the required nodes were changed in place: %+v", required)
				}
				if required == nil {
					return
				}
				if len(got.NodeSelectorTerms) != len(required.NodeSelectorTerms) {
					t.Fatalf("the terms changed: %+v", got)
				}
				for i, term := range required.NodeSelectorTerms {
					kept := got.NodeSelectorTerms[i]
					if !reflect.DeepEqual(kept.MatchExpressions, term.MatchExpressions) || !reflect.DeepEqual(kept.MatchFields[:len(term.MatchFields)], append([]core.NodeSelectorRequirement{}, term.MatchFields...)) {
						t.Fatalf("term %d lost a requirement: %+v", i, kept)
					}
				}
			})
		}
	}
}

// A run goes on when its stream server moves a second time: the server's new Job keeps off both nodes.
func TestARunWhoseServerMovesTwiceGoesOn(t *testing.T) {
	e, step := streamingCapture(t)
	placed(t, e, step, "", e.now)
	for _, next := range []string{"node-b", "node-c"} {
		e.now = e.now.Add(DefaultPlacementDeadline + time.Second)
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
		if s := e.status(); s.Phase != PhaseRunning {
			t.Fatalf("the run ended: %+v", s)
		}
		placed(t, e, streamJobName(e.get()), next, e.now)
	}
	if nodes := serverAffinity(t, e); !avoids(nodes, "node-a") || !avoids(nodes, "node-b") {
		t.Fatalf("the server may land on a node it left: %+v", nodes)
	}
}

// A step Pod that finds no room on its stream server's node waits there with no end: its required Pod affinity keeps
// it off every other node and the cluster autoscaler from adding one for it. Once it waited for the placement deadline,
// the coordinator moves the server, which has served no step yet, off that node; the step Pod follows it wherever it
// lands, a new node the autoscaler adds for it among them.
func TestAStepWithNoRoomBesideItsStreamServerMovesTheServer(t *testing.T) {
	e, step := streamingCapture(t)
	placed(t, e, step, "", e.now)
	e.now = e.now.Add(DefaultPlacementDeadline - time.Second)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s := e.status(); s.Phase != PhaseRunning || len(s.AvoidedNodes) != 0 {
		t.Fatalf("the server moved before the placement deadline: %+v", s)
	}
	e.now = e.now.Add(2 * time.Second)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if s.Phase != PhaseRunning || !slices.Equal(s.AvoidedNodes, []string{"node-a"}) || !strings.Contains(s.Message, "node-a") {
		t.Fatalf("the server did not move: %+v", s)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if nodes := serverAffinity(t, e); !avoids(nodes, "node-a") {
		t.Fatalf("the new server may land on node-a again: %+v", nodes)
	}
	// the step's Job stays: its waiting Pod follows the new server
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), step, metav1.GetOptions{}); err != nil {
		t.Fatalf("the step's Job went with the server: %v", err)
	}
	if s := e.status(); s.Phase != PhaseRunning || s.Steps[0].State != StepReleased {
		t.Fatalf("the run does not go on: %+v", s)
	}
}

// A server keeps the run's required nodes when it moves: it avoids the nodes it left within the nodes its volumes
// allow.
func TestAMovedServerKeepsItsRequiredNodes(t *testing.T) {
	required := &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{
		{MatchExpressions: []core.NodeSelectorRequirement{{Key: core.LabelTopologyZone, Operator: core.NodeSelectorOpIn, Values: []string{"zone-1"}}}},
		{MatchExpressions: []core.NodeSelectorRequirement{{Key: core.LabelTopologyZone, Operator: core.NodeSelectorOpIn, Values: []string{"zone-2"}}}},
	}}
	job, err := StreamJob{
		Namespace: "shop", Name: "s", Owner: metav1.OwnerReference{UID: "u"}, PlatformImage: "r/y@sha256:" + strings.Repeat("c", 64), Broker: "http://b",
		DataSet: "orders", Backup: "b", Compression: []byte(`{}`), RunVolumeClaim: "v", Deadline: time.Hour,
		RequiredNodes: required, AvoidNodes: []string{"node-a", "node-b"},
	}.Build()
	if err != nil {
		t.Fatal(err)
	}
	nodes := job.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if len(nodes.NodeSelectorTerms) != 2 || !avoids(nodes, "node-a") || !avoids(nodes, "node-b") ||
		nodes.NodeSelectorTerms[1].MatchExpressions[0].Values[0] != "zone-2" {
		t.Fatalf("%+v", nodes)
	}
	if required.NodeSelectorTerms[0].MatchFields != nil {
		t.Fatal("the required nodes were changed in place")
	}
}

// A server moves at most MaxServerMoves times; a step that still finds no room beside it then fails the run as
// Unschedulable with the scheduler's words, so the Backup ends and the next Backup of its data set starts.
func TestAStepThatFindsNoRoomAfterEveryMoveFailsTheRun(t *testing.T) {
	e, step := streamingCapture(t)
	placed(t, e, step, "", e.now)
	for i := range MaxServerMoves {
		e.now = e.now.Add(DefaultPlacementDeadline + time.Second)
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
		node := "node-" + string(rune('b'+i))
		placed(t, e, streamJobName(e.get()), node, e.now)
	}
	if s := e.status(); s.Phase != PhaseRunning || len(s.AvoidedNodes) != MaxServerMoves {
		t.Fatalf("%+v", s)
	}
	e.now = e.now.Add(DefaultPlacementDeadline + time.Second)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if s.Phase != PhaseFailed || s.Reason != string(failure.Unschedulable) || !strings.Contains(s.Message, noRoom) || !strings.Contains(s.Message, "node-d") {
		t.Fatalf("%+v", s)
	}
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), streamJobName(e.get()), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the failed run's server stays: %v", err)
	}
}

// A server that already served a step of the run holds that step's records, so it never moves: a later step that finds
// no room beside it fails the run once the placement deadline passed.
func TestAServerThatServedAStepDoesNotMove(t *testing.T) {
	e, step := streamingCapture(t)
	ran := placed(t, e, step, "node-a", e.now)
	ran.Status.Phase = core.PodSucceeded
	if _, err := e.kube.CoreV1().Pods("shop").UpdateStatus(t.Context(), ran, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// the next step's Pod waits beside the server
	placed(t, e, step, "", e.now)
	e.now = e.now.Add(DefaultPlacementDeadline + time.Second)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if s.Phase != PhaseFailed || s.Reason != string(failure.Unschedulable) || len(s.AvoidedNodes) != 0 || !strings.Contains(s.Message, "node-a") {
		t.Fatalf("%+v", s)
	}
}

// A stream server that itself finds no node within the placement deadline fails the run as Unschedulable.
func TestAServerThatFindsNoNodeFailsTheRun(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	placed(t, e, streamJobName(e.get()), "", e.now)
	e.now = e.now.Add(DefaultPlacementDeadline + time.Second)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s := e.status(); s.Phase != PhaseFailed || s.Reason != string(failure.Unschedulable) || !strings.Contains(s.Message, noRoom) {
		t.Fatalf("%+v", s)
	}
}

// The coordinator's placement deadline replaces the default.
func TestThePlacementDeadlineIsTheRunnersOwn(t *testing.T) {
	e, step := streamingCapture(t)
	placed(t, e, step, "", e.now)
	e.now = e.now.Add(2 * time.Minute)
	r := e.runner()
	r.PlacementDeadline = time.Minute
	if err := r.Reconcile(t.Context(), e.get()); err != nil {
		t.Fatal(err)
	}
	if s := e.status(); len(s.AvoidedNodes) != 1 {
		t.Fatalf("%+v", s)
	}
}

// A Backup can never stay Running without end: past the bound of all its steps' deadlines and their inputs' waits it
// fails as Timeout, whatever kept it, so the next Backup of its data set starts.
func TestARunPastItsOwnDeadlineFails(t *testing.T) {
	e, _ := streamingCapture(t)
	e.now = e.now.Add(5*time.Hour + time.Second)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if s.Phase != PhaseFailed || s.Reason != string(failure.Timeout) || !strings.Contains(s.Message, "5h0m0s") {
		t.Fatalf("%+v", s)
	}
}

// A waiting Pod's attempt says why it waits: the scheduler's reason and words.
func TestAnUnschedulablePodsAttemptSaysWhy(t *testing.T) {
	pod := core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Status: core.PodStatus{Phase: core.PodPending, Conditions: []core.PodCondition{
		{Type: core.PodScheduled, Status: core.ConditionFalse, Reason: core.PodReasonUnschedulable, Message: noRoom},
	}}}
	if a := attemptOf(pod); a.Reason != core.PodReasonUnschedulable || a.Message != noRoom || a.Node != "" {
		t.Fatalf("%+v", a)
	}
}

// A restore test's fetch serves its steps, which run on its node: a step that finds no room there moves the fetch off
// that node as a capture's server moves, and the Restore records the node it avoids.
func TestARestoreStepWithNoRoomBesideItsFetchMovesTheFetch(t *testing.T) {
	d := newDrill(t)
	pod := d.fetched()
	fetch := shortName(string(d.restore.GetUID()), fetchStep)
	job, err := d.e.kube.BatchV1().Jobs("shop").Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// the completed fetch's Pod serves on node-a
	served, err := d.e.kube.CoreV1().Pods("shop").Get(t.Context(), fetch+"-pod", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	served.Spec.NodeName = "node-a"
	served.Status.Phase = core.PodRunning
	served.Status.Conditions = []core.PodCondition{{Type: core.PodScheduled, Status: core.ConditionTrue, LastTransitionTime: metav1.NewTime(d.e.now)}}
	if _, err := d.e.kube.CoreV1().Pods("shop").Update(t.Context(), served, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = nil
	if _, err := d.e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	serviceUp(t, pod)
	d.update(pod)
	for range 2 {
		if err := d.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	placed(t, d.e, shortName(string(d.restore.GetUID()), "r1"), "", d.e.now)
	d.e.now = d.e.now.Add(DefaultPlacementDeadline + time.Second)
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := d.status()
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); s.Phase == api.Failed || !slices.Equal(s.AvoidedNodes, []string{"node-a"}) {
		t.Fatalf("%+v %+v", s, c)
	}
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	moved, err := d.e.kube.BatchV1().Jobs("shop").Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a := moved.Spec.Template.Spec.Affinity; a == nil || a.NodeAffinity == nil || !avoids(a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution, "node-a") {
		t.Fatalf("the new fetch may land on node-a again: %+v", a)
	}
}

// A restore test goes on when its fetch moves a second time: the fetch's new Job keeps off both nodes.
func TestARestoreWhoseFetchMovesTwiceGoesOn(t *testing.T) {
	d := newDrill(t)
	pod := d.fetched()
	fetch := shortName(string(d.restore.GetUID()), fetchStep)
	jobs, pods := d.e.kube.BatchV1().Jobs("shop"), d.e.kube.CoreV1().Pods("shop")
	// the completed fetch's Pod serves on node-a
	server, err := pods.Get(t.Context(), fetch+"-pod", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	server.Spec.NodeName = "node-a"
	server.Status.Phase = core.PodRunning
	server.Status.Conditions = []core.PodCondition{{Type: core.PodScheduled, Status: core.ConditionTrue, LastTransitionTime: metav1.NewTime(d.e.now)}}
	if _, err := pods.Update(t.Context(), server, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = nil
	if _, err := jobs.UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	serviceUp(t, pod)
	d.update(pod)
	for range 2 {
		if err := d.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	placed(t, d.e, shortName(string(d.restore.GetUID()), "r1"), "", d.e.now)
	for _, next := range []string{"node-b", "node-c"} {
		d.e.now = d.e.now.Add(DefaultPlacementDeadline + time.Second)
		if err := d.reconcile(); err != nil {
			t.Fatal(err)
		}
		// the fake client removes no Pod with its Job
		if err := pods.Delete(t.Context(), server.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := d.reconcile(); err != nil {
			t.Fatal(err)
		}
		if s := d.status(); s.Phase == api.Failed {
			t.Fatalf("the restore ended: %+v %+v", s, meta.FindStatusCondition(s.Conditions, Succeeded))
		}
		server = placed(t, d.e, fetch, next, d.e.now)
	}
	moved, err := jobs.Get(t.Context(), fetch, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a := moved.Spec.Template.Spec.Affinity; a == nil || a.NodeAffinity == nil ||
		!avoids(a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution, "node-a") || !avoids(a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution, "node-b") {
		t.Fatalf("the fetch may land on a node it left: %+v", a)
	}
}
