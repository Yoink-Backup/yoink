package enrollment

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/Yoink-Backup/yoink/internal/api"
)

func TestInstanceNamespaceAndClusterDefaults(t *testing.T) {
	rule := Policy{
		InstanceAnnotation:  Annotation{"example.org/enrollment", []string{"enabled", "disabled"}},
		NamespaceAnnotation: Annotation{"example.org/postgres", []string{"enabled"}},
		DefaultEnrollment:   Default{Otherwise: "disabled", EnabledWhen: ClusterMatch{[]string{"hub", "production", "vaults"}}},
		TierAssignment:      Tiers{ByCluster: map[string]string{"hub": "t0"}, Otherwise: "t2"},
	}
	for _, item := range []struct{ cluster, namespace, instance, want string }{
		{"hub", "", "", "enabled"}, {"production", "", "", "enabled"}, {"vaults", "", "", "enabled"},
		{"pilot", "", "", "disabled"}, {"pilot", "enabled", "", "enabled"},
		{"ci", "", "enabled", "enabled"}, {"hub", "enabled", "disabled", "disabled"},
		{"pilot", "enabled", "broken", "invalid"}, {"pilot", "disabled", "", "invalid"},
	} {
		ns, subject := map[string]string{}, map[string]string{}
		if item.namespace != "" {
			ns["example.org/postgres"] = item.namespace
		}
		if item.instance != "" {
			subject["example.org/enrollment"] = item.instance
		}
		got, err := rule.decide(item.cluster, ns, subject)
		if item.want == "invalid" {
			if err == nil {
				t.Errorf("%+v: invalid annotation accepted", item)
			}
		} else if err != nil || got != item.want {
			t.Errorf("%+v: got %q, %v", item, got, err)
		}
	}
}

func TestIncomingBindingUsesPolicyProcedureAndTypedInputs(t *testing.T) {
	ctx := t.Context()
	gv := sets.GroupVersion().String()
	p := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gv, "kind": "BackupProcedure",
		"metadata": map[string]any{"name": "native", "namespace": "source"},
		"spec": map[string]any{"subjectTypes": []any{map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet"}},
			"inputTypes": map[string]any{"media": map[string]any{"apiVersion": "example.org/v1", "kind": "Bucket"}}},
	}}
	c := Controller{Platform: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), p)}
	m := Match{Namespace: "source", Name: "service", Mode: "enabled", APIVersion: "apps/v1", Kind: "StatefulSet", Procedure: Procedure{Kind: "BackupProcedure", Name: "native", Namespace: "source"}}
	spec := map[string]any{"procedureRef": map[string]any{"kind": "BackupProcedure", "name": "native"}, "inputs": map[string]any{"media": map[string]any{"apiVersion": "example.org/v1", "kind": "Bucket", "name": "objects"}}}
	obj := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"namespace": "source", "name": "repositories"}, "spec": spec}}
	check := func(candidate Match, o *unstructured.Unstructured, want string) {
		t.Helper()
		got, err := as(c, runnerAPI).qualify(ctx, candidate, o)
		if err != nil || got != want {
			t.Fatalf("qualification got %q, %v; want %s", got, err, want)
		}
	}
	check(m, nil, "InputsRequired")
	check(m, obj, "Registered")
	m.Mode = "explicitDataSet"
	check(m, nil, "ExplicitDataSetRequired")
	check(m, obj, "Registered")
	obj.SetAnnotations(map[string]string{api.Key("enrolled-source-uid"): "old"})
	check(m, obj, "ExplicitDataSetRequired")
	m.Mode = "enabled"
	m.Kind = "Deployment"
	check(m, obj, "SubjectTypeMismatch")
	m.Kind = "StatefulSet"
	m.Procedure.Name = "absent"
	check(m, obj, "MissingProcedure")
	m.Procedure.Name = "native"
	spec["inputs"] = map[string]any{"media": map[string]any{"apiVersion": "example.org/v1", "kind": "SomethingElse", "name": "objects"}}
	check(m, obj, "InputMismatch")
}

func TestInvalidPoliciesFailClosedBeforeDiscovery(t *testing.T) {
	base := Policy{Subjects: []Selector{{APIVersion: "v1", Kind: "ConfigMap", Namespace: "one"}}, ProcedureRef: Procedure{Kind: "BackupProcedure", Name: "tool", Namespace: "one"}, TierAssignment: Tiers{Otherwise: "tier"}, DefaultEnrollment: Default{Otherwise: "disabled"}}
	if err := base.validate(); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Policy){
		func(p *Policy) { p.Subjects[0].Namespace = "two" },
		func(p *Policy) { p.Subjects[0].LabelSelector = "a in (" },
		func(p *Policy) { p.Subjects[0].Scope = "Cluster" },
		func(p *Policy) { p.InstanceAnnotation = Annotation{Key: "bad key", Values: []string{"enabled"}} },
		func(p *Policy) { p.ProcedureRef.Kind = "ConfigMap" },
	} {
		p := base
		p.Subjects = slices.Clone(base.Subjects)
		mutate(&p)
		if p.validate() == nil {
			t.Fatalf("accepted invalid policy %+v", p)
		}
	}
}

// A procedure that declares a failure class the catalog does not let it declare, or a pattern that does not compile,
// registers nothing, so the console never meets a class it cannot explain.
func TestAProcedureWithAnUnknownFailureClassRegistersNothing(t *testing.T) {
	gv := sets.GroupVersion().String()
	procedure := func(failures []any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": gv, "kind": "BackupProcedure", "metadata": map[string]any{"name": "native", "namespace": "source"},
			"spec": map[string]any{"subjectTypes": []any{map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet"}},
				"actions": map[string]any{"capture": []any{map[string]any{"exec": []any{"tool"}, "failures": failures}}}},
		}}
	}
	m := Match{Namespace: "source", Name: "service", Mode: "enabled", APIVersion: "apps/v1", Kind: "StatefulSet", Procedure: Procedure{Kind: "BackupProcedure", Name: "native", Namespace: "source"}}
	for want, failures := range map[string][]any{
		"Registered":       {map[string]any{"class": "AuthenticationFailed", "pattern": "password authentication failed"}},
		"InvalidProcedure": {map[string]any{"class": "Unheard", "pattern": "x"}},
	} {
		c := Controller{Platform: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), procedure(failures))}
		if got, err := as(c, runnerAPI).qualify(t.Context(), m, nil); err != nil || got != want {
			t.Errorf("%v: got %q, %v; want %s", failures, got, err, want)
		}
	}
}
