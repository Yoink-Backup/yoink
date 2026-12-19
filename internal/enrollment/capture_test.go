package enrollment

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/failure"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fakediscovery "k8s.io/client-go/discovery/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	kt "k8s.io/client-go/testing"
)

func TestCaptureRequiresEachOriginalInput(t *testing.T) {
	obj := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "evidence", UID: "first", ResourceVersion: "snapshot"}}
	metadata := metadatafake.NewSimpleMetadataClient(runtime.NewScheme())
	metadata.PrependReactor("get", "media", func(action kt.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() != "app" || action.(kt.GetAction).GetName() != "evidence" {
			t.Fatal(action)
		}
		return true, obj, nil
	})
	ds := &fakediscovery.FakeDiscovery{Fake: &kt.Fake{}}
	ds.Resources = []*metav1.APIResourceList{{GroupVersion: "example.org/v1", APIResources: []metav1.APIResource{{Name: "media", Kind: "Medium", Namespaced: true}}}}
	c := Controller{Discovery: ds, Metadata: metadata}
	inputs := map[string]subject{"archive": {APIVersion: "example.org/v1", Kind: "Medium", Name: "evidence"}}
	original := InputPin{UID: types.UID("first"), ResourceVersion: "snapshot"}
	for _, tc := range []struct {
		name string
		pins map[string]InputPin
		ok   bool
	}{
		{"original", map[string]InputPin{"archive": original}, true},
		{"missing pin", nil, false},
		{"different input", map[string]InputPin{"other": original}, false},
		{"replaced", map[string]InputPin{"archive": {UID: "other", ResourceVersion: "snapshot"}}, false},
		{"updated", map[string]InputPin{"archive": {UID: "first", ResourceVersion: "old"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := as(c, captureAPI).checkCaptureInputs(t.Context(), "app", inputs, tc.pins)
			if (failure.ClassOf(err) == "CaptureInputUpdated") != (tc.name == "updated") {
				t.Fatalf("unexpected failure class: %v", err)
			}
			if (err == nil) != tc.ok {
				t.Fatalf("unexpected check: %v", err)
			}
		})
	}
	inputs["second"] = inputs["archive"]
	pins := map[string]InputPin{"archive": {UID: "first", ResourceVersion: "old"}, "second": {UID: "other", ResourceVersion: "snapshot"}}
	if err := as(c, captureAPI).checkCaptureInputs(t.Context(), "app", inputs, pins); err == nil || failure.ClassOf(err) != "" {
		t.Fatalf("an update must not mask a replacement: %v", err)
	}
	delete(inputs, "second")
	obj.DeletionTimestamp = &metav1.Time{}
	if as(c, captureAPI).checkCaptureInputs(t.Context(), "app", inputs, map[string]InputPin{"archive": original}) == nil {
		t.Fatal("accepted deleting input")
	}
}
