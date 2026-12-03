package enrollment

import (
	"strings"
	"testing"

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

// A point of an External DataSet restores when its policy names a restore credential and its procedure a restore
// action: the requester needs the right to update the store, and the restore is marked as one of external points.
// Otherwise the points are observed only, and the refusal says why.
func TestAnExternalDataSetRestoresWhenItsPolicyAndProcedureSayHow(t *testing.T) {
	ctx := t.Context()
	set := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
			"metadata": map[string]any{"namespace": "app", "name": "orders-snapshots", "uid": "set-1", "generation": int64(1),
				"labels":      map[string]any{LabelExternalPolicy: "snapshots"},
				"annotations": map[string]any{AnnotationExternalResource: "instance-1", api.Key("enrolled-source-uid"): "uid-orders"}},
			"spec": map[string]any{"points": "External", "subjectRef": map[string]any{"apiVersion": "test.example/v1", "kind": "Widget", "name": "orders"},
				"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "widget-snapshots"}}}}
	}
	for name, tc := range map[string]struct {
		credential, action bool
		change             func(ds *unstructured.Unstructured)
		storeUID           string
		refused            string
	}{
		"restorable":              {true, true, nil, "uid-orders", ""},
		"no restore credential":   {false, true, nil, "uid-orders", "names no restore credential"},
		"no restore action":       {true, false, nil, "uid-orders", "declares no restore action"},
		"no policy":               {true, true, func(ds *unstructured.Unstructured) { ds.SetLabels(nil) }, "uid-orders", "no ExternalPointPolicy lists them"},
		"another store by a name": {true, true, nil, "uid-recreated", "identity changed"},
		"no resource yet": {true, true, func(ds *unstructured.Unstructured) {
			ds.SetAnnotations(map[string]string{api.Key("enrolled-source-uid"): "uid-orders"})
		}, "uid-orders", "names no resource"},
	} {
		t.Run(name, func(t *testing.T) {
			ds := set()
			if tc.change != nil {
				tc.change(ds)
			}
			c, platform := externalEnv(t, ds)
			md := metadatafake.NewSimpleMetadataClient(runtime.NewScheme())
			md.PrependReactor("get", "widgets", func(kt.Action) (bool, runtime.Object, error) {
				return true, &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "orders", UID: types.UID(tc.storeUID)}}, nil
			})
			c.Metadata = md
			if tc.credential {
				p, _ := platform.Resource(externalPolicies).Get(ctx, "snapshots", metav1.GetOptions{})
				_ = unstructured.SetNestedField(p.Object, "restorer", "spec", "credentials", "restoreSecretRef", "name")
				if _, err := platform.Resource(externalPolicies).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.action {
				p, _ := platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Get(ctx, "widget-snapshots", metav1.GetOptions{})
				_ = unstructured.SetNestedSlice(p.Object, []any{map[string]any{"exec": []any{"cli", "restore"}}}, "spec", "actions", "restore")
				if _, err := platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			source, err := as(c, resolverAPI).RestoreSubject(ctx, "app", "orders-snapshots")
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("want %q, got %v", tc.refused, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			a := source.ResourceAttributes
			if !source.External || !source.BesideAllowed || source.SubjectUID != "uid-orders" || source.DataSetUID != "set-1" ||
				a.Verb != "update" || a.Resource != "widgets" || a.Namespace != "app" || a.Name != "orders" || source.Identity.Name != "orders" {
				t.Fatalf("source: %+v", source)
			}
			if _, err := as(c, resolverAPI).CaptureSubject(ctx, "app", "orders-snapshots", nil); err == nil {
				t.Fatal("an External DataSet passed as a capture's subject")
			}
		})
	}
}

// A store may name its resource with more than the points do, such as "<region>/<id>" where the points name the bare
// ID: resourceIDPattern's one group is the resource. A store whose field does not match names no resource yet, and a
// pattern that does not compile or has other than one group fails the policy, which then registers nothing.
func TestAnExternalPointPolicysResourceIDPatternTakesTheResourceFromTheStoresField(t *testing.T) {
	ctx := t.Context()
	setPattern := func(t *testing.T, platform *dynamicfake.FakeDynamicClient, pattern string) {
		t.Helper()
		p, _ := platform.Resource(externalPolicies).Get(ctx, "snapshots", metav1.GetOptions{})
		subjects, _, _ := unstructured.NestedSlice(p.Object, "spec", "subjects")
		subjects[0].(map[string]any)["resourceIDPattern"] = pattern
		_ = unstructured.SetNestedSlice(p.Object, subjects, "spec", "subjects")
		if _, err := platform.Resource(externalPolicies).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	c, platform := externalEnv(t, widget("shop", "orders", "region-a/db-1", nil), widget("shop", "carts", "db-2", nil))
	setPattern(t, platform, `^[a-z0-9-]+/([0-9a-z-]+)$`)
	results, err := as(c, runnerAPI).ReconcileExternal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := states(results), "shop/carts-snapshots=ResourceUnknown shop/orders-snapshots=Observed"; got != want {
		t.Fatalf("%s\nwant %s", got, want)
	}
	ds, err := platform.Resource(sets).Namespace("shop").Get(ctx, "orders-snapshots", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := ds.GetAnnotations()[AnnotationExternalResource]; got != "db-1" {
		t.Fatalf("the DataSet names %q", got)
	}
	for pattern, refusal := range map[string]string{
		`^([a-z`:              "does not compile",
		`^[a-z0-9-]+/[a-z]+$`: "exactly one capture group",
		`^([a-z]+)/([a-z]+)$`: "exactly one capture group",
	} {
		c, platform := externalEnv(t, widget("shop", "orders", "region-a/db-1", nil))
		setPattern(t, platform, pattern)
		if _, err := as(c, runnerAPI).ReconcileExternal(ctx); err == nil || !strings.Contains(err.Error(), refusal) || !strings.Contains(err.Error(), "resourceIDPattern") {
			t.Fatalf("pattern %q: %v", pattern, err)
		}
		if list, _ := platform.Resource(sets).List(ctx, metav1.ListOptions{}); len(list.Items) != 0 {
			t.Fatalf("pattern %q registered %d DataSets", pattern, len(list.Items))
		}
	}
}

// A policy's tierAnnotation names the store's annotation that holds its tier: enrollment writes that tier on the
// store's External DataSet (yoink-backup.org/external-tier), follows it when it changes and removes it with the
// store's annotation. A subject's own tierAnnotation stands before the policy's.
func TestAnExternalDataSetCarriesTheTierItsStoreNames(t *testing.T) {
	ctx := t.Context()
	tiered := func(name, instance string, annotations map[string]string) *unstructured.Unstructured {
		w := widget("shop", name, instance, nil)
		w.SetAnnotations(annotations)
		return w
	}
	c, platform := externalEnv(t,
		tiered("orders", "db-1", map[string]string{"example.com/tier": "t1", "other.example/tier": "t3"}),
		tiered("carts", "db-2", nil),
		tiered("users", "db-3", map[string]string{"example.com/tier": ""}),
	)
	p, _ := platform.Resource(externalPolicies).Get(ctx, "snapshots", metav1.GetOptions{})
	_ = unstructured.SetNestedField(p.Object, "example.com/tier", "spec", "tierAnnotation")
	if _, err := platform.Resource(externalPolicies).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	tierOf := func(name string) (string, bool) {
		t.Helper()
		ds, err := platform.Resource(sets).Namespace("shop").Get(ctx, name+"-snapshots", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		v, ok := ds.GetAnnotations()[AnnotationExternalTier]
		return v, ok
	}
	reconcile := func() {
		t.Helper()
		if _, err := as(c, runnerAPI).ReconcileExternal(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	if v, ok := tierOf("orders"); v != "t1" {
		t.Fatalf("orders: %q %v", v, ok)
	}
	for _, name := range []string{"carts", "users"} {
		if v, ok := tierOf(name); ok {
			t.Fatalf("%s names no tier, its DataSet carries %q", name, v)
		}
	}
	// the store's tier changes, then goes
	orders, _ := platform.Resource(widgets).Namespace("shop").Get(ctx, "orders", metav1.GetOptions{})
	orders.SetAnnotations(map[string]string{"example.com/tier": "t2", "other.example/tier": "t3"})
	if _, err := platform.Resource(widgets).Namespace("shop").Update(ctx, orders, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if v, _ := tierOf("orders"); v != "t2" {
		t.Fatalf("orders after its change: %q", v)
	}
	// the subject's own annotation stands before the policy's
	p, _ = platform.Resource(externalPolicies).Get(ctx, "snapshots", metav1.GetOptions{})
	subjects, _, _ := unstructured.NestedSlice(p.Object, "spec", "subjects")
	subjects[0].(map[string]any)["tierAnnotation"] = "other.example/tier"
	_ = unstructured.SetNestedSlice(p.Object, subjects, "spec", "subjects")
	if _, err := platform.Resource(externalPolicies).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if v, _ := tierOf("orders"); v != "t3" {
		t.Fatalf("orders by its subject's annotation: %q", v)
	}
	orders, _ = platform.Resource(widgets).Namespace("shop").Get(ctx, "orders", metav1.GetOptions{})
	orders.SetAnnotations(nil)
	if _, err := platform.Resource(widgets).Namespace("shop").Update(ctx, orders, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if v, ok := tierOf("orders"); ok {
		t.Fatalf("orders names no tier any more, its DataSet carries %q", v)
	}
	ds, _ := platform.Resource(sets).Namespace("shop").Get(ctx, "orders-snapshots", metav1.GetOptions{})
	if ds.GetAnnotations()[AnnotationExternalResource] != "db-1" {
		t.Fatalf("the resource went with the tier: %v", ds.GetAnnotations())
	}
}

// A policy's resources are stores no Kubernetes object stands for: each gets an External DataSet of the name it gives,
// with the resource and the tier, and none of a subject's own. Reading them needs no right on a store kind. A
// resource whose DataSet a subject's store has gets none and raises the policy's condition ResourceConflict, and a
// DataSet whose entry went is deleted.
func TestAnExternalPointPolicysResourcesHaveDataSetsOfTheirOwn(t *testing.T) {
	ctx := t.Context()
	c, platform := externalEnv(t, widget("shop", "orders", "db-1", nil))
	setResources := func(entries ...any) {
		t.Helper()
		p, _ := platform.Resource(externalPolicies).Get(ctx, "snapshots", metav1.GetOptions{})
		if len(entries) == 0 {
			unstructured.RemoveNestedField(p.Object, "spec", "resources")
		} else {
			_ = unstructured.SetNestedSlice(p.Object, entries, "spec", "resources")
		}
		if _, err := platform.Resource(externalPolicies).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(id, namespace, name, tier string) any {
		e := map[string]any{"resourceID": id, "dataSet": map[string]any{"namespace": namespace, "name": name}}
		if tier != "" {
			e["tier"] = tier
		}
		return e
	}
	conflict := func() map[string]any {
		p, _ := platform.Resource(externalPolicies).Get(ctx, "snapshots", metav1.GetOptions{})
		conditions, _, _ := unstructured.NestedSlice(p.Object, "status", "conditions")
		for _, c := range conditions {
			if m := c.(map[string]any); m["type"] == ConditionResourceConflict {
				return m
			}
		}
		return nil
	}
	setResources(entry("db-9", "ops", "ledger-db", "t1"), entry("db-1", "shop", "orders-snapshots", ""))
	results, err := as(c, runnerAPI).ReconcileExternal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := states(results), "shop/orders-snapshots=Observed ops/ledger-db=Observed shop/orders-snapshots=ResourceConflict"; got != want {
		t.Fatalf("%s\nwant %s", got, want)
	}
	ds, err := platform.Resource(sets).Namespace("ops").Get(ctx, "ledger-db", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := readRegistration(ds)
	if spec.Points != "External" || spec.SubjectRef.Name != "" || spec.ProcedureRef.Name != "widget-snapshots" || ds.GetLabels()[LabelExternalPolicy] != "snapshots" ||
		ds.GetAnnotations()[AnnotationExternalResource] != "db-9" || ds.GetAnnotations()[AnnotationExternalTier] != "t1" || len(ds.GetOwnerReferences()) != 0 {
		t.Fatalf("the resource's DataSet: %v", ds.Object)
	}
	// the subject's DataSet stays the subject's, with one owner, and the policy says why the resource has none
	orders, _ := platform.Resource(sets).Namespace("shop").Get(ctx, "orders-snapshots", metav1.GetOptions{})
	if spec, _ := readRegistration(orders); spec.SubjectRef.Name != "orders" || len(orders.GetOwnerReferences()) != 1 || orders.GetAnnotations()[AnnotationExternalResource] != "db-1" {
		t.Fatalf("the subject's DataSet: %v", orders.Object)
	}
	if c := conflict(); c == nil || c["status"] != "True" || !strings.Contains(c["message"].(string), "shop/orders-snapshots") {
		t.Fatalf("the conflict: %v", c)
	}
	// the entries change: the resource that went loses its DataSet, the conflict clears, a subject's stays
	setResources(entry("db-8", "ops", "stock-db", ""))
	if _, err := as(c, runnerAPI).ReconcileExternal(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := platform.Resource(sets).Namespace("ops").Get(ctx, "ledger-db", metav1.GetOptions{}); err == nil {
		t.Fatal("the DataSet of a resource that went stays")
	}
	if _, err := platform.Resource(sets).Namespace("shop").Get(ctx, "orders-snapshots", metav1.GetOptions{}); err != nil {
		t.Fatalf("a subject's DataSet went: %v", err)
	}
	if c := conflict(); c == nil || c["status"] != "False" {
		t.Fatalf("the conflict once resolved: %v", c)
	}
	// a policy of resources alone reads no store kind
	p, _ := platform.Resource(externalPolicies).Get(ctx, "snapshots", metav1.GetOptions{})
	unstructured.RemoveNestedField(p.Object, "spec", "subjects")
	if _, err := platform.Resource(externalPolicies).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	platform.ClearActions()
	if _, err := as(c, runnerAPI).ReconcileExternal(ctx); err != nil {
		t.Fatal(err)
	}
	for _, a := range platform.Actions() {
		if a.GetResource().Resource == "widgets" {
			t.Fatalf("a policy of resources alone read %v", a)
		}
	}
	if _, err := platform.Resource(sets).Namespace("ops").Get(ctx, "stock-db", metav1.GetOptions{}); err != nil {
		t.Fatalf("the resource's DataSet: %v", err)
	}
}

// A point of a resource's External DataSet restores like a store's, and since no Kubernetes object stands for the
// resource, the DataSet does: the requester needs the right to update it, and the restore names it as its store.
func TestAResourcesExternalDataSetRestoresOnTheRightToUpdateIt(t *testing.T) {
	ctx := t.Context()
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
		"metadata": map[string]any{"namespace": "ops", "name": "ledger-db", "uid": "set-9", "generation": int64(1),
			"labels":      map[string]any{LabelExternalPolicy: "snapshots"},
			"annotations": map[string]any{AnnotationExternalResource: "db-9", AnnotationExternalPointResource: "true"}},
		"spec": map[string]any{"points": "External", "procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "widget-snapshots"}}}}
	c, platform := externalEnv(t, ds)
	p, _ := platform.Resource(externalPolicies).Get(ctx, "snapshots", metav1.GetOptions{})
	_ = unstructured.SetNestedField(p.Object, "restorer", "spec", "credentials", "restoreSecretRef", "name")
	if _, err := platform.Resource(externalPolicies).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	proc, _ := platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Get(ctx, "widget-snapshots", metav1.GetOptions{})
	_ = unstructured.SetNestedSlice(proc.Object, []any{map[string]any{"exec": []any{"cli", "restore"}}}, "spec", "actions", "restore")
	if _, err := platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Update(ctx, proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	source, err := as(c, resolverAPI).RestoreSubject(ctx, "ops", "ledger-db")
	if err != nil {
		t.Fatal(err)
	}
	a := source.ResourceAttributes
	if !source.External || source.SubjectUID != "set-9" || source.DataSetUID != "set-9" || source.Identity.Kind != "DataSet" || source.Identity.Name != "ledger-db" ||
		a.Verb != "update" || a.Group != sets.Group || a.Resource != "datasets" || a.Namespace != "ops" || a.Name != "ledger-db" {
		t.Fatalf("source: %+v", source)
	}
	// a DataSet without a subject that is no policy's resource is no store's
	unstructured.RemoveNestedField(ds.Object, "metadata", "annotations", AnnotationExternalPointResource)
	if _, err := platform.Resource(sets).Namespace("ops").Update(ctx, ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := as(c, resolverAPI).RestoreSubject(ctx, "ops", "ledger-db"); err == nil {
		t.Fatal("a DataSet of no store restored")
	}
}

// A store labelled for change tests (api.LabelChangeTest) gives its External DataSet the label, on creation and later;
// a store that drops it takes it off again.
func TestAnExternalDataSetCarriesItsStoresChangeTestLabel(t *testing.T) {
	labelled := widget("shop", "orders", "db-1", nil)
	labelled.SetLabels(map[string]string{api.LabelChangeTest: "true"})
	c, platform := externalEnv(t, labelled, widget("pay", "ledger", "db-2", nil))
	if _, err := as(c, runnerAPI).ReconcileExternal(t.Context()); err != nil {
		t.Fatal(err)
	}
	get := func(ns, name string) *unstructured.Unstructured {
		ds, err := platform.Resource(sets).Namespace(ns).Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	if got := get("shop", "orders-snapshots").GetLabels()[api.LabelChangeTest]; got != "true" {
		t.Fatalf("the labelled store's DataSet: %q", got)
	}
	if _, found := get("pay", "ledger-snapshots").GetLabels()[api.LabelChangeTest]; found {
		t.Fatal("an unlabelled store's DataSet carries the label")
	}
	ledger := widget("pay", "ledger", "db-2", nil)
	ledger.SetLabels(map[string]string{api.LabelChangeTest: "true"})
	orders := widget("shop", "orders", "db-1", nil)
	for _, w := range []*unstructured.Unstructured{ledger, orders} {
		if _, err := platform.Resource(widgets).Namespace(w.GetNamespace()).Update(t.Context(), w, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := as(c, runnerAPI).ReconcileExternal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := get("pay", "ledger-snapshots").GetLabels()[api.LabelChangeTest]; got != "true" {
		t.Fatalf("a store labelled later: %q", got)
	}
	ds := get("shop", "orders-snapshots")
	if _, found := ds.GetLabels()[api.LabelChangeTest]; found || ds.GetLabels()[LabelExternalPolicy] != "snapshots" {
		t.Fatalf("a store that dropped the label: %v", ds.GetLabels())
	}
}
