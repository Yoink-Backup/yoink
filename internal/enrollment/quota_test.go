package enrollment

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	kt "k8s.io/client-go/testing"
)

// A quota that refuses takes no new data set: a subject that would be registered in its scope stays
// StorageQuotaExceeded, without a DataSet, in the preview and in the pass, until the quota has room again. A data set
// registered before stays registered.
func TestARefusingQuotaEnrollsNoNewDataSet(t *testing.T) {
	ctx := t.Context()
	sub := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "source", UID: "original"}}
	ns := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "app"}}
	md := metadatafake.NewSimpleMetadataClient(runtime.NewScheme())
	md.PrependReactor("list", "widgets", func(kt.Action) (bool, runtime.Object, error) {
		return true, &metav1.List{Items: []runtime.RawExtension{{Object: sub}}}, nil
	})
	md.PrependReactor("get", "namespaces", func(kt.Action) (bool, runtime.Object, error) { return true, ns, nil })
	md.PrependReactor("get", "widgets", func(kt.Action) (bool, runtime.Object, error) { return true, sub, nil })
	disco := &fakediscovery.FakeDiscovery{Fake: &kt.Fake{}}
	disco.Resources = []*metav1.APIResourceList{
		{GroupVersion: "test.example/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}}},
		{GroupVersion: sets.GroupVersion().String(), APIResources: []metav1.APIResource{{Name: "datasets", Kind: "DataSet", Namespaced: true}}},
	}
	policy := &unstructured.Unstructured{Object: map[string]any{"apiVersion": policies.GroupVersion().String(), "kind": "BackupEnrollmentPolicy", "metadata": map[string]any{"name": "shared"},
		"spec": map[string]any{"subjects": []any{map[string]any{"apiVersion": "test.example/v1", "kind": "Widget"}},
			"defaultEnrollment": map[string]any{"otherwise": "enabled"}, "procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "widget"},
			"tierAssignment": map[string]any{"otherwise": "daily"}}}}
	proc := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "ClusterBackupProcedure",
		"metadata": map[string]any{"name": "widget"}, "spec": map[string]any{"subjectTypes": []any{map[string]any{"apiVersion": "test.example/v1", "kind": "Widget"}}}}}
	quota := func(scope map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "BackupQuota", "metadata": map[string]any{"name": "apps"},
			"spec":   map[string]any{"scope": "Namespace", "storedBytes": "10Gi", "enforcement": "Refuse"},
			"status": map[string]any{"scopes": []any{scope}}}}
	}
	platform := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{sets: "DataSetList", policies: "BackupEnrollmentPolicyList", api.BackupQuotas: "BackupQuotaList"},
		policy, proc, quota(map[string]any{"namespace": "app", "usedBytes": int64(11 << 30), "refusing": true}))
	c := Controller{Cluster: "one", Metadata: md, Discovery: disco, Platform: platform}
	state := func() string {
		t.Helper()
		results, err := as(c, runnerAPI).Reconcile(ctx)
		if err != nil || len(results) != 1 {
			t.Fatalf("%+v %v", results, err)
		}
		return results[0].State
	}
	preview, err := as(c, coverageAPI).Preview(ctx, nil)
	if err != nil || len(preview.Results) != 1 || preview.Results[0].State != StorageQuotaExceeded {
		t.Fatalf("the preview: %+v %v", preview, err)
	}
	if got := state(); got != StorageQuotaExceeded {
		t.Fatal(got)
	}
	if _, err := platform.Resource(sets).Namespace("app").Get(ctx, "source", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a refused subject got a DataSet: %v", err)
	}
	// another namespace's refusal does not concern this one, and a quota with room refuses nothing
	if _, err := platform.Resource(api.BackupQuotas).Update(ctx, quota(map[string]any{"namespace": "other", "refusing": true}), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "Registered" {
		t.Fatal(got)
	}
	// the cluster's quota refuses: the registered data set stays registered
	if _, err := platform.Resource(api.BackupQuotas).Update(ctx, quota(map[string]any{"refusing": true}), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "Registered" {
		t.Fatalf("a registered data set under a refusing quota: %s", got)
	}
}
