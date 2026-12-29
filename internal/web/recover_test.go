package web

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	apps "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/online"
)

var storeGVR = schema.GroupVersionResource{Group: "postgresql.example", Version: "v1", Resource: "databases"}

// recoverCluster is a guardedCluster whose procedure recovers its Database while the Deployment writer, at two
// replicas, is stopped. Admission answers a dry run with the Restore's binding.
type recoverCluster struct {
	*guardedCluster
	// stuck keeps the writer's Pods running after it is scaled down.
	stuck bool
	// refused is what admission answers a new Restore with; lost what the real create returns after storing it.
	refused, lost error
	// patched runs after each patch of the writer.
	patched func()
}

func newRecoverCluster(t *testing.T) *recoverCluster {
	t.Helper()
	version := api.Group + "/v1alpha2"
	procedure := unstructuredOf(version, "ClusterBackupProcedure", "", "store-v1", map[string]any{"spec": map[string]any{
		"recover": map[string]any{"description": "rolls the store back to $(point.time); writes since then are lost",
			"stopped": []any{map[string]any{"kind": "Deployment", "name": "writer"}}},
		"actions": map[string]any{"recover": []any{map[string]any{"exec": []any{"restore"}}}},
	}})
	store := unstructuredOf("postgresql.example/v1", "Database", "shop", "orders", nil)
	store.SetUID("store-1")
	store.SetGeneration(1)
	c := &recoverCluster{guardedCluster: newGuardedCluster(t, procedure, store)}
	c.g.stopTimeout = 200 * time.Millisecond
	c.g.resourceOf = func(context.Context, kubernetes.Interface, string, string) metav1.APIResource {
		return metav1.APIResource{Name: "databases", Namespaced: true}
	}
	poll := online.StopPoll
	online.StopPoll = time.Millisecond
	t.Cleanup(func() { online.StopPoll = poll })
	two := int32(2)
	writer := &apps.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "writer"}, Spec: apps.DeploymentSpec{Replicas: &two}, Status: apps.DeploymentStatus{Replicas: 2}}
	if err := c.core.Tracker().Add(writer); err != nil {
		t.Fatal(err)
	}
	apply := k8stesting.ObjectReaction(c.core.Tracker())
	c.core.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		_, o, err := apply(a)
		if err != nil {
			return true, nil, err
		}
		d := o.(*apps.Deployment).DeepCopy()
		if !c.stuck || *d.Spec.Replicas > 0 {
			d.Status.Replicas = *d.Spec.Replicas
		}
		if err := c.core.Tracker().Update(apps.SchemeGroupVersion.WithResource("deployments"), d, "shop"); err != nil {
			return true, nil, err
		}
		if c.patched != nil {
			c.patched()
		}
		return true, d, nil
	})
	c.dyn.PrependReactor("create", "restores", func(a k8stesting.Action) (bool, runtime.Object, error) {
		create := a.(k8stesting.CreateActionImpl)
		object := create.GetObject().(*unstructured.Unstructured).DeepCopy()
		if c.refused != nil {
			return true, nil, c.refused
		}
		if len(create.CreateOptions.DryRun) > 0 {
			set, err := c.dyn.Tracker().Get(api.DataSets, "shop", "orders")
			if err != nil {
				return true, nil, err
			}
			current, err := c.dyn.Tracker().Get(storeGVR, "shop", "orders")
			if err != nil {
				return true, nil, err
			}
			registered, subject := set.(*unstructured.Unstructured), current.(*unstructured.Unstructured)
			auth := map[string]any{"cluster": "alpha", "requestedBy": "alice", "dataSetUID": string(registered.GetUID()), "dataSetGeneration": registered.GetGeneration(),
				"subjectUID": string(subject.GetUID()), "store": map[string]any{"apiVersion": "postgresql.example/v1", "kind": "Database", "name": "orders"}}
			_ = unstructured.SetNestedMap(object.Object, auth, "spec", "authorization")
			return true, object, nil
		}
		object.SetUID(types.UID("uid-" + object.GetName()))
		if err := c.dyn.Tracker().Create(api.Restores, object, "shop"); err != nil {
			return true, nil, err
		}
		if c.lost != nil {
			return true, nil, c.lost
		}
		return true, object, nil
	})
	return c
}

