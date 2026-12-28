package chart

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// preservationClass declares a preservation class on the example values' plan.
var preservationClass = []string{
	"storageCatalog.plans.two-sites.preservation[0].name=long",
	"storageCatalog.plans.two-sites.preservation[0].siteRef=site-b",
	"storageCatalog.plans.two-sites.preservation[0].storeClass=records",
}

// Without a preservation class nothing of preservations is rendered; with one, nothing that was rendered changes but the
// plan that declares it.
func TestOnlyAPreservationClassRendersPreservations(t *testing.T) {
	without, with := render(t), render(t, preservationClass...)
	for _, o := range without {
		// the plans' schema knows the field whether or not a plan uses it
		if o["kind"] == "CustomResourceDefinition" && dig(o, "metadata", "name") == "backupplans.backup.yoink-backup.org" {
			continue
		}
		// the recipe cluster-state's script leaves Preservations out of a point whether or not a plan declares a class:
		// their objects outlive the class
		if o["kind"] == "ClusterBackupRuntime" && dig(o, "metadata", "name") == "cluster-state" {
			o = (&unstructured.Unstructured{Object: o}).DeepCopy().Object
			unstructured.RemoveNestedField(o, "spec", "files", "items", "cluster_state.py")
		}
		body, err := yaml.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		if s := string(body); strings.Contains(s, "preservation") || strings.Contains(s, "Preservation") || strings.Contains(s, "preserver") {
			t.Errorf("without a class %v %v is about preservations", o["kind"], dig(o, "metadata", "name"))
		}
	}
	id := func(o object) string {
		ns, _ := dig(o, "metadata", "namespace").(string)
		return o["kind"].(string) + " " + ns + "/" + dig(o, "metadata", "name").(string)
	}
	rendered := map[string]object{}
	for _, o := range with {
		rendered[id(o)] = o
	}
	for _, o := range without {
		got, ok := rendered[id(o)]
		delete(rendered, id(o))
		// the plan declares the class, and the copier judges its copies' locks by the reader's tolerance
		copier := o["kind"] == "CronJob" && dig(o, "metadata", "name") == "backup-copier"
		if !ok || (o["kind"] != "BackupPlan" && !copier && !reflect.DeepEqual(got, o)) {
			t.Errorf("a class changes %s", id(o))
		}
	}
	var added []string
	for name := range rendered {
		added = append(added, name)
	}
	slices.Sort(added)
	want := []string{
		"ClusterRole /yoink-point-preserver", "ClusterRole /yoink-preservation-reader", "ClusterRole /yoink-preservation-remover",
		"ClusterRole /yoink-preservations", "ClusterRoleBinding /yoink-preservation-reader", "ClusterRoleBinding /yoink-preservations",
		"CustomResourceDefinition /preservations.backup.yoink-backup.org",
		"MutatingAdmissionPolicy /yoink-preservation-requester", "MutatingAdmissionPolicyBinding /yoink-preservation-requester",
		"ValidatingAdmissionPolicy /yoink-preservations", "ValidatingAdmissionPolicyBinding /yoink-preservations",
	}
	if !slices.Equal(added, want) {
		t.Errorf("a class adds %v, want %v", added, want)
	}
	args := func(objects []object) any {
		return dig(named(t, objects, "CronJob", "backup-copier"), "spec", "jobTemplate", "spec", "template", "spec", "containers", 0, "args")
	}
	old, got := args(without).([]any), args(with).([]any)
	if !reflect.DeepEqual(got, append(slices.Clone(old), "--tolerance=15m")) {
		t.Errorf("a class changes the copier's arguments from %v to %v", old, got)
	}
	plan := named(t, with, "BackupPlan", "two-sites")
	if dig(plan, "spec", "preservation", 0, "name") != "long" {
		t.Errorf("the plan declares %v", dig(plan, "spec"))
	}
	// deleting a Preservation ends the measuring of its copy, so it is a right of its own, which the preserver lacks
	verbs := func(role string) (out []any) {
		for _, rule := range dig(named(t, with, "ClusterRole", role), "rules").([]any) {
			out = append(out, dig(rule, "verbs").([]any)...)
		}
		return out
	}
	if slices.Contains(verbs("yoink-point-preserver"), any("delete")) {
		t.Error("a preserver deletes preservations")
	}
	if got := verbs("yoink-preservation-remover"); !slices.Equal(got, []any{"get", "list", "delete"}) {
		t.Errorf("the remover's verbs %v", got)
	}
	// the right to preserve is bound by nobody of the chart's, and grants no status, which the copier alone writes
	for _, rule := range dig(named(t, with, "ClusterRole", "yoink-point-preserver"), "rules").([]any) {
		for _, r := range dig(rule, "resources").([]any) {
			if strings.HasSuffix(r.(string), "/status") {
				t.Errorf("a preserver writes %v", r)
			}
		}
	}
}

