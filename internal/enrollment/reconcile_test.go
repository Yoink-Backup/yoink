package enrollment

import (
	"github.com/Yoink-Backup/yoink/internal/api"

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

func TestReconcileRetainsIdentityAndRefusesAmbiguousOrReplacedSubjects(t *testing.T) {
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
	disco.Resources = []*metav1.APIResourceList{{GroupVersion: "test.example/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}}}}
	platform := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{sets: "DataSetList", policies: "BackupEnrollmentPolicyList", api.BackupQuotas: "BackupQuotaList"})
	p := &unstructured.Unstructured{Object: map[string]any{"apiVersion": policies.GroupVersion().String(), "kind": "BackupEnrollmentPolicy", "metadata": map[string]any{"name": "shared"},
		"spec": map[string]any{"subjects": []any{map[string]any{"apiVersion": "test.example/v1", "kind": "Widget"}},
			"instanceAnnotation": map[string]any{"key": "test.example/enrollment", "values": []any{"enabled", "disabled"}},
			"defaultEnrollment":  map[string]any{"otherwise": "enabled"}, "procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "widget"},
			"tierAssignment": map[string]any{"otherwise": "daily"}}}}
	_, err := platform.Resource(policies).Create(ctx, p, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	proc := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "ClusterBackupProcedure",
		"metadata": map[string]any{"name": "widget"}, "spec": map[string]any{"subjectTypes": []any{map[string]any{"apiVersion": "test.example/v1", "kind": "Widget"}}}}}
	_, err = platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Create(ctx, proc, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := Controller{Cluster: "one", Metadata: md, Discovery: disco, Platform: platform}
	pass := func(want string) {
		t.Helper()
		results, err := as(c, runnerAPI).Reconcile(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || results[0].State != want {
			t.Fatalf("result %+v, want %s", results, want)
		}
		obj, err := platform.Resource(sets).Namespace("app").Get(ctx, "source", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		id, _, _ := unstructured.NestedString(obj.Object, "status", "enrollment", "subjectUID")
		if id != "original" {
			t.Fatalf("lost subject identity: %q", id)
		}
	}
	disco.Resources = append(disco.Resources, &metav1.APIResourceList{GroupVersion: sets.GroupVersion().String(), APIResources: []metav1.APIResource{{Name: "datasets", Kind: "DataSet", Namespaced: true}}})
	platform.ClearActions()
	preview, err := as(c, coverageAPI).Preview(t.Context(), nil)
	if err != nil || !preview.BindingAPIServed || len(preview.Results) != 1 || preview.Results[0].State != "WouldRegister" {
		t.Fatalf("active policy preview: %+v, %v", preview, err)
	}
	if got := preview.Results[0]; got.Policy != "shared" || got.Tier != "daily" || got.SubjectKind != "Widget" || got.SubjectName != "source" {
		t.Fatalf("missing subject or policy provenance: %+v", got)
	}
	replacement := p.DeepCopy()
	if err := unstructured.SetNestedField(replacement.Object, "disabled", "spec", "defaultEnrollment", "otherwise"); err != nil {
		t.Fatal(err)
	}
	preview, err = as(c, coverageAPI).Preview(t.Context(), replacement)
	if err != nil || len(preview.Results) != 1 || preview.Results[0].State != "Disabled" {
		t.Fatalf("replacement preview: %+v, %v", preview, err)
	}
	for _, action := range platform.Actions() {
		if action.GetVerb() != "get" && action.GetVerb() != "list" {
			t.Fatalf("preview wrote %v", action)
		}
	}
	pass("Registered")
	owned := func() []metav1.OwnerReference {
		t.Helper()
		obj, err := platform.Resource(sets).Namespace("app").Get(ctx, "source", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return obj.GetOwnerReferences()
	}
	// the DataSet enrollment makes is its subject's child, so Argo CD shows it under the subject and deleting the
	// subject removes it
	if refs := owned(); len(refs) != 1 || refs[0].UID != "original" || refs[0].Kind != "Widget" || refs[0].APIVersion != "test.example/v1" ||
		refs[0].Name != "source" || refs[0].Controller == nil || !*refs[0].Controller {
		t.Fatalf("the enrolled DataSet is owned by its subject: %+v", refs)
	}
	platform.ClearActions()
	pass("Registered")
	for _, action := range platform.Actions() {
		if action.GetVerb() == "update" || action.GetVerb() == "create" {
			t.Fatalf("repeated write: %v", action)
		}
	}
	// an External DataSet of the same subject, whose points someone else makes, is no second registration: the subject
	// stays registered by its Sealed DataSet alone, neither ambiguous nor counted twice
	observed := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
		"metadata": map[string]any{"namespace": "app", "name": "source-snapshots"},
		"spec": map[string]any{"points": "External", "subjectRef": map[string]any{"apiVersion": "test.example/v1", "kind": "Widget", "name": "source"},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "widget-snapshots"}}}}
	if _, err := platform.Resource(sets).Namespace("app").Create(ctx, observed, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass("Registered")
	if got, _ := platform.Resource(sets).Namespace("app").Get(ctx, "source-snapshots", metav1.GetOptions{}); got.Object["status"] != nil {
		t.Fatalf("an External DataSet got an enrollment status: %v", got.Object["status"])
	}
	// and nothing restores from it: the platform holds no point of it
	if _, err := as(c, resolverAPI).RestoreSubject(ctx, "app", "source-snapshots"); err == nil {
		t.Fatal("a Restore of an External DataSet passed admission")
	}
	// a DataSet enrollment made before it named an owner gets one
	orphan, _ := platform.Resource(sets).Namespace("app").Get(ctx, "source", metav1.GetOptions{})
	orphan.SetOwnerReferences(nil)
	if _, err := platform.Resource(sets).Namespace("app").Update(ctx, orphan, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass("Registered")
	if refs := owned(); len(refs) != 1 || refs[0].UID != "original" {
		t.Fatalf("the enrolled DataSet is adopted by its subject: %+v", refs)
	}
	subject, err := as(c, resolverAPI).RestoreSubject(ctx, "app", "source")
	if err != nil || subject.Namespace != "app" || subject.Resource != "widgets" || subject.Group != "test.example" || subject.Name != "source" || subject.Verb != "update" {
		t.Fatalf("wrong subject authorization %+v: %v", subject, err)
	}
	if want := (Identity{Cluster: "one", Namespace: "app", APIVersion: "test.example/v1", Kind: "Widget", Name: "source"}); subject.Identity != want {
		t.Fatalf("a restore binds to the data set's identity %v, got %v", want, subject.Identity)
	}
	// the procedure declares no beside, so a restore beside the live data is refused; once it declares the new store, it is not
	if subject.BesideAllowed || subject.Procedure != (Procedure{Kind: "ClusterBackupProcedure", Name: "widget"}) {
		t.Fatalf("an undeclared beside is refused, naming the procedure: %+v", subject)
	}
	besideOf(proc)
	if _, err := platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Update(ctx, proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if subject, err := as(c, resolverAPI).RestoreSubject(ctx, "app", "source"); err != nil || !subject.BesideAllowed {
		t.Fatalf("a procedure that declares beside lets a restore beside through: %+v, %v", subject, err)
	}
	sub.Annotations = map[string]string{"test.example/enrollment": "disabled"}
	if _, err := as(c, resolverAPI).RestoreSubject(ctx, "app", "source"); err == nil {
		t.Fatal("opt-out must take effect before status catches up")
	}
	pass("Disabled")
	sub.UID = "replacement"
	pass("SubjectReplaced")
	sub.UID = "original"
	sub.Annotations = nil
	overlap := p.DeepCopy()
	overlap.SetName("duplicate")
	if _, err := platform.Resource(policies).Create(ctx, overlap, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass("Ambiguous")
}