func (c *recoverCluster) writer(t *testing.T) *apps.Deployment {
	t.Helper()
	d, err := c.core.AppsV1().Deployments("shop").Get(t.Context(), "writer", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (c *recoverCluster) restores(t *testing.T) []unstructured.Unstructured {
	t.Helper()
	list, err := c.dyn.Resource(api.Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return list.Items
}

// end records how the only Restore ended, or that it runs.
func (c *recoverCluster) end(t *testing.T, phase, finalPoint string) {
	t.Helper()
	r := c.restores(t)[0]
	_ = unstructured.SetNestedMap(r.Object, map[string]any{"phase": phase, "finalPoint": finalPoint,
		"conditions": []any{map[string]any{"type": "Succeeded", "message": "outcome of the recover"}}}, "status")
	if err := c.dyn.Tracker().Update(api.Restores, &r, "shop"); err != nil {
		t.Fatal(err)
	}
}

var recoverArgs = map[string]any{"namespace": "shop", "dataSet": "orders", "point": guardedPoint}
var dataSetArgs = map[string]any{"namespace": "shop", "dataSet": "orders"}

func (c *recoverCluster) planRecovery(t *testing.T) map[string]any {
	t.Helper()
	plan := c.tool(t, "alice", "plan_recover", recoverArgs)
	if plan.failed() || plan.confirmation() == "" {
		t.Fatalf("plan: %s", plan.text())
	}
	c.dyn.ClearActions()
	c.core.ClearActions()
	return with(with(recoverArgs, "confirmation", plan.confirmation()), "reason", "the volume was lost")
}

func TestPlanRecoverOnlyReadsAndSaysWhatIsLost(t *testing.T) {
	c := newRecoverCluster(t)
	plan := c.tool(t, "alice", "plan_recover", recoverArgs)
	for _, want := range []string{"shop/orders", guardedPoint, "rolls the store back to 2026-11-27T12:00:00Z; writes since then are lost",
		"24h0m old", "stops Deployment writer (2 replicas)", "final point", "Show this plan to the person"} {
		if !strings.Contains(plan.text(), want) {
			t.Errorf("no %q in %s", want, plan.text())
		}
	}
	if plan.failed() || len(c.writes()) != 0 || len(c.restores(t)) != 0 || *c.writer(t).Spec.Replicas != 2 || strings.Contains(plan.text(), "skip") {
		t.Fatalf("%v %s", c.writes(), plan.text())
	}
}

func TestRecoverStopsTheWritersAndRequestsTheRestore(t *testing.T) {
	c := newRecoverCluster(t)
	got := c.tool(t, "alice", "recover", c.planRecovery(t))
	if got.failed() {
		t.Fatal(got.text())
	}
	restores := c.restores(t)
	if len(restores) != 1 || *c.writer(t).Spec.Replicas != 0 {
		t.Fatalf("%v %d", restores, *c.writer(t).Spec.Replicas)
	}
	spec, _, _ := unstructured.NestedMap(restores[0].Object, "spec")
	if spec["mode"] != api.ModeRecover || spec["reason"] != "the volume was lost" || spec["finalPoint"] != nil || spec["authorization"] == nil {
		t.Fatalf("%v", spec)
	}
	if kept := restores[0].GetAnnotations()[api.Key(api.StoppedWorkloads)]; kept != `[{"kind":"Deployment","name":"writer","replicas":2}]` {
		t.Fatalf("the Restore keeps the stopped writers: %q", kept)
	}
	if record := c.writer(t).Annotations[api.Key(api.StoppedForRecover)]; record != `{"restore":"`+restores[0].GetName()+`","replicas":2}` {
		t.Fatalf("the writer keeps why it was stopped: %q", record)
	}
	if !strings.Contains(got.text(), "recover_status") || !strings.Contains(got.text(), "finish_recover") {
		t.Errorf("it says what comes next: %s", got.text())
	}
	for _, token := range c.tokens {
		if token != "alice" {
			t.Fatalf("another credential: %v", c.tokens)
		}
	}
}

// change changes a namespaced object of the dynamic client.
func (c *recoverCluster) change(t *testing.T, gvr schema.GroupVersionResource, name string, change func(*unstructured.Unstructured)) {
	t.Helper()
	o, err := c.dyn.Resource(gvr).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	change(o)
	if err := c.dyn.Tracker().Update(gvr, o, "shop"); err != nil {
		t.Fatal(err)
	}
	c.dyn.ClearActions()
}

func TestRecoverRefusals(t *testing.T) {
	type args = map[string]any
	for _, tc := range []struct {
		name, token string
		change      func(t *testing.T, c *recoverCluster, a args) args
		want        string
	}{
		{"no confirmation", "alice", func(_ *testing.T, _ *recoverCluster, a args) args { return with(a, "confirmation", nil) }, "confirmation"},
		{"made-up confirmation", "alice", func(_ *testing.T, _ *recoverCluster, a args) args { return with(a, "confirmation", "e30.AAAA") }, "no confirmation of this console"},
		{"a preservation's", "alice", func(t *testing.T, c *recoverCluster, a args) args {
			return with(a, "confirmation", c.planPreservation(t)["confirmation"])
		}, "another action"},
		{"another caller's", "bob", nil, "another caller"},
		{"expired", "alice", func(_ *testing.T, c *recoverCluster, a args) args {
			c.clock = c.clock.Add(confirmationLifetime)
			return a
		}, "expired"},
		{"another point", "alice", func(_ *testing.T, _ *recoverCluster, a args) args {
			return with(a, "point", "sha256:"+strings.Repeat("6", 64))
		}, "another cluster, data set or point"},
		{"another cluster", "alice", func(_ *testing.T, c *recoverCluster, a args) args {
			c.g.cluster = "bravo"
			return a
		}, "another cluster, data set or point"},
		{"changed data set", "alice", func(t *testing.T, c *recoverCluster, a args) args {
			c.change(t, api.DataSets, "orders", func(o *unstructured.Unstructured) { o.SetGeneration(2) })
			return a
		}, "changed since the plan"},
		{"replaced data set", "alice", func(t *testing.T, c *recoverCluster, a args) args {
			c.change(t, api.DataSets, "orders", func(o *unstructured.Unstructured) { o.SetUID("set-2") })
			return a
		}, "changed since the plan"},
		{"changed store", "alice", func(t *testing.T, c *recoverCluster, a args) args {
			c.change(t, storeGVR, "orders", func(o *unstructured.Unstructured) { o.SetGeneration(2) })
			return a
		}, "changed since the plan"},
		{"replaced store", "alice", func(t *testing.T, c *recoverCluster, a args) args {
			c.change(t, storeGVR, "orders", func(o *unstructured.Unstructured) { o.SetUID("store-2") })
			return a
		}, "changed since the plan"},
		{"rescaled writer", "alice", func(t *testing.T, c *recoverCluster, a args) args {
			d := c.writer(t)
			three := int32(3)
			d.Spec.Replicas = &three
			if err := c.core.Tracker().Update(apps.SchemeGroupVersion.WithResource("deployments"), d, "shop"); err != nil {
				t.Fatal(err)
			}
			c.core.ClearActions()
			return a
		}, "changed since the plan"},
		{"missing reason", "alice", func(_ *testing.T, _ *recoverCluster, a args) args { return with(a, "reason", nil) }, "reason"},
		{"blank reason", "alice", func(_ *testing.T, _ *recoverCluster, a args) args { return with(a, "reason", " ") }, "reason"},
		{"no right to create restores", "alice", func(_ *testing.T, c *recoverCluster, a args) args {
			c.denied = []string{"create restores"}
			return a
		}, "may not create restores"},
		{"no right to stop the writer", "alice", func(_ *testing.T, c *recoverCluster, a args) args {
			c.denied = []string{"patch deployments"}
			return a
		}, "may not patch deployments"},
		{"admission refuses the caller", "alice", func(_ *testing.T, c *recoverCluster, a args) args {
			c.refused = apierrors.NewForbidden(api.Restores.GroupResource(), "x", errors.New("requires permission to update its subject"))
			return a
		}, "update its subject"},
		{"skipping the final point", "alice", func(_ *testing.T, _ *recoverCluster, a args) args { return with(a, "skipFinalPoint", "true") }, "skipFinalPoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRecoverCluster(t)
			a := c.planRecovery(t)
			if tc.change != nil {
				a = tc.change(t, c, a)
			}
			token := tc.token
			got := c.tool(t, token, "recover", a)
			if !got.failed() || !strings.Contains(got.text(), tc.want) || len(c.writes()) != 0 {
				t.Fatalf("want a refusal with %q: %s (writes %v)", tc.want, got.text(), c.writes())
			}
		})
	}
}

func TestARecoverConfirmationWorksOnce(t *testing.T) {
	c := newRecoverCluster(t)
	a := c.planRecovery(t)
	if got := c.tool(t, "alice", "recover", a); got.failed() {
		t.Fatal(got.text())
	}
	c.end(t, api.Succeeded, "")
	for _, replica := range []string{"the same replica", "another replica"} {
		if replica == "another replica" {
			other, err := newConfirmer(c.g.confirm.key)
			if err != nil {
				t.Fatal(err)
			}
			other.now = c.g.confirm.now
			c.g.confirm = other
		}
		c.dyn.ClearActions()
		c.core.ClearActions()
		if got := c.tool(t, "alice", "recover", a); !got.failed() || len(c.writes()) != 0 {
			t.Fatalf("%s: %s %v", replica, got.text(), c.writes())
		}
	}
}

func TestOneRecoverOfADataSetAtATime(t *testing.T) {
	c := newRecoverCluster(t)
	if got := c.tool(t, "alice", "recover", c.planRecovery(t)); got.failed() {
		t.Fatal(got.text())
	}
	c.end(t, api.Running, "")
	if got := c.tool(t, "alice", "plan_recover", recoverArgs); !got.failed() || !strings.Contains(got.text(), c.restores(t)[0].GetName()) || got.confirmation() != "" {
		t.Fatal(got.text())
	}
}

// Two confirmed recovers made from the same state name their Restore alike, so the API server takes one of them.
func TestARecoverThatLosesTheRaceLeavesTheWritersStopped(t *testing.T) {
	c := newRecoverCluster(t)
	a := c.planRecovery(t)
	c.lost = apierrors.NewAlreadyExists(api.Restores.GroupResource(), "x")
	got := c.tool(t, "alice", "recover", a)
	if !got.failed() || !strings.Contains(got.text(), "meanwhile") || *c.writer(t).Spec.Replicas != 0 {
		t.Fatalf("%s %d", got.text(), *c.writer(t).Spec.Replicas)
	}
}

// The connection drops once the writer is stopped: the recover the person confirmed goes on.
func TestARecoverGoesOnWhenTheConnectionDrops(t *testing.T) {
	c := newRecoverCluster(t)
	a := c.planRecovery(t)
	ctx, drop := context.WithCancel(t.Context())
	defer drop()
	c.patched = drop
	c.mcp(t, ctx, "alice", "tools/call", map[string]any{"name": "recover", "arguments": a})
	if ctx.Err() == nil || len(c.restores(t)) != 1 {
		t.Fatalf("%v %v", ctx.Err(), c.restores(t))
	}
}

// Pods that do not end in time leave the writer stopped and recorded. A console started afresh says so, and a new plan
// goes on with the replicas the writer ran with.
func TestAnInterruptedRecoverIsResumedFromTheCluster(t *testing.T) {
	c := newRecoverCluster(t)
	c.stuck = true
	got := c.tool(t, "alice", "recover", c.planRecovery(t))
	if !got.failed() || len(c.restores(t)) != 0 || *c.writer(t).Spec.Replicas != 0 || !strings.Contains(got.text(), "scale deployment/writer --replicas=2") {
		t.Fatalf("%s", got.text())
	}
	restarted, err := newConfirmer(nil)
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = c.g.confirm.now
	c.g = &guarded{cluster: c.g.cluster, clients: c.g.clients, confirm: restarted, stopTimeout: c.g.stopTimeout, resourceOf: c.g.resourceOf}
	status := c.tool(t, "alice", "recover_status", dataSetArgs)
	for _, want := range []string{"writer", "no Restore", "plan_recover", "scale deployment/writer --replicas=2"} {
		if !strings.Contains(status.text(), want) {
			t.Errorf("no %q in %s", want, status.text())
		}
	}
	c.stuck = false
	d := c.writer(t)
	d.Status.Replicas = 0
	if err := c.core.Tracker().Update(apps.SchemeGroupVersion.WithResource("deployments"), d, "shop"); err != nil {
		t.Fatal(err)
	}
	plan := c.tool(t, "alice", "plan_recover", recoverArgs)
	if !strings.Contains(plan.text(), "writer (2 replicas)") {
		t.Fatal(plan.text())
	}
	if got := c.tool(t, "alice", "recover", with(with(recoverArgs, "confirmation", plan.confirmation()), "reason", "again")); got.failed() {
		t.Fatal(got.text())
	}
	if kept := c.restores(t)[0].GetAnnotations()[api.Key(api.StoppedWorkloads)]; !strings.Contains(kept, `"replicas":2`) {
		t.Fatal(kept)
	}
}

func TestARejectedRestoreStartsTheWritersAgainAndAnUnknownOutcomeDoesNot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		replicas int32
	}{
		{"rejected", apierrors.NewForbidden(api.Restores.GroupResource(), "x", errors.New("denied")), 2},
		{"unknown", io.ErrUnexpectedEOF, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRecoverCluster(t)
			a := c.planRecovery(t)
			// refuse only the real create, once the writer is stopped
			c.patched = func() {
				c.patched = nil
				c.dyn.PrependReactor("create", "restores", func(x k8stesting.Action) (bool, runtime.Object, error) {
					if len(x.(k8stesting.CreateActionImpl).CreateOptions.DryRun) > 0 {
						return false, nil, nil
					}
					return true, nil, tc.err
				})
			}
			got := c.tool(t, "alice", "recover", a)
			if !got.failed() || *c.writer(t).Spec.Replicas != tc.replicas {
				t.Fatalf("%s %d", got.text(), *c.writer(t).Spec.Replicas)
			}
		})
	}
}

