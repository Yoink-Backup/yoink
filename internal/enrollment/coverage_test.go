package enrollment

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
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

// coverageCluster is a cluster with widgets and gadgets that one policy each selects: in namespace app a registered
// widget, one without a DataSet, an opted-out one, an opted-out one with observed points, one whose DataSet names
// another procedure and a registered gadget; in namespace lab a widget without a DataSet.
type coverageCluster struct {
	Controller
	metadata *metadatafake.FakeMetadataClient
	platform *dynamicfake.FakeDynamicClient
}

func newCoverageCluster(t *testing.T) coverageCluster {
	t.Helper()
	subjects := map[string][]*metav1.PartialObjectMetadata{}
	add := func(resource, namespace, name string, annotations map[string]string) {
		subjects[resource] = append(subjects[resource], &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name, UID: types.UID(namespace + "/" + resource + "/" + name), Annotations: annotations}})
	}
	off := map[string]string{"test.example/enrollment": "disabled"}
	add("widgets", "app", "registered", nil)
	add("widgets", "app", "fresh", nil)
	add("widgets", "app", "opted", off)
	add("widgets", "app", "observed", off)
	add("widgets", "app", "mismatched", nil)
	add("widgets", "lab", "scratch", nil)
	add("gadgets", "app", "gadget", nil)
	md := metadatafake.NewSimpleMetadataClient(runtime.NewScheme())
	md.PrependReactor("list", "*", func(a kt.Action) (bool, runtime.Object, error) {
		list := &metav1.List{}
		for _, s := range subjects[a.GetResource().Resource] {
			if a.GetNamespace() == "" || a.GetNamespace() == s.Namespace {
				list.Items = append(list.Items, runtime.RawExtension{Object: s})
			}
		}
		return true, list, nil
	})
	md.PrependReactor("get", "namespaces", func(a kt.Action) (bool, runtime.Object, error) {
		return true, &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: a.(kt.GetAction).GetName()}}, nil
	})
	disco := &fakediscovery.FakeDiscovery{Fake: &kt.Fake{}}
	disco.Resources = []*metav1.APIResourceList{
		{GroupVersion: "test.example/v1", APIResources: []metav1.APIResource{
			{Name: "widgets", Kind: "Widget", Namespaced: true}, {Name: "gadgets", Kind: "Gadget", Namespaced: true}}},
		{GroupVersion: sets.GroupVersion().String(), APIResources: []metav1.APIResource{{Name: "datasets", Kind: "DataSet", Namespaced: true}}},
	}
	object := func(kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
		metadata := map[string]any{"name": name}
		if namespace != "" {
			metadata["namespace"] = namespace
		}
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": sets.GroupVersion().String(), "kind": kind, "metadata": metadata, "spec": spec}}
	}
	policy := func(name, kind string) *unstructured.Unstructured {
		return object("BackupEnrollmentPolicy", "", name, map[string]any{
			"subjects":           []any{map[string]any{"apiVersion": "test.example/v1", "kind": kind}},
			"instanceAnnotation": map[string]any{"key": "test.example/enrollment", "values": []any{"enabled", "disabled"}},
			"defaultEnrollment":  map[string]any{"otherwise": "enabled"}, "procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": strings.ToLower(kind)},
			"tierAssignment": map[string]any{"otherwise": "daily"}})
	}
	procedure := func(name, kind string) *unstructured.Unstructured {
		return object("ClusterBackupProcedure", "", name, map[string]any{"subjectTypes": []any{map[string]any{"apiVersion": "test.example/v1", "kind": kind}}})
	}
	set := func(name, kind, subjectName, procedureName, points string) *unstructured.Unstructured {
		spec := map[string]any{"subjectRef": map[string]any{"apiVersion": "test.example/v1", "kind": kind, "name": subjectName},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": procedureName}}
		if points != "" {
			spec["points"] = points
		}
		return object("DataSet", "app", name, spec)
	}
	platform := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{sets: "DataSetList", policies: "BackupEnrollmentPolicyList", api.BackupQuotas: "BackupQuotaList", api.BackupTiers: "BackupTierList"},
		policy("widgets", "Widget"), policy("gadgets", "Gadget"), procedure("widget", "Widget"), procedure("gadget", "Gadget"),
		set("registered", "Widget", "registered", "widget", ""), set("mismatched", "Widget", "mismatched", "other", ""),
		set("observed-external", "Widget", "observed", "widget", api.PointsExternal), set("gadget", "Gadget", "gadget", "gadget", ""))
	return coverageCluster{Controller{Cluster: "one", Metadata: md, Discovery: disco, Platform: platform}, md, platform}
}

