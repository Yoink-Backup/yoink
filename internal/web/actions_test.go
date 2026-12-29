package web

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/shell"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

func TestTheCopyableCommandsQuoteWhatTheyCarry(t *testing.T) {
	hostile := "x\nEOF\nrm -rf / ;$(id)"
	if got := shell.Word(hostile); !strings.HasPrefix(got, "'") || strings.Count(got, "'")%2 != 0 {
		t.Errorf("shell word %q", got)
	}
	if got := shell.Word("sha256:" + strings.Repeat("a", 64)); strings.Contains(got, "'") {
		t.Errorf("a point ID needs no quotes: %q", got)
	}
	if got := mcpCall("stop_run", map[string]string{"run": hostile}); strings.Contains(got, "\n") || !strings.Contains(got, `\nEOF\n`) {
		t.Errorf("MCP arguments are JSON: %q", got)
	}
	yaml := toYAML(map[string]any{"spec": map[string]any{"reason": hostile}}, "")
	if strings.Count(yaml, "\n") != 2 || !strings.Contains(yaml, `"x\nEOF\nrm -rf / ;$(id)"`) {
		t.Errorf("a YAML value stays on its line: %q", yaml)
	}
}

// A restore's form offers what the cluster's admission admits: admission refuses a person's Restore of a store they may
// not update, and a separate copy without the right to create a store of its kind, so the form asks the cluster for
// those rights too and says which of them the person lacks.
func TestARestoresFormAsksForTheStoreRightsAdmissionRequires(t *testing.T) {
	granted := map[string]bool{}
	cluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/stores.example.com/v1":
			_ = json.NewEncoder(w).Encode(metav1.APIResourceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"}, GroupVersion: "stores.example.com/v1",
				APIResources: []metav1.APIResource{{Name: "databases", Kind: "Database", Namespaced: true}, {Name: "databases/status", Kind: "Database", Namespaced: true}}})
		case "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
			var review authorizationv1.SelfSubjectAccessReview
			if err := json.NewDecoder(r.Body).Decode(&review); err != nil || review.Spec.ResourceAttributes == nil {
				t.Errorf("an access review the console sent: %v", err)
				return
			}
			attrs := review.Spec.ResourceAttributes
			if attrs.Namespace != "shop" || (attrs.Verb == "update") != (attrs.Name == "orders") {
				t.Errorf("an access review of %+v", attrs)
			}
			review.Status.Allowed = granted[attrs.Verb+" "+attrs.Resource]
			_ = json.NewEncoder(w).Encode(review)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cluster.Close()
	core, err := kubernetes.NewForConfig(&rest.Config{Host: cluster.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
	if err != nil {
		t.Fatal(err)
	}
	set := statusview.DataSet{Namespace: "shop", Name: "orders", Binding: &statusview.ProcedureBinding{State: "Registered",
		Subject: statusview.ResourceRef{APIVersion: "stores.example.com/v1", Kind: "Database", Name: "orders"}}}
	jobs := Jobs{Enabled: true, Origin: "https://console.example", Holders: RightHolders{"create restores." + api.Group: "backup-operators", "update databases.stores.example.com": "store-owners"}}
	const update, create = "update databases/orders in namespace shop (its store)", "create databases in namespace shop (the copy's store)"
	for _, tc := range []struct {
		grant                  string
		test, beside           bool
		lacksTest, lacksBeside string
		holderTest             string
	}{
		// nothing: every right is missing, so none is singled out
		{"", false, false, "", "", ""},
		// the right to create Restores alone is the right to test a restore, not to keep one
		{"create restores", true, false, "", update + ", and " + create, ""},
		{"update databases", true, false, "", create, ""},
		{"create databases", true, true, "", "", ""},
	} {
		if tc.grant != "" {
			granted[tc.grant] = true
		}
		rights := actionRights(t.Context(), core, jobs, set)
		test, beside := rights[doTest], rights[doBeside]
		if test.May() != tc.test || beside.May() != tc.beside || test.Lacks != tc.lacksTest || beside.Lacks != tc.lacksBeside || (!tc.test && tc.grant != "" && test.Holder != tc.holderTest) {
			t.Errorf("granted up to %q: a restore test %+v, a separate copy %+v", tc.grant, test, beside)
		}
		if want := "create restores in namespace shop"; test.Needs != want || beside.Needs != want+", and "+update+", and "+create {
			t.Errorf("the rights the forms name: %q and %q", test.Needs, beside.Needs)
		}
	}
	// a store whose kind the cluster does not serve to the person is one they may not change
	set.Binding.Subject.APIVersion = "gone.example.com/v1"
	if rights := actionRights(t.Context(), core, jobs, set); !rights[doTest].May() || rights[doBeside].May() || !strings.HasPrefix(rights[doBeside].Lacks, "update the store Database orders") {
		t.Errorf("a store of a kind the cluster does not serve: %+v", rights)
	}
}

func TestKubectlExamplesPreserveDataSetNames(t *testing.T) {
	for _, name := range []string{"true", "on", "null", "0123", "0x10", "payments"} {
		v := &dataSetPage{Record: dataSetRecord{DataSet: statusview.DataSet{Namespace: "shop", Name: name}}}
		for _, kind := range []string{doBackup, doTest, doBeside} {
			form := v.dataSetAction(kind, "", nil, "", nil, nil)
			i := slices.IndexFunc(form.Equivalents, func(e equivalent) bool { return e.Tool == "kubectl" })
			if i < 0 {
				t.Fatalf("%s form has no kubectl example", kind)
			}
			eq := form.Equivalents[i]
			_, manifest, ok := strings.Cut(eq.Text+eq.Argument+eq.Tail, "<<'EOF'\n")
			if !ok {
				t.Fatalf("%s example lacks a manifest", kind)
			}
			var object map[string]any
			if err := yaml.Unmarshal([]byte(strings.TrimSuffix(manifest, "EOF")), &object); err != nil {
				t.Fatal(err)
			}
			got, _, err := unstructured.NestedString(object, "spec", "dataSetRef", "name")
			if err != nil || got != name {
				t.Errorf("%s example for %q: decoded name %q, error %v", kind, name, got, err)
			}
		}
	}
}

func TestRestoreFormsSupplyValidNamesForLongDataSets(t *testing.T) {
	ds := strings.Repeat(strings.Repeat("a", 59)+".", 4) + "east"
	v := &dataSetPage{Record: dataSetRecord{DataSet: statusview.DataSet{Namespace: "shop", Name: ds}}}
	for _, kind := range []string{doTest, doBeside} {
		f := v.dataSetAction(kind, "", nil, "", nil, nil)
		var name string
		for _, field := range f.Fields {
			if field[0] == "requestName" {
				name = field[1]
			}
		}
		if problems := validation.IsDNS1123Subdomain(name); len(problems) != 0 {
			t.Errorf("%s form has invalid Restore name %q: %v", kind, name, problems)
		}
	}
}

func TestRestorePickerKeepsItsDefaultWhenTheNewestPointsTie(t *testing.T) {
	finished := metav1.Now()
	earlier := metav1.NewTime(finished.Add(-time.Minute))
	point := func(id string, at *metav1.Time) archive.RecoveryPoint {
		return archive.RecoveryPoint{Spec: archive.RecoveryPointSpec{DataSet: archive.PointDataSet{Name: "db"}, ID: id, Finished: at}}
	}
	points := []archive.RecoveryPoint{point("b", &finished), point("older", &earlier), point("a", &finished)}
	for range 2 {
		sealed := sealedPoints(nil, points, "db", nil)
		for _, requested := range []string{"", "b"} {
			var form actionForm
			want := cmp.Or(requested, "a")
			if got := form.choosePoint(sealed, requested); got != want {
				t.Errorf("requested %q: selected %q, want %q", requested, got, want)
			}
			for _, choice := range form.Points {
				if newest := strings.Contains(choice.Label, " · newest · "); newest != (choice.ID != "older") {
					t.Errorf("incorrect newest label for %q: %q", choice.ID, choice.Label)
				}
				if choice.Selected != (choice.ID == want) {
					t.Errorf("choice %q selected = %t, want selection %q", choice.ID, choice.Selected, want)
				}
			}
		}
		slices.Reverse(points)
	}
}

func BenchmarkSealedPoints(b *testing.B) {
	for _, size := range []int{1000, 10000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			points := make([]archive.RecoveryPoint, size)
			finished := metav1.Now()
			for i := range points {
				points[i].Spec = archive.RecoveryPointSpec{
					DataSet:  archive.PointDataSet{Name: "db"},
					ID:       fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(fmt.Sprint(i)))),
					Finished: &finished,
				}
			}
			for b.Loop() {
				if got := len(sealedPoints(nil, points, "db", nil)); got != size {
					b.Fatalf("got %d points, want %d", got, size)
				}
			}
		})
	}
}
