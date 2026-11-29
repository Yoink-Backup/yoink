package statusview

import (
	"errors"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/archive"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"
)

func stepLog(t *testing.T, run, step, pod, log string) *unstructured.Unstructured {
	t.Helper()
	l := archive.StepLog{Spec: archive.StepLogSpec{Run: archive.RunReference{Kind: "Backup", Name: "orders", UID: run}, Step: step, Pod: pod,
		Container: "step", Bytes: int64(len(log)), Original: int64(len(log))}, Log: log}
	l.APIVersion, l.Kind = archive.GroupVersion.String(), "StepLog"
	l.Name, l.Namespace = archive.Name(run, step, pod), "shop"
	l.Labels = map[string]string{archive.LabelRun: run, archive.LabelStep: step, archive.LabelAttempt: pod}
	o, err := kruntime.DefaultUnstructuredConverter.ToUnstructured(&l)
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: o}
}

// A run's StepLogs are listed by its label, and one is read with its log, each with the person's own client, so the
// API server decides who sees them; an empty log is a log.
func TestARunsStepLogsAreReadThroughTheArchiveAPI(t *testing.T) {
	client := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{archive.StepLogs: "StepLogList"},
		stepLog(t, "uid-1", "capture-1", "p1", "FATAL: password"), stepLog(t, "uid-1", "capture-1", "p2", ""),
		stepLog(t, "uid-2", "capture-1", "p3", "another run's"))
	logs, err := ReadStepLogs(t.Context(), client, "shop", "uid-1")
	if err != nil || len(logs) != 2 || logs[0].Spec.Pod != "p1" || logs[1].Spec.Pod != "p2" {
		t.Fatalf("%+v %v", logs, err)
	}
	listed := false
	for _, a := range client.Actions() {
		if l, ok := a.(kt.ListAction); ok && a.GetResource() == archive.StepLogs {
			listed = a.GetNamespace() == "shop" && l.GetListRestrictions().Labels.String() == archive.LabelRun+"=uid-1"
		}
	}
	if !listed {
		t.Fatalf("listed by another selector: %v", client.Actions())
	}
	got, err := ReadStepLog(t.Context(), client, "shop", archive.Name("uid-1", "capture-1", "p1"))
	if err != nil || got.Log != "FATAL: password" || got.Spec.Step != "capture-1" {
		t.Fatalf("%+v %v", got, err)
	}
	if got, err := ReadStepLog(t.Context(), client, "shop", archive.Name("uid-1", "capture-1", "p2")); err != nil || got.Log != "" || got.Spec.Pod != "p2" {
		t.Fatalf("an empty log: %+v %v", got, err)
	}
	denied := apierrors.NewForbidden(archive.StepLogs.GroupResource(), "x", errors.New("no pods/log"))
	client.PrependReactor("get", archive.StepLogResource, func(kt.Action) (bool, kruntime.Object, error) { return true, nil, denied })
	if _, err := ReadStepLog(t.Context(), client, "shop", archive.Name("uid-1", "capture-1", "p1")); !apierrors.IsForbidden(err) {
		t.Fatalf("the API server's answer stays the caller's: %v", err)
	}
}
