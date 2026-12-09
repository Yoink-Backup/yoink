package offline

import (
	"context"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

var pointA, pointB = "sha256:" + strings.Repeat("a", 64), "sha256:" + strings.Repeat("b", 64)

// dataRig is the fresh example plan's run with its target as a fake API server, whose Restores end in outcome.
type dataRig struct {
	e       *switchover.Engine
	client  *dynamicfake.FakeDynamicClient
	created []string
	deleted []string
	imports map[string]*unstructured.Unstructured
	secrets map[string]*unstructured.Unstructured
	asked   []string
}

func newDataRig(t *testing.T, outcome map[string]string) *dataRig {
	t.Helper()
	b, err := switchover.Load([]string{"../switchover/testdata/fresh/plan.yaml", "../switchover/testdata/actions.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	master := strings.Repeat("m", 64)
	for name, text := range map[string]string{
		"target": "server=https://target.example.com\ntoken=t\n",
		"reader": "access_key=reader-key\nsecret_key=reader-secret\n",
		"master": "master=" + master + "\n",
	} {
		if err := writeText(dir+"/"+name, text); err != nil {
			t.Fatal(err)
		}
	}
	e, err := switchover.Open(switchover.Options{Bundle: b, Dir: t.TempDir(), Bind: map[string]string{
		"targetApi": dir + "/target", "repositoryReader": dir + "/reader", "restoreMaster": dir + "/master"}})
	if err != nil {
		t.Fatal(err)
	}
	r := &dataRig{e: e, imports: map[string]*unstructured.Unstructured{}, secrets: map[string]*unstructured.Unstructured{}}
	r.client = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		restores: "RestoreList", api.Imports: "ClusterBackupImportList", secrets: "SecretList"})
	r.client.PrependReactor("create", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		obj := a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		r.created = append(r.created, obj.GetKind()+" "+obj.GetNamespace()+"/"+obj.GetName())
		switch obj.GetKind() {
		case "Restore":
			from, _, _ := unstructured.NestedString(obj.Object, "spec", "import", "dataSet")
			_ = unstructured.SetNestedField(obj.Object, outcome[from], "status", "phase")
		case "ClusterBackupImport":
			r.imports[obj.GetName()] = obj.DeepCopy()
		case "Secret":
			r.secrets[obj.GetName()] = obj.DeepCopy()
		}
		return false, nil, nil
	})
	r.client.PrependReactor("delete", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		d := a.(k8stesting.DeleteAction)
		r.deleted = append(r.deleted, d.GetResource().Resource+" "+d.GetNamespace()+"/"+d.GetName())
		return false, nil, nil
	})
	return r
}

func (r *dataRig) steps(t *testing.T) *SwitchoverSteps {
	return &SwitchoverSteps{
		Env: &Env{Now: func() time.Time { return time.Date(2027, 1, 14, 9, 0, 0, 0, time.UTC) }},
		Dynamic: func(k map[string]string) (dynamic.Interface, error) {
			if k["server"] != "https://target.example.com" {
				t.Fatalf("the data step spoke to %s", k["server"])
			}
			return r.client, nil
		},
		PointID: func(_ context.Context, cluster, dataSet, run string) (string, error) {
			r.asked = append(r.asked, cluster+" "+dataSet+" "+run)
			if dataSet == "shop/orders" {
				return pointA, nil
			}
			return pointB, nil
		},
		PollInterval: time.Millisecond,
	}
}

func (r *dataRig) run(t *testing.T, steps *SwitchoverSteps) (*switchover.StepRecord, error) {
	t.Helper()
	s := r.e.Bundle().Plan.Spec.Phases.Restore.Steps[2]
	if s.Type != "data" {
		t.Fatalf("step %s is a %s", s.Name, s.Type)
	}
	rec := &switchover.StepRecord{}
	return rec, steps.RunStep(context.Background(), r.e, switchover.StepRef{Phase: "restore", Step: s.Name}, s, rec)
}