func TestRecoverStatusAndFinish(t *testing.T) {
	c := newRecoverCluster(t)
	if got := c.tool(t, "alice", "recover", c.planRecovery(t)); got.failed() {
		t.Fatal(got.text())
	}
	c.end(t, api.Running, "")
	c.core.ClearActions()
	c.dyn.ClearActions()
	if got := c.tool(t, "alice", "finish_recover", dataSetArgs); !got.failed() || !strings.Contains(got.text(), "runs") || len(c.writes()) != 0 {
		t.Fatalf("a running recover is not finished: %s", got.text())
	}
	c.end(t, api.Succeeded, "")
	status := c.tool(t, "alice", "recover_status", dataSetArgs)
	if !strings.Contains(status.text(), "finish_recover") || !strings.Contains(status.text(), "scale deployment/writer --replicas=2") || len(c.writes()) != 0 {
		t.Fatalf("%s %v", status.text(), c.writes())
	}
	for range 2 {
		if got := c.tool(t, "alice", "finish_recover", dataSetArgs); got.failed() {
			t.Fatal(got.text())
		}
	}
	if d := c.writer(t); *d.Spec.Replicas != 2 || d.Annotations[api.Key(api.StoppedForRecover)] != "" {
		t.Fatalf("%d %v", *d.Spec.Replicas, d.Annotations)
	}
	if !slices.Equal(c.writes(), []string{"patch deployments"}) {
		t.Fatalf("finishing twice starts once: %v", c.writes())
	}
}