func forbidden(resource string) (bool, runtime.Object, error) {
	return true, nil, apierrors.NewForbidden(corev1.Resource(resource), "", nil)
}

// subjectStates are a report's subjects as "<namespace>/<name> <state>".
func subjectStates(subjects []Subject) []string {
	out := []string{}
	for _, s := range subjects {
		out = append(out, s.Namespace+"/"+s.Name+" "+s.State)
	}
	return out
}

func wantStates(t *testing.T, what string, got []Subject, want ...string) {
	t.Helper()
	if !slices.Equal(subjectStates(got), append([]string{}, want...)) {
		t.Errorf("%s: got %q, want %q", what, subjectStates(got), want)
	}
}

func TestCoverageListsEverySelectedSubjectWithoutARegisteredDataSet(t *testing.T) {
	c := newCoverageCluster(t)
	report, err := c.Coverage(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	wantStates(t, "without a backup", report.Unprotected, "app/fresh WouldRegister", "app/mismatched ProcedureMismatch", "lab/scratch WouldRegister")
	wantStates(t, "opted out", report.OptedOut, "app/observed ObservedOnly", "app/opted Disabled")
	wantStates(t, "not known", report.Unknown)
	if report.Cluster != "one" || report.Policies != 2 || report.Subjects != 7 || report.Registered != 2 || len(report.Unread) != 0 {
		t.Errorf("counts: %+v", report)
	}
	fresh, mismatched := report.Unprotected[0], report.Unprotected[1]
	if fresh.DataSet != "" || fresh.Kind != "Widget" || fresh.APIVersion != "test.example/v1" || fresh.Policy != "widgets" || mismatched.DataSet != "mismatched" {
		t.Errorf("subjects: %+v %+v", fresh, mismatched)
	}
	for _, s := range append(slices.Clone(report.Unprotected), report.OptedOut...) {
		if report.Reasons[s.State] == "" {
			t.Errorf("no reason for %s", s.State)
		}
	}
	for _, a := range append(c.platform.Actions(), c.metadata.Actions()...) {
		if a.GetVerb() != "get" && a.GetVerb() != "list" {
			t.Errorf("coverage wrote: %v", a)
		}
	}
}

func TestCoverageOfANamespaceReadsOnlyThatNamespace(t *testing.T) {
	c := newCoverageCluster(t)
	report, err := c.Coverage(t.Context(), "lab")
	if err != nil {
		t.Fatal(err)
	}
	wantStates(t, "without a backup", report.Unprotected, "lab/scratch WouldRegister")
	wantStates(t, "opted out", report.OptedOut)
	for _, a := range append(c.platform.Actions(), c.metadata.Actions()...) {
		if r := a.GetResource().Resource; (r == "widgets" || r == "gadgets" || r == "datasets") && a.GetNamespace() != "lab" {
			t.Errorf("read outside the namespace: %v", a)
		}
	}
}

// A kind the caller may not list is said to be unread; its DataSets are not reported as if no policy selected them.
func TestCoverageNamesTheKindsTheCallerMayNotList(t *testing.T) {
	c := newCoverageCluster(t)
	c.metadata.PrependReactor("list", "gadgets", func(kt.Action) (bool, runtime.Object, error) { return forbidden("gadgets") })
	report, err := c.Coverage(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	wantStates(t, "without a backup", report.Unprotected, "app/fresh WouldRegister", "app/mismatched ProcedureMismatch", "lab/scratch WouldRegister")
	wantStates(t, "not known", report.Unknown)
	if len(report.Unread) != 1 || !strings.Contains(report.Unread[0], "gadgets.test.example") || report.Subjects != 6 {
		t.Errorf("unread: %q, %d subjects", report.Unread, report.Subjects)
	}
}

func TestCoverageSaysNothingWhenTheCallerMayNotListDataSetsOrPolicies(t *testing.T) {
	for _, resource := range []string{"datasets", "backupenrollmentpolicies"} {
		c := newCoverageCluster(t)
		c.platform.PrependReactor("list", resource, func(kt.Action) (bool, runtime.Object, error) { return forbidden(resource) })
		if report, err := c.Coverage(t.Context(), ""); !apierrors.IsForbidden(err) {
			t.Errorf("%s: %+v, %v", resource, report, err)
		}
	}
}

func TestCoverageKeepsAGapWhoseProcedureTheCallerMayNotGet(t *testing.T) {
	c := newCoverageCluster(t)
	c.platform.PrependReactor("get", "clusterbackupprocedures", func(a kt.Action) (bool, runtime.Object, error) {
		if a.(kt.GetAction).GetName() == "widget" {
			return forbidden("clusterbackupprocedures")
		}
		return false, nil, nil
	})
	report, err := c.Coverage(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	// without a DataSet a subject has no backup, whatever its procedure says; with one, its state is not known
	wantStates(t, "without a backup", report.Unprotected, "app/fresh Unregistered", "lab/scratch Unregistered")
	wantStates(t, "not known", report.Unknown, "app/mismatched Unknown", "app/registered Unknown")
	if report.Registered != 1 || len(report.Unread) != 1 || !strings.Contains(report.Unread[0], "ClusterBackupProcedure widget") {
		t.Errorf("%+v", report)
	}
}

func TestCoverageDoesNotGuessTheOptOutOfANamespaceTheCallerMayNotGet(t *testing.T) {
	c := newCoverageCluster(t)
	c.metadata.PrependReactor("get", "namespaces", func(a kt.Action) (bool, runtime.Object, error) {
		if a.(kt.GetAction).GetName() == "lab" {
			return forbidden("namespaces")
		}
		return false, nil, nil
	})
	report, err := c.Coverage(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	wantStates(t, "not known", report.Unknown, "lab/scratch Unknown")
	if len(report.Unread) != 1 || !strings.Contains(report.Unread[0], "Namespace lab") {
		t.Errorf("unread: %q", report.Unread)
	}
}

// Tiers and quotas only refine a state: without them the gaps stay listed, and the report says what it could not check.
func TestCoverageWithoutTiersAndQuotasStillListsTheGaps(t *testing.T) {
	c := newCoverageCluster(t)
	p, err := c.platform.Resource(policies).Get(t.Context(), "widgets", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(p.Object, "test.example/tier", "spec", "instanceTierAnnotation", "key"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.platform.Resource(policies).Update(t.Context(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, resource := range []string{"backuptiers", "backupquotas"} {
		c.platform.PrependReactor("list", resource, func(kt.Action) (bool, runtime.Object, error) { return forbidden(resource) })
	}
	report, err := c.Coverage(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	wantStates(t, "without a backup", report.Unprotected, "app/fresh WouldRegister", "app/mismatched ProcedureMismatch", "lab/scratch WouldRegister")
	if len(report.Unread) != 2 {
		t.Errorf("unread: %q", report.Unread)
	}
}

// The enrollment's passes never act on a partial read.
func TestReconcileStillFailsOnARefusedList(t *testing.T) {
	c := newCoverageCluster(t)
	c.metadata.PrependReactor("list", "gadgets", func(kt.Action) (bool, runtime.Object, error) { return forbidden("gadgets") })
	if _, err := c.Reconcile(t.Context()); !apierrors.IsForbidden(err) {
		t.Fatal(err)
	}
}
