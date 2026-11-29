package enrollment

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	kt "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

func intoProcedure(into any) *unstructured.Unstructured {
	p := besideProcedure(nil)
	if into != nil {
		spec := p.Object["spec"].(map[string]any)
		spec["into"] = into
		spec["actions"] = map[string]any{"into": []any{map[string]any{"exec": []any{"load"}}}}
	}
	return p
}

// A procedure names the kinds of existing store its points may be restored into (spec.into.targetTypes); one that
// declares nothing restores into no other store.
func TestAProcedureNamesTheStoresItRestoresInto(t *testing.T) {
	db := map[string]any{"apiVersion": "platform.example/v1", "kind": "Database"}
	withoutSteps := intoProcedure(map[string]any{"targetTypes": []any{db}})
	delete(withoutSteps.Object["spec"].(map[string]any), "actions")
	if _, err := IntoTargets(withoutSteps); err == nil {
		t.Error("an into without steps was accepted")
	}
	for _, tc := range []struct {
		name    string
		into    any
		want    []StoreType
		invalid bool
	}{
		{"undeclared", nil, nil, false},
		{"one kind", map[string]any{"targetTypes": []any{db}}, []StoreType{{APIVersion: "platform.example/v1", Kind: "Database"}}, false},
		{"no kind", map[string]any{"targetTypes": []any{}}, nil, true},
		{"a kind without its version", map[string]any{"targetTypes": []any{map[string]any{"kind": "Database"}}}, nil, true},
		{"not a declaration", "anywhere", nil, true},
	} {
		if tc.name == "undeclared" {
			// steps without the declaration name no store to restore into
			p := intoProcedure(nil)
			p.Object["spec"].(map[string]any)["actions"] = map[string]any{"into": []any{map[string]any{"exec": []any{"load"}}}}
			if _, err := IntoTargets(p); err == nil {
				t.Error("into steps without a declaration were accepted")
			}
		}
		if tc.name == "undeclared" {
			// a beside writes into its new store with the into steps, which need no into declaration then
			p := besideProcedure(map[string]any{"store": map[string]any{}})
			if got, err := IntoTargets(p); err != nil || got != nil {
				t.Errorf("a beside's into steps: got %v, %v", got, err)
			}
		}
		t.Run(tc.name, func(t *testing.T) {
			got, err := IntoTargets(intoProcedure(tc.into))
			if !reflect.DeepEqual(got, tc.want) || (err != nil) != tc.invalid {
				t.Fatalf("got %v, %v; want %v, invalid %v", got, err, tc.want, tc.invalid)
			}
		})
	}
}

// A procedure whose into declaration cannot be read registers nothing.
func TestAProcedureWithAnUnreadableIntoRegistersNothing(t *testing.T) {
	m := Match{Namespace: "source", Name: "service", Mode: "enabled", APIVersion: "apps/v1", Kind: "StatefulSet", Procedure: Procedure{Kind: "BackupProcedure", Name: "native", Namespace: "source"}}
	for name, tc := range map[string]struct {
		into any
		want string
	}{
		"declared": {map[string]any{"targetTypes": []any{map[string]any{"apiVersion": "platform.example/v1", "kind": "Database"}}}, "Registered"},
		"empty":    {map[string]any{"targetTypes": []any{}}, "InvalidProcedure"},
	} {
		c := Controller{Platform: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), intoProcedure(tc.into))}
		if got, err := as(c, runnerAPI).qualify(t.Context(), m, nil); err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %s", name, got, err, tc.want)
		}
	}
}

func TestARefusedIntoNamesTheProcedureAndTheTarget(t *testing.T) {
	msg := IntoRefusedError{Procedure: Procedure{Kind: "ClusterBackupProcedure", Name: "postgres-logical-v2"}, Target: StoreType{APIVersion: "v1", Kind: "ConfigMap"}}.Error()
	for _, want := range []string{"ClusterBackupProcedure postgres-logical-v2", "v1 ConfigMap"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%q lacks %q", msg, want)
		}
	}
}

// The target of a Restore in mode into is an existing store of the Restore's namespace: the reviewer checks the person's
// right to update it and stamps its UID, so the coordinator writes into that object only.
func TestATargetStoreIsAnExistingStoreOfTheNamespace(t *testing.T) {
	disco := &fakediscovery.FakeDiscovery{Fake: &kt.Fake{}}
	disco.Resources = []*metav1.APIResourceList{{GroupVersion: "test.example/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}}}}
	widget := func(name string, deleting bool) *metav1.PartialObjectMetadata {
		m := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "test.example/v1", Kind: "Widget"},
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: name, UID: types.UID(name + "-uid")}}
		if deleting {
			now := metav1.Now()
			m.DeletionTimestamp = &now
		}
		return m
	}
	md := metadatafake.NewSimpleMetadataClient(runtime.NewScheme())
	md.PrependReactor("get", "widgets", func(a kt.Action) (bool, runtime.Object, error) {
		switch name := a.(kt.GetAction).GetName(); name {
		case "new":
			return true, widget(name, false), nil
		case "leaving":
			return true, widget(name, true), nil
		}
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "test.example", Resource: "widgets"}, "absent")
	})
	c := Controller{Cluster: "one", Metadata: md, Discovery: disco}
	got, err := as(c, targetAPI).TargetStore(t.Context(), "app", api.StoreRef{APIVersion: "test.example/v1", Kind: "Widget", Name: "new"})
	want := TargetStore{UID: "new-uid", ResourceAttributes: authorizationv1.ResourceAttributes{Namespace: "app", Verb: "update", Group: "test.example", Version: "v1", Resource: "widgets", Name: "new"}}
	if err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	for name, ref := range map[string]api.StoreRef{
		"absent":         {APIVersion: "test.example/v1", Kind: "Widget", Name: "absent"},
		"being deleted":  {APIVersion: "test.example/v1", Kind: "Widget", Name: "leaving"},
		"not served":     {APIVersion: "test.example/v1", Kind: "Gadget", Name: "new"},
		"without a name": {APIVersion: "test.example/v1", Kind: "Widget"},
	} {
		var missing MissingStoreError
		if _, err := as(c, targetAPI).TargetStore(t.Context(), "app", ref); !errors.As(err, &missing) {
			t.Errorf("%s: want a missing store, got %v", name, err)
		}
	}
}
