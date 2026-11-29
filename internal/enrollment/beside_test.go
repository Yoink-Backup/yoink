package enrollment

import (
	"errors"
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
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": sets.GroupVersion().String(), "kind": "BackupProcedure", "metadata": map[string]any{"name": "native", "namespace": "source"}, "spec": spec,
	}}
}

// A procedure allows a restore beside the live data only when it declares so: one that declares nothing refuses it.
func TestAProcedureAllowsBesideOnlyWhenItDeclaresSo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		beside  any
		allowed bool
		invalid bool
	}{
		{"undeclared", nil, false, false},
		{"refused", "refused", false, false},
		{"allowed", "allowed", true, false},
		{"another word", "sometimes", false, true},
		{"not a word", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowed, err := AllowsBeside(besideProcedure(tc.beside))
			if allowed != tc.allowed || (err != nil) != tc.invalid {
				t.Fatalf("got %v, %v; want %v, invalid %v", allowed, err, tc.allowed, tc.invalid)
			}
		})
	}
}

// A procedure whose beside is neither allowed nor refused registers nothing.
func TestAProcedureWithAnUnknownBesideRegistersNothing(t *testing.T) {
	m := Match{Namespace: "source", Name: "service", Mode: "enabled", APIVersion: "apps/v1", Kind: "StatefulSet", Procedure: Procedure{Kind: "BackupProcedure", Name: "native", Namespace: "source"}}
	for beside, want := range map[string]string{"allowed": "Registered", "refused": "Registered", "sometimes": "InvalidProcedure"} {
		c := Controller{Platform: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), besideProcedure(beside))}
		if got, err := as(c, runnerAPI).qualify(t.Context(), m, nil); err != nil || got != want {
			t.Errorf("beside %s: got %q, %v; want %s", beside, got, err, want)
		}
	}
}

func TestARefusedBesideNamesTheProcedureAndWhy(t *testing.T) {
	err := error(BesideRefusedError{Procedure: Procedure{Kind: "BackupProcedure", Name: "secrets-raft-v1"}})
	var refused BesideRefusedError
	if !errors.As(err, &refused) {
		t.Fatal("not a BesideRefusedError")
	}
	for _, part := range []string{"BackupProcedure secrets-raft-v1", "beside restores only kinds whose data is inert without its app", "as a drill or a switch"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("%q lacks %q", err, part)
		}
	}
}