// A data step makes an import in the target that lists every pair with the reader's credential and the source
// namespaces' keys only, restores each pair's newest point into the target's store through it, and removes the
// import and its Secrets when it ends.
func TestADataStepRestoresEachPairThroughAnImportAndRemovesIt(t *testing.T) {
	r := newDataRig(t, map[string]string{"shop/orders": "Succeeded", "shop/images": "Succeeded"})
	rec, err := r.run(t, r.steps(t))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(r.asked, ",") != "cluster-a shop/orders ,cluster-a shop/images " {
		t.Fatalf("asked for the points %v", r.asked)
	}
	var imp *unstructured.Unstructured
	for _, obj := range r.imports {
		imp = obj
	}
	if len(r.imports) != 1 {
		t.Fatalf("imports %v", r.created)
	}
	spec := imp.Object["spec"].(map[string]any)
	if spec["sourceCluster"] != "cluster-a" || len(spec["repositories"].([]any)) != 2 || len(spec["dataSets"].([]any)) != 2 ||
		spec["expires"] != "2027-01-15T08:00:00Z" {
		t.Fatalf("the import %v", spec)
	}
	creds := r.secrets[spec["credentialsRef"].(map[string]any)["name"].(string)]
	if creds == nil || creds.GetNamespace() != "yoink" || creds.Object["stringData"].(map[string]any)["access_key"] != "reader-key" {
		t.Fatalf("the credentials %v", creds)
	}
	keys := r.secrets[spec["keysRef"].(map[string]any)["name"].(string)].Object["stringData"].(map[string]any)
	want, _ := repository.NamespaceIdentity([]byte(strings.Repeat("m", 64)), "cluster-a", "shop")
	if len(keys) != 1 || keys["shop"] != want.String() {
		t.Fatalf("the keys hold %d namespaces", len(keys))
	}
	if _, err := age.ParseX25519Identity(keys["shop"].(string)); err != nil {
		t.Fatal(err)
	}
	made := 0
	for _, c := range r.created {
		if strings.HasPrefix(c, "Restore shop/") {
			made++
		}
	}
	live, err := r.client.Resource(restores).Namespace("shop").List(context.Background(), metav1.ListOptions{})
	if err != nil || made != 2 || len(live.Items) != 2 {
		t.Fatalf("restores %v: %v", r.created, err)
	}
	for _, item := range live.Items {
		point, _, _ := unstructured.NestedString(item.Object, "spec", "import", "point")
		from, _, _ := unstructured.NestedString(item.Object, "spec", "import", "dataSet")
		mode, _, _ := unstructured.NestedString(item.Object, "spec", "mode")
		if mode != "into" || (from == "shop/orders") != (point == pointA) {
			t.Fatalf("the Restore %s: %v", item.GetName(), item.Object["spec"])
		}
	}
	if !strings.HasPrefix(rec.Outputs["shop/orders"], "Succeeded shop/") {
		t.Fatalf("outputs %v", rec.Outputs)
	}
	removed := strings.Join(r.deleted, ",")
	if !strings.Contains(removed, "clusterbackupimports /"+imp.GetName()) || !strings.Contains(removed, "secrets yoink/"+imp.GetName()+"-reader") ||
		!strings.Contains(removed, "secrets yoink/"+imp.GetName()+"-keys") {
		t.Fatalf("removed %v", r.deleted)
	}
	if _, err := r.client.Resource(restores).Namespace("shop").Get(context.Background(), live.Items[0].GetName(), metav1.GetOptions{}); err != nil {
		t.Fatal("the Restores stay as the records of the run")
	}
}

// A Restore that fails fails the step after every pair ran, naming it; the import is removed all the same.
func TestADataStepFailsOnAFailedRestoreAndStillRemovesTheImport(t *testing.T) {
	r := newDataRig(t, map[string]string{"shop/orders": "Failed", "shop/images": "Succeeded"})
	_, err := r.run(t, r.steps(t))
	if err == nil || !strings.Contains(err.Error(), "1 of 2 restores") || !strings.Contains(err.Error(), "shop/orders") {
		t.Fatalf("a failed Restore: %v", err)
	}
	if !strings.Contains(strings.Join(r.deleted, ","), "clusterbackupimports") {
		t.Fatalf("the import stayed: %v", r.deleted)
	}
}

// point final takes the run's final points, by run, and refuses a pair whose final point the run has not taken.
func TestADataStepOfTheFinalPointsTakesTheRunsFinalPoints(t *testing.T) {
	r := newDataRig(t, map[string]string{"shop/orders": "Succeeded", "shop/images": "Succeeded"})
	r.e.Bundle().Plan.Spec.Data.Defaults.Point = "final"
	r.e.Journal.Source.Points = map[string]string{"shop/orders": "20270114t0850z"}
	if _, err := r.run(t, r.steps(t)); err == nil || !strings.Contains(err.Error(), "no final point of shop/images") {
		t.Fatalf("a missing final point: %v", err)
	}
	r.e.Journal.Source.Points["shop/images"] = "20270114t0851z"
	r.asked = nil
	if _, err := r.run(t, r.steps(t)); err != nil {
		t.Fatal(err)
	}
	if strings.Join(r.asked, ",") != "cluster-a shop/orders 20270114t0850z,cluster-a shop/images 20270114t0851z" {
		t.Fatalf("asked for %v", r.asked)
	}
}

// A data step's objects keep their suffix whatever the run's and the step's names, so its Restores never collide.
func TestObjectNamesKeepTheirSuffix(t *testing.T) {
	long := strings.Repeat("x", 80)
	a, b := objectName(long, "data", "1"), objectName(long, "data", "2")
	if a == b || len(a) > 63 || !strings.HasSuffix(a, "-1") {
		t.Fatalf("%s %s", a, b)
	}
	if got := objectName("Run_A", "Data", ""); got != "run-a-data" {
		t.Fatal(got)
	}
}

