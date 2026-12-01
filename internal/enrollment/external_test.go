package enrollment

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	kt "k8s.io/client-go/testing"
)

var widgets = schema.GroupVersionResource{Group: "test.example", Version: "v1", Resource: "widgets"}

func widget(namespace, name, instance string, spec map[string]any) *unstructured.Unstructured {
	w := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "test.example/v1", "kind": "Widget",
		"metadata": map[string]any{"namespace": namespace, "name": name, "uid": "uid-" + name}, "spec": spec}}
	if instance != "" {
		w.Object["status"] = map[string]any{"instanceId": instance}
	}
	return w
}

// externalEnv is a controller over stores of kind Widget, a procedure of External points and a policy that observes
// every Widget's resource.
func externalEnv(t *testing.T, objects ...runtime.Object) (Controller, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	disco := &fakediscovery.FakeDiscovery{Fake: &kt.Fake{}}
	disco.Resources = []*metav1.APIResourceList{{GroupVersion: "test.example/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}}}}
	policy := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "ExternalPointPolicy", "metadata": map[string]any{"name": "snapshots"},
		"spec": map[string]any{"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "widget-snapshots"}, "dataSetName": map[string]any{"suffix": "-snapshots"},
			"subjects": []any{map[string]any{"apiVersion": "test.example/v1", "kind": "Widget", "resourceIDFrom": "status.instanceId",
				"notOwnerWhen": map[string]any{"path": "spec.observeOnly", "equals": "true"}}}}}}
	proc := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "ClusterBackupProcedure", "metadata": map[string]any{"name": "widget-snapshots"},
		"spec": map[string]any{"points": "External", "subjectTypes": []any{map[string]any{"apiVersion": "test.example/v1", "kind": "Widget"}}}}}
	platform := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		sets: "DataSetList", externalPolicies: "ExternalPointPolicyList", widgets: "WidgetList", policies: "BackupEnrollmentPolicyList",
	}, append([]runtime.Object{policy, proc}, objects...)...)
	return Controller{Cluster: "one", Discovery: disco, Platform: platform}, platform
}

func states(results []Result) string {
	var out []string
	for _, r := range results {
		out = append(out, r.Namespace+"/"+r.Name+"="+r.State)
	}
	return strings.Join(out, " ")
}