func TestAFailedRecoverKeepsTheWritersStopped(t *testing.T) {
	c := newRecoverCluster(t)
	if got := c.tool(t, "alice", "recover", c.planRecovery(t)); got.failed() {
		t.Fatal(got.text())
	}
	final := "sha256:" + strings.Repeat("9", 64)
	c.end(t, api.Failed, final)
	status := c.tool(t, "alice", "recover_status", dataSetArgs)
	for _, want := range []string{"outcome of the recover", "stay stopped", "scale deployment/writer --replicas=2", final, "plan_recover"} {
		if !strings.Contains(status.text(), want) {
			t.Errorf("no %q in %s", want, status.text())
		}
	}
	if got := c.tool(t, "alice", "finish_recover", dataSetArgs); !got.failed() || *c.writer(t).Spec.Replicas != 0 {
		t.Fatal(got.text())
	}
}

// A writer stopped for another reason long after a recover passed is not started by it.
func TestFinishStartsOnlyWhatThisRecoverStopped(t *testing.T) {
	c := newRecoverCluster(t)
	if got := c.tool(t, "alice", "recover", c.planRecovery(t)); got.failed() {
		t.Fatal(got.text())
	}
	c.end(t, api.Succeeded, "")
	d := c.writer(t)
	d.Annotations = nil
	if err := c.core.Tracker().Update(apps.SchemeGroupVersion.WithResource("deployments"), d, "shop"); err != nil {
		t.Fatal(err)
	}
	if got := c.tool(t, "alice", "finish_recover", dataSetArgs); got.failed() || *c.writer(t).Spec.Replicas != 0 {
		t.Fatal(got.text())
	}
}