func TestResumedDataStepReportsThePointOfEachExistingRestore(t *testing.T) {
	r := newDataRig(t, map[string]string{"shop/orders": "Succeeded", "shop/images": "Succeeded"})
	first, err := r.run(t, r.steps(t))
	if err != nil {
		t.Fatal(err)
	}
	steps := r.steps(t)
	lookups := 0
	steps.PointID = func(context.Context, string, string, string) (string, error) {
		lookups++
		return "sha256:" + strings.Repeat("c", 64), nil
	}
	resumed, err := r.run(t, steps)
	if err != nil {
		t.Fatal(err)
	}
	for dataSet, original := range first.Outputs {
		if got := resumed.Outputs[dataSet]; got != original {
			t.Errorf("%s: resumed evidence %q differs from original %q", dataSet, got, original)
		}
	}
	if lookups != 0 {
		t.Errorf("looked up %d new points for existing Restores", lookups)
	}
	// If only one Restore exists, the missing pair still selects its newest point.
	step := r.e.Bundle().Plan.Spec.Phases.Restore.Steps[2]
	name := objectName(r.e.Journal.ID, step.Name, "2")
	if err := r.client.Resource(restores).Namespace("shop").Delete(t.Context(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	mixed, err := r.run(t, steps)
	if err != nil || lookups != 1 || mixed.Outputs["shop/orders"] != first.Outputs["shop/orders"] ||
		!strings.HasSuffix(mixed.Outputs["shop/images"], "sha256:"+strings.Repeat("c", 64)) {
		t.Fatalf("partially resumed: %v, lookups %d, evidence %v", err, lookups, mixed.Outputs)
	}
}

func TestResumedDataStepRefusesAnotherStepsRestore(t *testing.T) {
	r := newDataRig(t, map[string]string{"shop/orders": "Succeeded", "shop/images": "Succeeded"})
	if _, err := r.run(t, r.steps(t)); err != nil {
		t.Fatal(err)
	}
	s := r.e.Bundle().Plan.Spec.Phases.Restore.Steps[2]
	client := r.client.Resource(restores).Namespace("shop")
	obj, err := client.Get(t.Context(), objectName(r.e.Journal.ID, s.Name, "1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(obj.Object, "another step", "spec", "reason"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Update(t.Context(), obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	rec, err := r.run(t, r.steps(t))
	if err == nil || !strings.Contains(err.Error(), obj.GetName()) || len(rec.Outputs) != 0 {
		t.Fatalf("resume with another step's Restore: %v, evidence %v", err, rec.Outputs)
	}
}

// A data step that runs again (a resume, or --resolve <step>=redo) replaces the Restores of its own run that ended
// without success, since a Restore never runs twice, and keeps the ones that succeeded (exercise 3: the redo reused the
// failed Restore by name and failed at once).
func TestADataStepRunAgainReplacesItsFailedRestoresAndKeepsTheSucceededOnes(t *testing.T) {
	outcome := map[string]string{"shop/orders": "Failed", "shop/images": "Succeeded"}
	r := newDataRig(t, outcome)
	if _, err := r.run(t, r.steps(t)); err == nil {
		t.Fatal("the first attempt passed")
	}
	outcome["shop/orders"] = "Succeeded"
	r.created, r.deleted = nil, nil
	rec, err := r.run(t, r.steps(t))
	if err != nil {
		t.Fatalf("the step run again: %v", err)
	}
	var restoresMade, restoresRemoved []string
	for _, c := range r.created {
		if strings.HasPrefix(c, "Restore ") {
			restoresMade = append(restoresMade, c)
		}
	}
	for _, d := range r.deleted {
		if strings.HasPrefix(d, "restores ") {
			restoresRemoved = append(restoresRemoved, d)
		}
	}
	// the failed one is removed and made anew with the point its first attempt pinned, the succeeded one stays as it was
	if len(restoresRemoved) != 1 || len(restoresMade) != 1 ||
		strings.TrimPrefix(restoresMade[0], "Restore ") != strings.TrimPrefix(restoresRemoved[0], "restores ") {
		t.Fatalf("made %v, removed %v", restoresMade, restoresRemoved)
	}
	if !strings.HasPrefix(rec.Outputs["shop/orders"], "Succeeded ") || !strings.HasPrefix(rec.Outputs["shop/images"], "Succeeded ") {
		t.Fatalf("outputs %v", rec.Outputs)
	}
}

// A failed Restore of the step's name that another run or a person made is never replaced: the step fails naming it.
func TestADataStepNeverReplacesARestoreOfAnotherRun(t *testing.T) {
	r := newDataRig(t, map[string]string{"shop/orders": "Succeeded", "shop/images": "Succeeded"})
	name := objectName(r.e.Journal.ID, r.e.Bundle().Plan.Spec.Phases.Restore.Steps[2].Name, "1")
	other := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1alpha2", "kind": "Restore",
		"metadata": map[string]any{"name": name, "namespace": "shop"},
		"status":   map[string]any{"phase": "Failed"},
	}}
	if _, err := r.client.Resource(restores).Namespace("shop").Create(context.Background(), other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err := r.run(t, r.steps(t))
	if err == nil || !strings.Contains(err.Error(), "differs from the request") || !strings.Contains(err.Error(), name) {
		t.Fatalf("another's Restore: %v", err)
	}
	for _, d := range r.deleted {
		if strings.HasPrefix(d, "restores ") {
			t.Fatalf("removed %v", r.deleted)
		}
	}
}