// On a real API server: admission stamps the person on a Preservation and refuses another name, a request without a
// reason or with too long a one, and any change of a request. Skipped without the binaries.
func TestAPreservationRecordsWhoAskedAndWhyAndDoesNotChange(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	config := apiServerConfig(t, assets)
	admin, err := dynamic.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	person := rest.CopyConfig(config)
	person.Impersonate = rest.ImpersonationConfig{UserName: "alice", Groups: []string{"system:masters", "system:authenticated"}}
	alice, err := dynamic.NewForConfig(person)
	if err != nil {
		t.Fatal(err)
	}
	resources := map[string]schema.GroupVersionResource{}
	for kind, resource := range map[string]string{
		"MutatingAdmissionPolicy": "mutatingadmissionpolicies", "MutatingAdmissionPolicyBinding": "mutatingadmissionpolicybindings",
		"ValidatingAdmissionPolicy": "validatingadmissionpolicies", "ValidatingAdmissionPolicyBinding": "validatingadmissionpolicybindings",
	} {
		resources[kind] = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: resource}
	}
	for _, o := range render(t, preservationClass...) {
		name, _ := dig(o, "metadata", "name").(string)
		switch gvr, policy := resources[o["kind"].(string)]; {
		case o["kind"] == "CustomResourceDefinition" && name == "preservations.backup.yoink-backup.org":
			if _, err := admin.Resource(crdResource).Create(t.Context(), &unstructured.Unstructured{Object: o}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			established(t, admin, name)
		case policy && strings.HasPrefix(name, "yoink-preservation"):
			if _, err := admin.Resource(gvr).Create(t.Context(), &unstructured.Unstructured{Object: o}, metav1.CreateOptions{}); err != nil {
				t.Fatalf("%s %s: %v", o["kind"], name, err)
			}
		}
	}
	preservations := alice.Resource(api.Preservations).Namespace("default")
	request := func(name string, change func(spec map[string]any)) (*unstructured.Unstructured, error) {
		spec := map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "point": "sha256:" + strings.Repeat("a", 64),
			"class": "long", "reason": "incident 7"}
		change(spec)
		return preservations.Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.Group + "/" + api.Version, "kind": "Preservation", "metadata": map[string]any{"name": name}, "spec": spec,
		}}, metav1.CreateOptions{})
	}
	refused := func(spec map[string]any) { spec["requestedBy"] = "bob" }
	// the API server takes new policies into effect within seconds
	deadline := time.Now().Add(30 * time.Second)
	for i := 0; ; i++ {
		if _, err := request("probe-"+string(rune('a'+i%26))+string(rune('a'+i/26)), refused); err != nil && strings.Contains(err.Error(), "records who requested it") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a request in another's name is taken")
		}
		time.Sleep(200 * time.Millisecond)
	}
	// and the mutating one takes the new kind once the server has published its schema
	deadline = time.Now().Add(30 * time.Second)
	made, err := request("keep", func(map[string]any) {})
	for ; err != nil && strings.Contains(err.Error(), "Kind=Preservation not found"); made, err = request("keep", func(map[string]any) {}) {
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if by, _, _ := unstructured.NestedString(made.Object, "spec", "requestedBy"); by != "alice" {
		t.Fatalf("requested by %q", by)
	}
	for name, change := range map[string]func(map[string]any){
		"without a reason": func(s map[string]any) { delete(s, "reason") },
		"an empty reason":  func(s map[string]any) { s["reason"] = "" },
		"a long reason":    func(s map[string]any) { s["reason"] = strings.Repeat("x", 257) },
		"no point":         func(s map[string]any) { s["point"] = "latest" },
	} {
		if _, err := request("refused", change); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	if err := unstructured.SetNestedField(made.Object, "another reason", "spec", "reason"); err != nil {
		t.Fatal(err)
	}
	if _, err := preservations.Update(t.Context(), made, metav1.UpdateOptions{}); err == nil || !strings.Contains(err.Error(), "does not change") {
		t.Errorf("a changed request: %v", err)
	}
}