func TestTheRecoverToolsHaveNoWayAroundThePlan(t *testing.T) {
	c := newGuardedCluster(t)
	schemas := map[string][]string{}
	for _, tool := range c.mcp(t, t.Context(), "alice", "tools/list", nil).Result.Tools {
		for name := range tool.InputSchema.Properties {
			schemas[tool.Name] = append(schemas[tool.Name], name)
		}
		slices.Sort(schemas[tool.Name])
		if tool.Name == "recover" && !strings.Contains(tool.Description, "Show") {
			t.Error(tool.Description)
		}
	}
	if !slices.Equal(schemas["recover"], []string{"cluster", "confirmation", "dataSet", "namespace", "point", "reason"}) ||
		!slices.Equal(schemas["finish_recover"], []string{"cluster", "dataSet", "namespace"}) {
		t.Fatalf("%v", schemas)
	}
}

func TestTheRecoverFormPlansRecoversAndFinishes(t *testing.T) {
	c := newRecoverCluster(t)
	page := ordersPage()
	f := page.recoverForm(t.Context(), c.g, "alice", guardedPoint, "")
	if f.Gap != "" || !strings.Contains(strings.Join(f.Plan, "\n"), "writes since then are lost") || len(c.writes()) != 0 {
		t.Fatalf("%+v %v", f, c.writes())
	}
	if w := c.post(t, testOrigin, formFields(f)); w.Code != 303 || len(c.restores(t)) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	c.end(t, api.Running, "")
	running := page.recoverForm(t.Context(), c.g, "alice", guardedPoint, "")
	if len(running.Fields) != 0 || running.RunHref == "" {
		t.Fatalf("%+v", running)
	}
	c.end(t, api.Succeeded, "")
	finish := page.recoverForm(t.Context(), c.g, "alice", guardedPoint, "")
	if !finish.NoReason || finish.Button != "Start the stopped workloads" {
		t.Fatalf("%+v", finish)
	}
	fields := formFields(finish)
	fields.Del("reason")
	if w := c.post(t, "https://elsewhere.example", fields); w.Code != 403 || *c.writer(t).Spec.Replicas != 0 {
		t.Fatalf("%d", w.Code)
	}
	if w := c.post(t, testOrigin, fields); w.Code != 303 || *c.writer(t).Spec.Replicas != 2 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// A refused or unanswered create must not start the writers, nor claim success, when another request made the Restore.
func TestAnotherRequestsRestoreKeepsTheWritersStopped(t *testing.T) {
	for name, failure := range map[string]error{
		"refused":    apierrors.NewForbidden(api.Restores.GroupResource(), "x", errors.New("denied")),
		"unanswered": io.ErrUnexpectedEOF,
	} {
		t.Run(name, func(t *testing.T) {
			c := newRecoverCluster(t)
			a := c.planRecovery(t)
			c.patched = func() {
				c.patched = nil
				c.dyn.PrependReactor("create", "restores", func(x k8stesting.Action) (bool, runtime.Object, error) {
					create := x.(k8stesting.CreateActionImpl)
					if len(create.CreateOptions.DryRun) > 0 {
						return false, nil, nil
					}
					theirs := create.GetObject().(*unstructured.Unstructured).DeepCopy()
					_ = unstructured.SetNestedField(theirs.Object, "their reason", "spec", "reason")
					if err := c.dyn.Tracker().Create(api.Restores, theirs, "shop"); err != nil {
						t.Error(err)
					}
					return true, nil, failure
				})
			}
			got := c.tool(t, "alice", "recover", a)
			if !got.failed() || !strings.Contains(got.text(), "meanwhile") || *c.writer(t).Spec.Replicas != 0 {
				t.Fatalf("%s %d", got.text(), *c.writer(t).Spec.Replicas)
			}
		})
	}
}

// The command line can request two recovers; while either runs, nothing is started or planned.
func TestAnOlderRunningRecoverHoldsTheWriters(t *testing.T) {
	c := newRecoverCluster(t)
	if got := c.tool(t, "alice", "recover", c.planRecovery(t)); got.failed() {
		t.Fatal(got.text())
	}
	newer := c.restores(t)[0]
	older := newer.DeepCopy()
	newer.SetCreationTimestamp(metav1.NewTime(c.clock))
	if err := c.dyn.Tracker().Update(api.Restores, &newer, "shop"); err != nil {
		t.Fatal(err)
	}
	c.end(t, api.Succeeded, "")
	older.SetName("orders-by-hand")
	older.SetUID("by-hand")
	older.SetCreationTimestamp(metav1.NewTime(c.clock.Add(-time.Hour)))
	if err := c.dyn.Tracker().Create(api.Restores, older, "shop"); err != nil {
		t.Fatal(err)
	}
	if got := c.tool(t, "alice", "finish_recover", dataSetArgs); !got.failed() || *c.writer(t).Spec.Replicas != 0 {
		t.Fatal(got.text())
	}
	if got := c.tool(t, "alice", "plan_recover", recoverArgs); !got.failed() || !strings.Contains(got.text(), "orders-by-hand") {
		t.Fatal(got.text())
	}
}
