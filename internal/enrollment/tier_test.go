package enrollment

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	kt "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// A subject's tier is its own annotation's, else its namespace's, else the cluster's default, else the policy's; an
// annotation's value must name one of the platform's BackupTiers exactly.
func TestTierAnnotationsOverrideTheClusterDefault(t *testing.T) {
	rule := Policy{
		InstanceTierAnnotation:  TierAnnotation{Key: "example.org/tier"},
		NamespaceTierAnnotation: TierAnnotation{Key: "example.org/namespace-tier"},
		TierAssignment:          Tiers{ByCluster: map[string]string{"east": "t0"}, Otherwise: "t2"},
	}
	known := func(tier string) bool { return tier == "t0" || tier == "t1" || tier == "t2" }
	for _, item := range []struct{ cluster, namespace, instance, want string }{
		{"west", "", "", "t2"}, {"east", "", "", "t0"},
		{"east", "t2", "", "t2"}, {"west", "t1", "", "t1"},
		{"west", "t2", "t0", "t0"}, {"east", "", "t1", "t1"},
		{"east", "", "T1", "invalid"}, {"east", "", "t3", "invalid"}, {"east", "", "", "t0"}, {"east", "gold", "t1", "t1"},
		{"east", "gold", "", "invalid"},
	} {
		ns, subject := map[string]string{}, map[string]string{}
		if item.namespace != "" {
			ns["example.org/namespace-tier"] = item.namespace
		}
		if item.instance != "" {
			subject["example.org/tier"] = item.instance
		}
		got, err := rule.tier(item.cluster, ns, subject, known)
		if item.want == "invalid" {
			if err == nil {
				t.Errorf("%+v: invalid tier annotation accepted as %q", item, got)
			}
		} else if err != nil || got != item.want {
			t.Errorf("%+v: got %q, %v; want %s", item, got, err, item.want)
		}
	}
}

func TestATierAnnotationNeedsAQualifiedKey(t *testing.T) {
	base := Policy{Subjects: []Selector{{APIVersion: "v1", Kind: "ConfigMap"}}, ProcedureRef: Procedure{Kind: "ClusterBackupProcedure", Name: "tool"},
		TierAssignment: Tiers{Otherwise: "t2"}, DefaultEnrollment: Default{Otherwise: "disabled"},
		InstanceTierAnnotation: TierAnnotation{Key: "example.org/tier"}, NamespaceTierAnnotation: TierAnnotation{Key: "example.org/tier"}}
	if err := base.validate(); err != nil {
		t.Fatal(err)
	}
	p := base
	p.NamespaceTierAnnotation = TierAnnotation{Key: "bad key"}
	if p.validate() == nil {
		t.Error("accepted an unqualified tier annotation key")
	}
}

// The enrolled DataSet's tier follows its subject's annotation and its namespace's, at the next pass; a value that
// names no BackupTier leaves the DataSet InvalidAnnotation, as an invalid enrollment annotation does.
func TestTheDataSetsTierFollowsTheAnnotations(t *testing.T) {
	ctx := t.Context()
	sub := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "source", UID: "original"}}
	ns := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "app"}}
	md := metadatafake.NewSimpleMetadataClient(runtime.NewScheme())
	md.PrependReactor("list", "widgets", func(kt.Action) (bool, runtime.Object, error) {
		return true, &metav1.List{Items: []runtime.RawExtension{{Object: sub.DeepCopy()}}}, nil
	})
	md.PrependReactor("get", "namespaces", func(kt.Action) (bool, runtime.Object, error) { return true, ns.DeepCopy(), nil })
	md.PrependReactor("get", "widgets", func(kt.Action) (bool, runtime.Object, error) { return true, sub.DeepCopy(), nil })
	disco := &fakediscovery.FakeDiscovery{Fake: &kt.Fake{}}
	disco.Resources = []*metav1.APIResourceList{
		{GroupVersion: "test.example/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}}},
		{GroupVersion: sets.GroupVersion().String(), APIResources: []metav1.APIResource{{Name: "datasets", Kind: "DataSet", Namespaced: true}}},
	}
	tier := func(name string) runtime.Object {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.BackupTiers.GroupVersion().String(), "kind": "BackupTier", "metadata": map[string]any{"name": name}}}
	}
	platform := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{sets: "DataSetList", policies: "BackupEnrollmentPolicyList", api.BackupTiers: "BackupTierList", api.BackupQuotas: "BackupQuotaList"},
		tier("t0"), tier("t1"), tier("t2"))
	p := &unstructured.Unstructured{Object: map[string]any{"apiVersion": policies.GroupVersion().String(), "kind": "BackupEnrollmentPolicy", "metadata": map[string]any{"name": "shared"},
		"spec": map[string]any{"subjects": []any{map[string]any{"apiVersion": "test.example/v1", "kind": "Widget"}},
			"defaultEnrollment": map[string]any{"otherwise": "enabled"}, "procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "widget"},
			"instanceTierAnnotation":  map[string]any{"key": "test.example/tier"},
			"namespaceTierAnnotation": map[string]any{"key": "test.example/tier"},
			"tierAssignment":          map[string]any{"byCluster": map[string]any{"one": "t2"}, "otherwise": "t1"}}}}
	if _, err := platform.Resource(policies).Create(ctx, p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	proc := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "ClusterBackupProcedure",
		"metadata": map[string]any{"name": "widget"}, "spec": map[string]any{"subjectTypes": []any{map[string]any{"apiVersion": "test.example/v1", "kind": "Widget"}}}}}
	if _, err := platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Create(ctx, proc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	c := Controller{Cluster: "one", Metadata: md, Discovery: disco, Platform: platform}
	pass := func(state, tier string) {
		t.Helper()
		results, err := as(c, runnerAPI).Reconcile(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || results[0].State != state || results[0].Tier != tier {
			t.Fatalf("result %+v, want %s at tier %q", results, state, tier)
		}
		obj, err := platform.Resource(sets).Namespace("app").Get(ctx, "source", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got, _, _ := unstructured.NestedString(obj.Object, "status", "enrollment", "tier"); got != tier {
			t.Fatalf("DataSet tier %q, want %q", got, tier)
		}
	}
	pass("Registered", "t2")
	ns.Annotations = map[string]string{"test.example/tier": "t1"}
	pass("Registered", "t1")
	sub.Annotations = map[string]string{"test.example/tier": "t0"}
	pass("Registered", "t0")
	// t3 is no BackupTier of the platform, T0 is not t0's name
	for _, value := range []string{"t3", "T0"} {
		sub.Annotations = map[string]string{"test.example/tier": value}
		pass("InvalidAnnotation", "")
	}
	sub.Annotations = nil
	ns.Annotations = nil
	pass("Registered", "t2")
	// the restore reviewer and the coordinator check a Restore's registration against the same policies, whose tier
	// annotations name the platform's BackupTiers: their roles must list them (TestMain)
	if _, err := as(c, resolverAPI).RestoreSubject(ctx, "app", "source"); err != nil {
		t.Fatal(err)
	}
}
