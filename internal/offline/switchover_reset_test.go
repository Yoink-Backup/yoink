package offline

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

type declaredDrillTarget struct{ err error }

func (d declaredDrillTarget) DrillTarget(context.Context, map[string]string, string, string) error {
	return d.err
}

// inAttempt reopens the rig's run as a rerun's second attempt, whose reset steps reset the pairs reset (none: no reset
// step ran yet), in a target whose drill-target declaration answers declared.
func (r *dataRig) inAttempt(t *testing.T, declared error, reset ...string) {
	t.Helper()
	dir := filepath.Dir(filepath.Dir(r.e.StepDir(switchover.StepRef{Phase: "restore", Step: "data"})))
	j, err := switchover.ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	j.Attempt = 2
	j.Phases = []switchover.PhaseRecord{{Name: "provision", State: switchover.Succeeded}}
	if len(reset) > 0 {
		outputs := map[string]string{}
		for _, from := range reset {
			outputs[from] = switchover.ResetDone
		}
		j.Phases = append(j.Phases, switchover.PhaseRecord{Name: "reset", State: switchover.Succeeded,
			Steps: []switchover.StepRecord{{Name: "stores", Type: "reset", State: switchover.Succeeded, Outputs: outputs}}})
	}
	raw, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, switchover.JournalFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	e, err := switchover.Open(switchover.Options{Bundle: r.e.Bundle(), Dir: dir, DrillTarget: declaredDrillTarget{declared}, Bind: r.bound})
	if err != nil {
		t.Fatal(err)
	}
	r.e = e
}

