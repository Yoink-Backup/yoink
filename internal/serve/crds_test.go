package serve

import (
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/metrics"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/yaml"
)

var testCRDs = os.DirFS("../../deploy/charts/yoink/files/crds")

// clusterCRDs serves the build's CRDs but those named in skip, and with change applied to the one it names.
func clusterCRDs(t *testing.T, skip, change string) *dynfake.FakeDynamicClient {
	t.Helper()
	entries, err := os.ReadDir("../../deploy/charts/yoink/files/crds")
	if err != nil {
		t.Fatal(err)
	}
	var objects []runtime.Object
	for _, e := range entries {
		raw, err := os.ReadFile("../../deploy/charts/yoink/files/crds/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		var crd map[string]any
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		o := &unstructured.Unstructured{Object: crd}
		switch o.GetName() {
		case skip:
			continue
		case change:
			v := crd["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)
			v["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)["properties"].(map[string]any)["newer"] = map[string]any{"type": "string"}
		}
		objects = append(objects, o)
	}
	gvr := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "CustomResourceDefinitionList"}, objects...)
}

// The coordinator does not start without a CRD it needs: it names the CRD and how to apply the build's.
func TestTheCoordinatorRefusesToStartWithoutACRD(t *testing.T) {
	recorder := record.NewFakeRecorder(8)
	differs := (&metrics.Registry{}).New("yoink_crd_schema_differs", "gauge", "")
	err := checkCRDs(t.Context(), clusterCRDs(t, "backups.backup.yoink-backup.org", ""), testCRDs, recorder, differs, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "backups.backup.yoink-backup.org") {
		t.Fatalf("err %v, want one naming the missing CRD", err)
	}
}

// A CRD whose schema is another build's is a warning, an Event on the CRD and a metric; the coordinator goes on.
func TestTheCoordinatorWarnsAboutAnotherBuildsSchema(t *testing.T) {
	recorder := record.NewFakeRecorder(8)
	differs := (&metrics.Registry{}).New("yoink_crd_schema_differs", "gauge", "")
	var log strings.Builder
	err := checkCRDs(t.Context(), clusterCRDs(t, "", "datasets.backup.yoink-backup.org"), testCRDs, recorder, differs, slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := differs.Value(map[string]string{"crd": "datasets.backup.yoink-backup.org", "version": "v1alpha2"}); !ok || v != 1 {
		t.Fatalf("metric %v %v, want 1", v, ok)
	}
	select {
	case e := <-recorder.Events:
		if !strings.HasPrefix(e, "Warning CRDSchemaDiffers") {
			t.Fatalf("event %q", e)
		}
	default:
		t.Fatal("no Event")
	}
	if !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), "datasets.backup.yoink-backup.org") {
		t.Fatalf("log %q", log.String())
	}
}

// The build's own CRDs make no noise.
func TestTheCoordinatorIsQuietWithItsOwnCRDs(t *testing.T) {
	recorder := record.NewFakeRecorder(8)
	differs := (&metrics.Registry{}).New("yoink_crd_schema_differs", "gauge", "")
	if err := checkCRDs(t.Context(), clusterCRDs(t, "", ""), testCRDs, recorder, differs, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	if len(recorder.Events) != 0 {
		t.Fatalf("%d Events", len(recorder.Events))
	}
}

// The chart installs Preservations only where a plan declares a preservation class, so the coordinator starts without.
func TestTheCoordinatorStartsWithoutThePreservationCRD(t *testing.T) {
	differs := (&metrics.Registry{}).New("yoink_crd_schema_differs", "gauge", "")
	err := checkCRDs(t.Context(), clusterCRDs(t, "preservations.backup.yoink-backup.org", ""), testCRDs, record.NewFakeRecorder(1), differs, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
}
