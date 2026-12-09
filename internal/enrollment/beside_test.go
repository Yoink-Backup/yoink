package enrollment

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func besideProcedure(beside any) *unstructured.Unstructured {
	spec := map[string]any{"subjectTypes": []any{map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet"}}}
	if beside != nil {
		spec["beside"] = beside
		spec["actions"] = map[string]any{"into": []any{map[string]any{"bind": "writer", "exec": []any{"load"}}}}
		spec["intoBindings"] = map[string]any{"writer": map[string]any{"from": "target", "grantRef": "owner", "configRef": "env"}}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": sets.GroupVersion().String(), "kind": "BackupProcedure", "metadata": map[string]any{"name": "native", "namespace": "source"}, "spec": spec,
	}}
}

// besideOf makes a procedure declare beside: a new store copying nothing, and one into step that writes into it.
func besideOf(proc *unstructured.Unstructured) {
	b := besideProcedure(map[string]any{"store": map[string]any{}}).Object["spec"].(map[string]any)
	for _, k := range []string{"beside", "intoBindings"} {
		_ = unstructured.SetNestedField(proc.Object, b[k], "spec", k)
	}
	_ = unstructured.SetNestedField(proc.Object, b["actions"].(map[string]any)["into"], "spec", "actions", "into")
}

// A procedure restores beside the live data only when it declares how: the new store it creates, which takes over the
// subject's spec fields it names, and the into steps that write into that store. One that declares nothing refuses it.
func TestAProcedureRestoresBesideOnlyWhenItDeclaresTheNewStore(t *testing.T) {
	store := func(copy ...any) map[string]any { return map[string]any{"store": map[string]any{"copy": copy}} }
	for _, tc := range []struct {
		name    string
		beside  any
		want    *BesideStore
		invalid bool
	}{
		{"undeclared", nil, nil, false},
		{"a store copying nothing", map[string]any{"store": map[string]any{}}, &BesideStore{}, false},
		{"a store copying fields", store("spec.instanceRef", "spec.size"), &BesideStore{Copy: []string{"spec.instanceRef", "spec.size"}}, false},
		{"no store", map[string]any{}, nil, true},
		{"a word", "allowed", nil, true},
		{"a field outside spec", store("metadata.name"), nil, true},
		{"the whole spec", store("spec"), nil, true},
		{"an empty segment", store("spec..size"), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Beside(besideProcedure(tc.beside))
			if !reflect.DeepEqual(got, tc.want) || (err != nil) != tc.invalid {
				t.Fatalf("got %+v, %v; want %+v, invalid %v", got, err, tc.want, tc.invalid)
			}
		})
	}
	withoutSteps := besideProcedure(map[string]any{"store": map[string]any{}})
	delete(withoutSteps.Object["spec"].(map[string]any), "actions")
	if _, err := Beside(withoutSteps); err == nil {
		t.Error("a beside without into steps was accepted")
	}
}

// A procedure whose beside cannot be read registers nothing.
func TestAProcedureWithAnUnreadableBesideRegistersNothing(t *testing.T) {
	m := Match{Namespace: "source", Name: "service", Mode: "enabled", APIVersion: "apps/v1", Kind: "StatefulSet", Procedure: Procedure{Kind: "BackupProcedure", Name: "native", Namespace: "source"}}
	for name, tc := range map[string]struct {
		beside any
		want   string
	}{
		"declared":   {map[string]any{"store": map[string]any{"copy": []any{"spec.size"}}}, "Registered"},
		"undeclared": {nil, "Registered"},
		"a word":     {"allowed", "InvalidProcedure"},
	} {
		c := Controller{Platform: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), besideProcedure(tc.beside))}
		if got, err := as(c, runnerAPI).qualify(t.Context(), m, nil); err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %s", name, got, err, tc.want)
		}
	}
}

func TestARefusedBesideNamesTheProcedureAndWhy(t *testing.T) {
	err := error(BesideRefusedError{Procedure: Procedure{Kind: "BackupProcedure", Name: "secrets-raft-v1"}})
	var refused BesideRefusedError
	if !errors.As(err, &refused) {
		t.Fatal("not a BesideRefusedError")
	}
	for _, part := range []string{"BackupProcedure secrets-raft-v1", "beside restores only kinds whose data is inert without its app", "as a restore test or a switch"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("%q lacks %q", err, part)
		}
	}
}
