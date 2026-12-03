package offline

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// A backup step asks the source for a Backup of each data set with the person's binding, waits until each is sealed,
// records the points, and with final the run's final points; a Backup that fails fails the step.
func TestABackupStepAsksTheSourceAndRecordsTheFinalPoints(t *testing.T) {
	b, err := switchover.Load([]string{"../switchover/testdata/adopt/plan.yaml", "../switchover/testdata/actions.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	keys := t.TempDir() + "/source.keys"
	if err := writeText(keys, "server=https://source.example.com\ntoken=t\n"); err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []string{"Succeeded", "Failed"} {
		e, err := switchover.Open(switchover.Options{Bundle: b, Dir: t.TempDir(), Bind: map[string]string{"sourceApi": keys}})
		if err != nil {
			t.Fatal(err)
		}
		scheme := runtime.NewScheme()
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{backups: "BackupList"})
		var asked []string
		client.PrependReactor("create", "backups", func(a k8stesting.Action) (bool, runtime.Object, error) {
			obj := a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
			asked = append(asked, obj.GetNamespace()+"/"+obj.GetName())
			_ = unstructured.SetNestedField(obj.Object, outcome, "status", "phase")
			_ = unstructured.SetNestedField(obj.Object, "20270114t0920"+obj.GetNamespace()[:1]+"z", "status", "point", "run")
			return false, nil, nil
		})
		r := &SwitchoverSteps{Dynamic: func(k map[string]string) (dynamic.Interface, error) {
			if k["server"] != "https://source.example.com" {
				t.Fatalf("asked %s", k["server"])
			}
			return client, nil
		}, PollInterval: time.Millisecond}
		s := b.Plan.Spec.Phases.Freeze.Steps[1]
		rec := &switchover.StepRecord{}
		err = r.RunStep(context.Background(), e, switchover.StepRef{Phase: "freeze", Step: s.Name}, s, rec)
		if outcome == "Failed" {
			if err == nil || !strings.Contains(err.Error(), "ended Failed") {
				t.Fatalf("a failed Backup: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(asked) != 2 || !strings.HasPrefix(asked[0], "cluster-state/"+e.Journal.ID) {
			t.Fatalf("asked %v", asked)
		}
		if e.Journal.Source.Points["search/index-volume"] != "20270114t0920sz" || rec.Outputs["cluster-state/cluster-state"] != "20270114t0920cz" {
			t.Fatalf("points %v, outputs %v", e.Journal.Source.Points, rec.Outputs)
		}
		ref := switchover.StepRef{Phase: "freeze", Step: s.Name}
		if err := r.RunStep(t.Context(), e, ref, s, &switchover.StepRecord{}); err != nil {
			t.Fatalf("resume with the original Backups: %v", err)
		}
		// A replacement Backup can occupy the same name when the operator resumes.
		ns, name, _ := strings.Cut(asked[0], "/")
		resource := client.Resource(backups).Namespace(ns)
		replacement, err := resource.Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := resource.Delete(t.Context(), name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := unstructured.SetNestedField(replacement.Object, "another-dataset", "spec", "dataSetRef", "name"); err != nil {
			t.Fatal(err)
		}
		if _, err := resource.Create(t.Context(), replacement, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		e.Journal.Source.Points = nil
		rec = &switchover.StepRecord{}
		err = r.RunStep(t.Context(), e, ref, s, rec)
		if err == nil || !strings.Contains(err.Error(), name) || len(rec.Outputs) != 0 || len(e.Journal.Source.Points) != 0 {
			t.Fatalf("resume with another data set's Backup: err %v, outputs %v, final points %v", err, rec.Outputs, e.Journal.Source.Points)
		}

	}
}

func writeText(path, text string) error { return os.WriteFile(path, []byte(text), 0o600) }