// held gives the target the restore hold over namespaces, the namespace shop with the released store servers of
// orders and images, the earlier attempt's Restores of both pairs and another run's, and Pods: an app, a store server
// the hold admits, one of a data set that waits, and one of the platform's accounts.
func (r *dataRig) held(t *testing.T, heldNamespaces string) {
	t.Helper()
	ctx := context.Background()
	objects := []struct {
		gvr schema.GroupVersionResource
		obj map[string]any
	}{
		{admissionBindings, map[string]any{"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicyBinding",
			"metadata": map[string]any{"name": "yoink-restore-hold"},
			"spec": map[string]any{"policyName": "yoink-restore-hold", "validationActions": []any{"Deny"},
				"paramRef": map[string]any{"name": "yoink-restore-hold", "namespace": "yoink"}}}},
		{configMapResource, map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "yoink-restore-hold", "namespace": "yoink"},
			"data": map[string]any{"namespaces": heldNamespaces, "podAccounts": "yoink-step,yoink-target",
				"storeServers": "shop/orders/StatefulSet/db,shop/images/Deployment/api", "waitingDataSets": "shop/images"}}},
		{namespaces, map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "shop",
			"annotations": map[string]any{api.AnnotationStoreServersReleased: "orders,images"}}}},
	}
	for name, from := range map[string]string{"run-data-1": "shop/orders", "run-data-2": "shop/images"} {
		objects = append(objects, struct {
			gvr schema.GroupVersionResource
			obj map[string]any
		}{restores, map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore",
			"metadata": map[string]any{"name": name, "namespace": "shop", "labels": map[string]any{labelSwitchoverRun: r.e.Journal.ID}},
			"spec":     map[string]any{"mode": "into", "import": map[string]any{"dataSet": from}}}})
	}
	objects = append(objects, struct {
		gvr schema.GroupVersionResource
		obj map[string]any
	}{restores, map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore",
		"metadata": map[string]any{"name": "other-run", "namespace": "shop", "labels": map[string]any{labelSwitchoverRun: "sw-other"}},
		"spec":     map[string]any{"mode": "into", "import": map[string]any{"dataSet": "shop/orders"}}}})
	for name, pod := range map[string]map[string]any{
		"app-1":   {},
		"db-0":    {"labels": map[string]any{labelStoreServer: "orders"}},
		"api-1":   {"labels": map[string]any{labelStoreServer: "images"}},
		"restore": {"account": "yoink-step"},
	} {
		meta := map[string]any{"name": name, "namespace": "shop", "uid": "uid-" + name}
		if l, ok := pod["labels"]; ok {
			meta["labels"] = l
		}
		spec := map[string]any{}
		if a, ok := pod["account"]; ok {
			spec["serviceAccountName"] = a
		}
		objects = append(objects, struct {
			gvr schema.GroupVersionResource
			obj map[string]any
		}{pods, map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": spec}})
	}
	for _, o := range objects {
		u := &unstructured.Unstructured{Object: o.obj}
		if _, err := r.client.Resource(o.gvr).Namespace(u.GetNamespace()).Create(ctx, u, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	r.created, r.deleted, r.events = nil, nil, nil
}

func (r *dataRig) reset(t *testing.T, steps *SwitchoverSteps, sel ...string) (*switchover.StepRecord, error) {
	t.Helper()
	s := v1alpha2.SwitchoverPlanStep{Name: "stores", Type: "reset", Select: sel}
	rec := &switchover.StepRecord{}
	return rec, steps.RunStep(context.Background(), r.e, switchover.StepRef{Phase: "reset", Step: s.Name}, s, rec)
}

// newResetRig is the data rig whose target also lists Pods, ConfigMaps and admission policy bindings.
func newResetRig(t *testing.T) *dataRig {
	return newDataRigWith(t, map[string]string{"shop/orders": "Succeeded", "shop/images": "Succeeded"}, map[schema.GroupVersionResource]string{
		pods: "PodList", configMapResource: "ConfigMapList", admissionBindings: "ValidatingAdmissionPolicyBindingList"})
}

// A reset step puts each selected pair's store back for the attempt's data step: the pair's store servers wait again,
// the run's Restores of the pair are removed, and the Pods the restore hold would not admit stop, while the store
// servers the hold admits, the platform's Pods and another run's Restores stay.
func TestAResetStepPutsTheHeldStoresBackForTheDataStep(t *testing.T) {
	r := newResetRig(t)
	r.inAttempt(t, nil)
	r.held(t, "shop")
	rec, err := r.reset(t, r.steps(t))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Outputs["shop/orders"] != switchover.ResetDone || rec.Outputs["shop/images"] != switchover.ResetDone {
		t.Fatalf("outputs %v", rec.Outputs)
	}
	deleted := strings.Join(r.deleted, ",")
	for _, want := range []string{"restores shop/run-data-1", "restores shop/run-data-2", "pods shop/app-1", "pods shop/api-1"} {
		if !strings.Contains(deleted, want) {
			t.Errorf("not deleted: %s (deleted %v)", want, r.deleted)
		}
	}
	for _, kept := range []string{"other-run", "db-0", "restore"} {
		if strings.Contains(deleted, "/"+kept) {
			t.Errorf("deleted %s (deleted %v)", kept, r.deleted)
		}
	}
	ns, err := r.client.Resource(namespaces).Get(context.Background(), "shop", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := ns.GetAnnotations()[api.AnnotationStoreServersReleased]; ok {
		t.Fatalf("the store servers stay released: %q", v)
	}
}

// A reset step changes nothing outside a rerun's attempt, in a target that declares itself no drill target, or while
// the restore hold does not keep every selected pair's namespace.
func TestAResetStepChangesNothingWithoutItsHoldInAnAttemptOfADrillTarget(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*testing.T, *dataRig)
		want    string
	}{
		"first attempt": {func(t *testing.T, r *dataRig) { r.held(t, "shop") }, "only in a rerun's attempt"},
		"no drill target": {func(t *testing.T, r *dataRig) {
			r.inAttempt(t, errDeclaredNone)
			r.held(t, "shop")
		}, "declares itself no drill target"},
		"no hold": {func(t *testing.T, r *dataRig) {
			r.inAttempt(t, nil)
			r.held(t, "shop")
			if err := r.client.Resource(admissionBindings).Delete(context.Background(), "yoink-restore-hold", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			r.deleted = nil
		}, "no ValidatingAdmissionPolicyBinding yoink-restore-hold"},
		"another namespace held": {func(t *testing.T, r *dataRig) {
			r.inAttempt(t, nil)
			r.held(t, "web")
		}, "the restore hold does not keep shop"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newResetRig(t)
			c.prepare(t, r)
			_, err := r.reset(t, r.steps(t))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if len(r.deleted) > 0 || slices.ContainsFunc(r.events, func(e string) bool { return strings.HasPrefix(e, "released") }) {
				t.Fatalf("a refused reset changed the target: deleted %v, events %v", r.deleted, r.events)
			}
		})
	}
}

// The data step of a rerun's attempt replaces what the stores of the pairs its attempt reset hold, and refuses a pair
// no reset step of the attempt reset.
func TestADataStepOfALaterAttemptReplacesOnlyWhatItsAttemptReset(t *testing.T) {
	r := newResetRig(t)
	r.inAttempt(t, nil, "shop/orders")
	if _, err := r.run(t, r.steps(t)); err == nil || !strings.Contains(err.Error(), "attempt 2 restores shop/images, which no reset step of the attempt reset") {
		t.Fatalf("a pair the attempt did not reset: %v", err)
	}
	if slices.ContainsFunc(r.created, func(c string) bool { return strings.HasPrefix(c, "Restore ") }) {
		t.Fatalf("a refused data step made Restores: %v", r.created)
	}
	r = newResetRig(t)
	r.inAttempt(t, nil, "shop/orders", "shop/images")
	if _, err := r.run(t, r.steps(t)); err != nil {
		t.Fatal(err)
	}
	live, err := r.client.Resource(restores).Namespace("shop").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(live.Items) != 2 {
		t.Fatalf("restores %v: %v", r.created, err)
	}
	for _, item := range live.Items {
		if replace, _, _ := unstructured.NestedBool(item.Object, "spec", "import", "replace"); !replace {
			t.Fatalf("the Restore %s replaces nothing: %v", item.GetName(), item.Object["spec"])
		}
	}
	// the first attempt's data step replaces nothing
	r = newResetRig(t)
	if _, err := r.run(t, r.steps(t)); err != nil {
		t.Fatal(err)
	}
	live, _ = r.client.Resource(restores).Namespace("shop").List(context.Background(), metav1.ListOptions{})
	for _, item := range live.Items {
		if _, set, _ := unstructured.NestedBool(item.Object, "spec", "import", "replace"); set {
			t.Fatalf("the first attempt's Restore %s replaces: %v", item.GetName(), item.Object["spec"])
		}
	}
}

var errDeclaredNone = errors.New("the target declares itself no drill target")

// The status of a rerun's run names each earlier attempt, how it ended and whether its undo is complete, before the
// current attempt's phases.
func TestTheStatusNamesTheEarlierAttempts(t *testing.T) {
	dir := t.TempDir()
	closed := time.Date(2027, 1, 14, 9, 0, 0, 0, time.UTC)
	j := switchover.Journal{Version: 1, ID: "sw-1", Mode: "fresh", Outcome: switchover.Running, Attempt: 3, Attempts: []switchover.AttemptRecord{
		{Attempt: 1, Outcome: switchover.Failed, Closed: closed, Undone: true},
		{Attempt: 2, Outcome: switchover.Succeeded, Closed: closed.Add(time.Hour)},
	}, Phases: []switchover.PhaseRecord{{Name: "provision", State: switchover.Succeeded}, {Name: "reset", State: switchover.Running}}}
	raw, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, switchover.JournalFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := (&Env{Out: &out, Err: io.Discard}).switchoverCommand(context.Background(), []string{"status", "--in", dir}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"attempt 1: Failed, closed 2027-01-14T09:00:00Z, undone\n",
		"attempt 2: Succeeded, closed 2027-01-14T10:00:00Z, its undo incomplete\nattempt 3:\nprovision: Succeeded\nreset: Running\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the status lacks %q:\n%s", want, out.String())
		}
	}
}
