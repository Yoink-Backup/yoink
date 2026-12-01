package enrollment

import (
	"github.com/Yoink-Backup/yoink/internal/api"

	"errors"
	"testing"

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

func TestARestoreOfAMissingStoreSaysWhichStoreToRecreate(t *testing.T) {
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
		"metadata": map[string]any{"namespace": "app", "name": "orders", "uid": "recreated", "generation": int64(1)},
		"spec": map[string]any{"subjectRef": map[string]any{"apiVersion": "test.example/v1", "kind": "Widget", "name": "source"},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "widget"}},
		"status": map[string]any{"enrollment": map[string]any{"state": "Registered", "observedGeneration": int64(1), "subjectUID": "gone"}}}}
	disco := &fakediscovery.FakeDiscovery{Fake: &kt.Fake{}}
	disco.Resources = []*metav1.APIResourceList{{GroupVersion: "test.example/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}}}}
	for _, tc := range []struct {
		name   string
		store  func(kt.Action) (bool, runtime.Object, error)
		noSet  bool
		want   MissingStoreError
		served bool
	}{
		{"the store is gone", func(kt.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "test.example", Resource: "widgets"}, "source")
		}, false, MissingStoreError{Namespace: "app", Kind: "Widget", Name: "source"}, true},
		{"the store is being deleted", func(kt.Action) (bool, runtime.Object, error) {
			now := metav1.Now()
			return true, &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "source", UID: "old", DeletionTimestamp: &now}}, nil
		}, false, MissingStoreError{Namespace: "app", Kind: "Widget", Name: "source"}, true},
		{"the store's kind is not served", nil, false, MissingStoreError{Namespace: "app", Kind: "Widget", Name: "source"}, false},
		{"the DataSet is gone", nil, true, MissingStoreError{Namespace: "app", DataSet: "orders"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := metadatafake.NewSimpleMetadataClient(runtime.NewScheme())
			if tc.store != nil {
				md.PrependReactor("get", "widgets", tc.store)
			}
			d := disco
			if !tc.served {
				d = &fakediscovery.FakeDiscovery{Fake: &kt.Fake{}}
			}
			var objs []runtime.Object
			if !tc.noSet {
				objs = append(objs, ds.DeepCopy())
			}
			platform := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{sets: "DataSetList", policies: "BackupEnrollmentPolicyList", api.BackupQuotas: "BackupQuotaList"}, objs...)
			c := Controller{Cluster: "one", Metadata: md, Discovery: d, Platform: platform}
			_, err := as(c, resolverAPI).RestoreSubject(t.Context(), "app", "orders")
			var missing MissingStoreError
			if !errors.As(err, &missing) || missing != tc.want {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}
	if got := (MissingStoreError{Namespace: "app", Kind: "Widget", Name: "source"}).Error(); got != "the store Widget/source does not exist in app; recreate it to restore this point" {
		t.Fatalf("message: %s", got)
	}
}

func TestACatalogsIdentityIsItsClusterNamespaceAndStore(t *testing.T) {
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
		"metadata": map[string]any{"namespace": "app", "name": "orders", "uid": "earlier"},
		"spec":     map[string]any{"subjectRef": map[string]any{"apiVersion": "test.example/v1", "kind": "Widget", "name": "source"}}}}
	got, err := CaptureCatalog{Cluster: "one", DataSet: ds}.Identity()
	if want := (Identity{Cluster: "one", Namespace: "app", APIVersion: "test.example/v1", Kind: "Widget", Name: "source"}); err != nil || got != want {
		t.Fatalf("want %v, got %v: %v", want, got, err)
	}
	if _, err := (CaptureCatalog{DataSet: ds}).Identity(); err == nil {
		t.Fatal("a catalog without its cluster has no identity")
	}
	if _, err := (CaptureCatalog{Cluster: "one"}).Identity(); err == nil {
		t.Fatal("a catalog without its DataSet has no identity")
	}
}