// Each store that names its resource gets one External DataSet beside its Sealed one: the store's child, with the
// policy and the resource. A store that names none yet, or another store's, gets none, and two stores that own the
// same resource share one DataSet.
func TestAnExternalPointPolicyRegistersOneDataSetPerResource(t *testing.T) {
	c, platform := externalEnv(t,
		widget("shop", "orders", "db-1", nil),
		widget("shop", "reports", "db-1", map[string]any{"observeOnly": true}), // reads the orders' database
		widget("shop", "copies", "db-1", nil),                                  // names the same resource as its own
		widget("shop", "new", "", nil),                                         // its provider has not made it yet
		widget("pay", "ledger", "db-2", nil),
	)
	results, err := as(c, runnerAPI).ReconcileExternal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := "pay/ledger-snapshots=Observed shop/copies-snapshots=Observed shop/new-snapshots=ResourceUnknown shop/orders-snapshots=SharedResource shop/reports-snapshots=NotOwner"
	if got := states(results); got != want {
		t.Fatalf("%s\nwant %s", got, want)
	}
	list, err := platform.Resource(sets).List(t.Context(), metav1.ListOptions{})
	if err != nil || len(list.Items) != 2 {
		t.Fatalf("%d DataSets, %v", len(list.Items), err)
	}
	ds, err := platform.Resource(sets).Namespace("pay").Get(t.Context(), "ledger-snapshots", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := readRegistration(ds)
	refs := ds.GetOwnerReferences()
	if spec.Points != "External" || spec.SubjectRef.Kind != "Widget" || spec.SubjectRef.Name != "ledger" || spec.ProcedureRef.Name != "widget-snapshots" ||
		ds.GetLabels()[LabelExternalPolicy] != "snapshots" || ds.GetAnnotations()[AnnotationExternalResource] != "db-2" ||
		len(refs) != 1 || refs[0].UID != "uid-ledger" {
		t.Fatalf("the DataSet %v", ds.Object)
	}
	// a second pass writes nothing
	platform.ClearActions()
	if _, err := as(c, runnerAPI).ReconcileExternal(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, a := range platform.Actions() {
		if a.GetVerb() != "get" && a.GetVerb() != "list" {
			t.Fatalf("a repeated pass wrote: %v", a)
		}
	}
}

// A store whose provider gives it another resource is followed, a DataSet of the same name that is someone else's is
// never taken over, and a policy whose procedure captures is refused whole.
func TestAnExternalDataSetFollowsItsStoresResourceAndTakesNothingOver(t *testing.T) {
	foreign := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
		"metadata": map[string]any{"namespace": "shop", "name": "carts-snapshots"},
		"spec":     map[string]any{"points": "External", "subjectRef": map[string]any{"apiVersion": "test.example/v1", "kind": "Widget", "name": "carts"}, "procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "other"}}}}
	c, platform := externalEnv(t, widget("shop", "orders", "db-1", nil), widget("shop", "carts", "db-3", nil), foreign)
	if results, err := as(c, runnerAPI).ReconcileExternal(t.Context()); err != nil || states(results) != "shop/carts-snapshots=NameConflict shop/orders-snapshots=Observed" {
		t.Fatalf("%s, %v", states(results), err)
	}
	orders := widget("shop", "orders", "db-7", nil)
	if _, err := platform.Resource(widgets).Namespace("shop").Update(t.Context(), orders, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := as(c, runnerAPI).ReconcileExternal(t.Context()); err != nil {
		t.Fatal(err)
	}
	ds, _ := platform.Resource(sets).Namespace("shop").Get(t.Context(), "orders-snapshots", metav1.GetOptions{})
	if got := ds.GetAnnotations()[AnnotationExternalResource]; got != "db-7" {
		t.Fatalf("the DataSet names %q", got)
	}
	proc, _ := platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Get(t.Context(), "widget-snapshots", metav1.GetOptions{})
	_ = unstructured.SetNestedField(proc.Object, "Sealed", "spec", "points")
	if _, err := platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Update(t.Context(), proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := as(c, runnerAPI).ReconcileExternal(t.Context()); err == nil || !strings.Contains(err.Error(), "none of External points") {
		t.Fatalf("a policy whose procedure captures: %v", err)
	}
}

// A store that is opted out of the platform's backups and has an External DataSet is ObservedOnly, never Registered:
// someone else's points of it are observed, and the platform holds no backup of it.
func TestAnOptedOutStoreWithAnExternalDataSetIsObservedOnly(t *testing.T) {
	c, platform := externalEnv(t, widget("shop", "orders", "db-1", nil), widget("shop", "carts", "db-2", nil))
	meta := metadatafake.NewSimpleMetadataClient(runtime.NewScheme())
	meta.PrependReactor("list", "widgets", func(kt.Action) (bool, runtime.Object, error) {
		return true, &metav1.List{Items: []runtime.RawExtension{
			{Object: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders", UID: "uid-orders"}}},
			{Object: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "carts", UID: "uid-carts"}}}}}, nil
	})
	meta.PrependReactor("get", "namespaces", func(kt.Action) (bool, runtime.Object, error) {
		return true, &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}, nil
	})
	c.Metadata = meta
	optOut := &unstructured.Unstructured{Object: map[string]any{"apiVersion": policies.GroupVersion().String(), "kind": "BackupEnrollmentPolicy", "metadata": map[string]any{"name": "widgets"},
		"spec": map[string]any{"subjects": []any{map[string]any{"apiVersion": "test.example/v1", "kind": "Widget"}}, "defaultEnrollment": map[string]any{"otherwise": "disabled"},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "widget"}, "tierAssignment": map[string]any{"otherwise": "daily"}}}}
	if _, err := platform.Resource(policies).Create(t.Context(), optOut, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// only the orders have an External DataSet
	if err := platform.Resource(widgets).Namespace("shop").Delete(t.Context(), "carts", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := as(c, runnerAPI).ReconcileExternal(t.Context()); err != nil {
		t.Fatal(err)
	}
	results, err := as(c, runnerAPI).Reconcile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := states(results); got != "shop/carts=Disabled shop/orders=ObservedOnly" {
		t.Fatalf("%s", got)
	}
}
