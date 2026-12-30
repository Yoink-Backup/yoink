package restoreadmission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
)

// shopOrders is the identity of the data set the tests restore: a DataSet's store in namespace shop of cluster lab.
var (
	shopOrders    = enrollment.Identity{Cluster: "lab", Namespace: "shop", APIVersion: "platform.example/v1", Kind: "Database", Name: "orders"}
	shopOrdersRef = map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}
)

func TestAdmissionUsesTheAuthenticatedCallerAndResolvedResource(t *testing.T) {
	attrs := authorizationv1.ResourceAttributes{Namespace: "shop", Verb: "update", Group: "example.org", Version: "v1", Resource: "widgets", Name: "actual-source"}
	review := admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: &admissionv1.AdmissionRequest{
		UID: "apiserver-review", Operation: admissionv1.Create, Namespace: "shop",
		Kind: metav1.GroupVersionKind{Group: api.Group, Version: "v1alpha2", Kind: "Restore"}, Resource: metav1.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "restores"},
		UserInfo: authenticationv1.UserInfo{Username: "operator", UID: "staff-id", Groups: []string{"team"}, Extra: map[string]authenticationv1.ExtraValue{"example.org/session": {"fresh"}}},
	}}
	for _, tc := range []struct {
		name, mode                      string
		status                          authorizationv1.SubjectAccessReviewStatus
		unavailable, expectQuery, allow bool
	}{
		{"permitted", "recover", authorizationv1.SubjectAccessReviewStatus{Allowed: true}, false, true, true},
		{"no grant", "recover", authorizationv1.SubjectAccessReviewStatus{}, false, true, false},
		{"a restore test asks for no grant", "drill", authorizationv1.SubjectAccessReviewStatus{}, true, false, true},
		{"incomplete decision", "recover", authorizationv1.SubjectAccessReviewStatus{Allowed: true, EvaluationError: "error"}, false, true, false},
		{"API unavailable", "recover", authorizationv1.SubjectAccessReviewStatus{}, true, true, false},
		{"cutover", "switch", authorizationv1.SubjectAccessReviewStatus{Allowed: true}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			queried := false
			client.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
				queried = true
				spec := a.(ktesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).Spec
				if spec.User != "operator" || spec.UID != "staff-id" || !reflect.DeepEqual(spec.Groups, []string{"team"}) || !reflect.DeepEqual(spec.Extra["example.org/session"], authorizationv1.ExtraValue{"fresh"}) || !reflect.DeepEqual(spec.ResourceAttributes, &attrs) {
					t.Fatalf("wrong access review: %+v", spec)
				}
				if tc.unavailable {
					return true, nil, errors.New("API unavailable")
				}
				return true, &authorizationv1.SubjectAccessReview{Status: tc.status}, nil
			})
			resolve := func(_ context.Context, ns, name string) (enrollment.RestoreSource, error) {
				if ns != "shop" || name != "orders" {
					t.Fatalf("wrong DataSet %s/%s", ns, name)
				}
				return enrollment.RestoreSource{ResourceAttributes: attrs, RecoverAllowed: true}, nil
			}
			review.Request.Object.Raw = []byte(`{"apiVersion":"` + api.Group + `/v1alpha2","kind":"Restore","metadata":{"namespace":"shop"},"spec":{"mode":"` + tc.mode + `","dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sealed-id"},"reason":"a deleted row"}}`)
			raw, err := json.Marshal(review)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			Handler(resolve, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), false, "").ServeHTTP(w, httptest.NewRequest("POST", "/validate-restore", bytes.NewReader(raw)))
			var reply admissionv1.AdmissionReview
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			if reply.Response == nil || reply.Response.UID != review.Request.UID || reply.Response.Allowed != tc.allow || queried != tc.expectQuery {
				t.Fatalf("wrong response %+v, queried %v", reply.Response, queried)
			}
		})
	}
}

func TestRetainedRequestUpdatesKeepTheirBinding(t *testing.T) {
	for _, version := range []string{api.Version} {
		raw := []byte(`{"apiVersion":"` + api.Group + "/" + version + `","kind":"Restore","metadata":{"namespace":"shop","name":"drill","uid":"same-object"},"spec":{"recoveryPointRef":{"id":"point"},"mode":"drill","dataSetRef":{"name":"orders"}}}`)
		r := admissionv1.AdmissionRequest{
			Operation: admissionv1.Update, Namespace: "shop", Name: "drill",
			Resource: metav1.GroupVersionResource{Group: api.Group, Version: version, Resource: "restores"},
			Kind:     metav1.GroupVersionKind{Group: api.Group, Version: version, Kind: "Restore"},
			UserInfo: authenticationv1.UserInfo{Username: "operator"}, OldObject: runtime.RawExtension{Raw: raw},
		}
		for _, tc := range []struct{ old, replacement, want string }{
			{"same-object", "same-object", "orders"},
			{"same-object", "changed-uid", ""},
			{"point", "different", ""},
			{"orders", "other", ""},
			{`"mode":"drill"`, `"mode":"beside"`, ""},
			{`"mode":"drill"`, `"mode":"drill","kind":"postgres"`, ""},
		} {
			r.Object.Raw = bytes.Replace(raw, []byte(tc.old), []byte(tc.replacement), 1)
			if obj, ok := requestedRestore(&r); ok != (tc.want != "") || obj.spec.DataSetRef.Name != tc.want {
				t.Errorf("%s %s: got %q, want %q", version, tc.replacement, obj.spec.DataSetRef.Name, tc.want)
			}
		}
		r.Object.Raw = raw
		r.OldObject.Raw = nil
		if _, ok := requestedRestore(&r); ok {
			t.Error("update without old request")
		}
		r.Operation = admissionv1.Create
		if _, ok := requestedRestore(&r); ok != (version == "v1alpha2") {
			t.Errorf("create on %s", version)
		}
	}
}

func TestBindAndValidateKeepAuthenticatedSourceAndActor(t *testing.T) {
	source := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Resource: "configmaps", Namespace: "shop", Name: "source"}, Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders}
	client := fake.NewClientset()
	client.PrependReactor("create", "subjectaccessreviews", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
	handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, "")
	obj := map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore", "metadata": map[string]any{"name": "drill", "namespace": "shop", "uid": "request"}}
	spec := map[string]any{"mode": "drill", "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": "sealed"}}
	obj["spec"] = spec
	req := &admissionv1.AdmissionRequest{UID: "call", Operation: admissionv1.Create, Name: "drill", Namespace: "shop", UserInfo: authenticationv1.UserInfo{Username: "requester", UID: "staff-uid"}, Kind: metav1.GroupVersionKind{Group: api.Group, Version: "v1alpha2", Kind: "Restore"}, Resource: metav1.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "restores"}}
	check := func(path string, allowed bool) *admissionv1.AdmissionResponse {
		t.Helper()
		req.Object.Raw, _ = json.Marshal(obj)
		body, _ := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("POST", path, bytes.NewReader(body)))
		var review admissionv1.AdmissionReview
		if err := json.Unmarshal(w.Body.Bytes(), &review); err != nil || review.Response == nil || review.Response.Allowed != allowed {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return review.Response
	}
	check("/validate-restore", false)
	reply := check("/bind-restore", true)
	var patch []struct {
		Op, Path string
		Value    json.RawMessage
	}
	if err := json.Unmarshal(reply.Patch, &patch); err != nil || len(patch) != 2 || patch[0].Op != "add" || patch[0].Path != "/spec/authorization" ||
		patch[1].Op != "add" || patch[1].Path != "/metadata/ownerReferences" {
		t.Fatalf("wrong patch %s", reply.Patch)
	}
	var auth map[string]any
	_ = json.Unmarshal(patch[0].Value, &auth)
	// the Restore is its DataSet's child, so Argo CD shows it under the DataSet and deleting the DataSet removes it
	var owners []metav1.OwnerReference
	if err := json.Unmarshal(patch[1].Value, &owners); err != nil || len(owners) != 1 || owners[0].UID != "set-uid" || owners[0].Name != "orders" ||
		owners[0].Kind != "DataSet" || owners[0].APIVersion != api.Group+"/v1alpha2" || owners[0].Controller == nil || !*owners[0].Controller {
		t.Fatalf("a Restore is owned by its DataSet: %s", patch[1].Value)
	}
	if auth["subjectUID"] != "source-uid" || auth["dataSetGeneration"] != float64(3) || auth["requestedBy"] != "requester" || auth["requesterUID"] != "staff-uid" {
		t.Fatalf("wrong binding: %v", auth)
	}
	// the Restore binds to the data set's identity: the cluster and the store its DataSet protects
	if store, _ := auth["store"].(map[string]any); auth["cluster"] != "lab" || !reflect.DeepEqual(store, map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}) {
		t.Fatalf("the binding names the data set's identity: %v", auth)
	}
	spec["authorization"] = auth
	check("/validate-restore", true)
	if p := check("/bind-restore", true).Patch; len(p) != 0 {
		t.Fatalf("second mutation: %s", p)
	}
	auth["requestedBy"] = "other"
	check("/validate-restore", false)
	auth["requestedBy"] = "requester"
	req.Operation = admissionv1.Update
	req.OldObject.Raw, _ = json.Marshal(obj)
	req.UserInfo.Username = "second-operator"
	check("/validate-restore", true)
	source.SubjectUID = "new-source"
	check("/validate-restore", false)
	source.SubjectUID = "source-uid"
	source.DataSetUID = "recreated"
	check("/validate-restore", false)
}

func TestTheSchedulerRequestsDrillsWithoutASubjectAccessReview(t *testing.T) {
	const scheduler = "system:serviceaccount:backup:yoink-coordinator"
	source := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Resource: "configmaps", Namespace: "shop", Name: "source"}, Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders, BesideAllowed: true}
	rule := map[string]any{"slot": "2026-11-27T00:00:00Z", "tier": "t1", "rule": 2, "every": "24h", "select": "latest"}
	covering := map[string]any{"slot": "2026-11-27T00:00:00Z", "tier": "t1", "rule": 2, "every": "24h", "select": "latest",
		"covers": []map[string]any{{"select": "oldest", "slot": "2026-11-27T00:00:00Z"}}}
	atSite := map[string]any{"slot": "2026-11-27T00:00:00Z", "tier": "t1", "rule": 3, "every": "168h", "select": "latest", "site": "site-b"}
	check := map[string]any{"kind": "ClusterBackupProcedure", "name": "postgres", "generation": 4, "replaced": "generation 3", "which": "oldest"}
	change := map[string]any{"digest": "sha256:" + strings.Repeat("a", 64), "stepImage": "registry.example/yoink@sha256:" + strings.Repeat("b", 64)}
	for _, tc := range []struct {
		name, user, mode string
		extra            map[string]any
		permitted        bool
		allowed          bool
	}{
		{"the scheduler's restore test names its tier rule", scheduler, "drill", map[string]any{"schedule": rule}, false, true},
		// a DataSet's only point is its newest and its oldest one: one restore test stands for both selections
		{"the scheduler's restore test covers another selection", scheduler, "drill", map[string]any{"schedule": covering}, false, true},
		{"the scheduler's restore test names a site", scheduler, "drill", map[string]any{"schedule": atSite}, false, true},
		{"a person's restore test that names a site", "requester", "drill", map[string]any{"schedule": atSite}, true, false},
		{"the scheduler's restore test without its tier rule", scheduler, "drill", nil, false, false},
		{"the scheduler's restore beside", scheduler, "beside", map[string]any{"schedule": rule, "reason": "r"}, false, false},
		{"a step's restore test", "system:serviceaccount:shop:yoink-step", "drill", map[string]any{"schedule": rule}, false, false},
		{"a person's restore test without the right to update the store", "requester", "drill", nil, false, true},
		{"a person's restore beside without the right", "requester", "beside", map[string]any{"reason": "a deleted row"}, false, false},
		{"a person's restore test without the right posing as the tier rule", "requester", "drill", map[string]any{"schedule": rule}, false, false},
		{"a person's restore test", "requester", "drill", map[string]any{"reason": "after the upgrade"}, true, true},
		{"a person's restore test posing as the tier rule", "requester", "drill", map[string]any{"schedule": rule}, true, false},
		{"a person's restore beside with a reason", "requester", "beside", map[string]any{"reason": "a deleted row"}, true, true},
		{"a person's restore beside without a reason", "requester", "beside", nil, true, false},
		// a replacement check: the coordinator's restore test of a point that a procedure's or runtime's replacement
		// takes over
		{"the scheduler's replacement check", scheduler, "drill", map[string]any{"replacementCheck": check}, false, true},
		{"the scheduler's replacement check beside", scheduler, "beside", map[string]any{"replacementCheck": check, "reason": "r"}, false, false},
		{"the scheduler's restore test with both records", scheduler, "drill", map[string]any{"replacementCheck": check, "schedule": rule}, false, false},
		{"a person's restore test posing as a replacement check", "requester", "drill", map[string]any{"replacementCheck": check}, true, false},
		// a change test: the coordinator's restore test of a procedure whose content digest changed, with the image its
		// steps run
		{"the scheduler's change test", scheduler, "drill", map[string]any{"changeTest": change}, false, true},
		{"the scheduler's change test beside", scheduler, "beside", map[string]any{"changeTest": change, "reason": "r"}, false, false},
		{"the scheduler's change test with a tier rule", scheduler, "drill", map[string]any{"changeTest": change, "schedule": rule}, false, false},
		{"the scheduler's change test with a replacement check", scheduler, "drill", map[string]any{"changeTest": change, "replacementCheck": check}, false, false},
		{"a person's restore test posing as a change test", "requester", "drill", map[string]any{"changeTest": change}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			client.PrependReactor("create", "subjectaccessreviews", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: tc.permitted}}, nil
			})
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, scheduler)
			spec := map[string]any{"mode": tc.mode, "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": "sealed"}}
			for k, v := range tc.extra {
				spec[k] = v
			}
			obj := map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore", "metadata": map[string]any{"name": "test", "namespace": "shop"}, "spec": spec}
			req := &admissionv1.AdmissionRequest{UID: "call", Operation: admissionv1.Create, Name: "test", Namespace: "shop", UserInfo: authenticationv1.UserInfo{Username: tc.user},
				Kind: metav1.GroupVersionKind{Group: api.Group, Version: "v1alpha2", Kind: "Restore"}, Resource: metav1.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "restores"}}
			req.Object.Raw, _ = json.Marshal(obj)
			body, _ := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("POST", "/bind-restore", bytes.NewReader(body)))
			var review admissionv1.AdmissionReview
			if err := json.Unmarshal(w.Body.Bytes(), &review); err != nil || review.Response == nil || review.Response.Allowed != tc.allowed {
				t.Fatalf("want allowed=%v, got %s", tc.allowed, w.Body)
			}
		})
	}
}

// The reviewer refuses a Restore with a field it does not know, so it must know every field a new Restore may set. The
// CRD keeps the earlier engine's fields for its retained Restores only.
func TestTheReviewerKnowsEveryFieldOfARestore(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/charts/yoink/files/crds/" + api.Group + "_restores.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	retained := []string{"kind", "dataSet", "at", "from", "requestedBy"}
	var known func(path string, schema apiextensionsv1.JSONSchemaProps, in reflect.Type)
	known = func(path string, schema apiextensionsv1.JSONSchemaProps, in reflect.Type) {
		for name, property := range schema.Properties {
			field, ok := in.FieldByNameFunc(func(f string) bool { return strings.EqualFold(f, name) })
			if !ok {
				t.Errorf("the reviewer does not know %s.%s", path, name)
			} else if field.Type.Kind() == reflect.Struct {
				known(path+"."+name, property, field.Type)
			}
		}
	}
	for _, version := range crd.Spec.Versions {
		spec := version.Schema.OpenAPIV3Schema.Properties["spec"]
		if len(spec.Properties) == 0 {
			t.Fatalf("%s declares no spec", version.Name)
		}
		for _, field := range retained {
			delete(spec.Properties, field)
		}
		known(version.Name+" spec", spec, reflect.TypeFor[procedureSpec]())
	}
}

// Kubernetes' right to update Restores is all a restore test's metadata update needs.
func TestAScheduledDrillTakesMetadataUpdatesFromWhoeverMayUpdateRestores(t *testing.T) {
	const scheduler = "system:serviceaccount:backup:yoink-coordinator"
	source := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Resource: "configmaps", Namespace: "shop", Name: "source"}, Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders}
	spec := map[string]any{"mode": "drill", "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": "sealed"},
		"schedule":      map[string]any{"slot": "2026-11-27T00:00:00Z", "tier": "t1", "rule": 1, "every": "24h", "select": "latest"},
		"authorization": map[string]any{"cluster": "lab", "store": shopOrdersRef, "dataSetUID": "set-uid", "dataSetGeneration": 3, "subjectUID": "source-uid", "requestedBy": scheduler}}
	old := map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore", "metadata": map[string]any{"name": "test", "namespace": "shop", "uid": "r1"}, "spec": spec}
	updated := map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore", "metadata": map[string]any{"name": "test", "namespace": "shop", "uid": "r1", "labels": map[string]string{"team": "db"}}, "spec": spec}
	for _, tc := range []struct {
		name      string
		permitted bool
		allowed   bool
	}{{"with the right to update the store", true, true}, {"without it", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			client.PrependReactor("create", "subjectaccessreviews", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: tc.permitted}}, nil
			})
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, scheduler)
			req := &admissionv1.AdmissionRequest{UID: "call", Operation: admissionv1.Update, Name: "test", Namespace: "shop", UserInfo: authenticationv1.UserInfo{Username: "operator"},
				Kind: metav1.GroupVersionKind{Group: api.Group, Version: "v1alpha2", Kind: "Restore"}, Resource: metav1.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "restores"}}
			req.Object.Raw, _ = json.Marshal(updated)
			req.OldObject.Raw, _ = json.Marshal(old)
			body, _ := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("POST", "/validate-restore", bytes.NewReader(body)))
			var review admissionv1.AdmissionReview
			if err := json.Unmarshal(w.Body.Bytes(), &review); err != nil || review.Response == nil || review.Response.Allowed != tc.allowed {
				t.Fatalf("want allowed=%v, got %s", tc.allowed, w.Body)
			}
		})
	}
}

func TestWhoeverMayRestoreADataSetMayStopItsRestoreOnce(t *testing.T) {
	const scheduler = "system:serviceaccount:backup:yoink-coordinator"
	source := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Resource: "configmaps", Namespace: "shop", Name: "source"}, Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders}
	specOf := func(mode string, stop map[string]any) map[string]any {
		s := map[string]any{"mode": mode, "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": "sealed"},
			"schedule":      map[string]any{"slot": "2026-11-27T00:00:00Z", "tier": "t1", "rule": 1, "every": "24h", "select": "latest"},
			"authorization": map[string]any{"cluster": "lab", "store": shopOrdersRef, "dataSetUID": "set-uid", "dataSetGeneration": 3, "subjectUID": "source-uid", "requestedBy": scheduler}}
		if stop != nil {
			s["stop"] = stop
		}
		return s
	}
	spec := func(stop map[string]any) map[string]any { return specOf("drill", stop) }
	restore := func(spec map[string]any) map[string]any {
		return map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore", "metadata": map[string]any{"name": "test", "namespace": "shop", "uid": "r1"}, "spec": spec}
	}
	stop := map[string]any{"requestedBy": "operator", "reason": "wrong point"}
	for _, tc := range []struct {
		name      string
		old, new  map[string]any
		permitted bool
		allowed   bool
	}{
		{"a stop added with the right", spec(nil), spec(stop), true, true},
		{"a restore test's stop added without the right to update the store", spec(nil), spec(stop), false, true},
		{"a recover's stop added with the right", specOf("recover", nil), specOf("recover", stop), true, true},
		{"a recover's stop added without it", specOf("recover", nil), specOf("recover", stop), false, false},
		{"a stop kept", spec(stop), spec(stop), true, true},
		{"a stop changed", spec(stop), spec(map[string]any{"requestedBy": "operator", "reason": "other"}), true, false},
		{"a stop withdrawn", spec(stop), spec(nil), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			client.PrependReactor("create", "subjectaccessreviews", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: tc.permitted}}, nil
			})
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, scheduler)
			req := &admissionv1.AdmissionRequest{UID: "call", Operation: admissionv1.Update, Name: "test", Namespace: "shop", UserInfo: authenticationv1.UserInfo{Username: "operator"},
				Kind: metav1.GroupVersionKind{Group: api.Group, Version: "v1alpha2", Kind: "Restore"}, Resource: metav1.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "restores"}}
			req.Object.Raw, _ = json.Marshal(restore(tc.new))
			req.OldObject.Raw, _ = json.Marshal(restore(tc.old))
			body, _ := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("POST", "/validate-restore", bytes.NewReader(body)))
			var review admissionv1.AdmissionReview
			if err := json.Unmarshal(w.Body.Bytes(), &review); err != nil || review.Response == nil || review.Response.Allowed != tc.allowed {
				t.Fatalf("want allowed=%v, got %s", tc.allowed, w.Body)
			}
		})
	}
}

// review sends one Restore create to a route of the reviewer and returns its answer.
func review(t *testing.T, handler http.Handler, path, user string, spec map[string]any) *admissionv1.AdmissionResponse {
	t.Helper()
	obj := map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore", "metadata": map[string]any{"name": "restore", "namespace": "shop"}, "spec": spec}
	req := &admissionv1.AdmissionRequest{UID: "call", Operation: admissionv1.Create, Name: "restore", Namespace: "shop", UserInfo: authenticationv1.UserInfo{Username: user},
		Kind: metav1.GroupVersionKind{Group: api.Group, Version: "v1alpha2", Kind: "Restore"}, Resource: metav1.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "restores"}}
	req.Object.Raw, _ = json.Marshal(obj)
	body, _ := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", path, bytes.NewReader(body)))
	var reply admissionv1.AdmissionReview
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Response == nil {
		t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
	return reply.Response
}

func TestAPointOfAnEarlierRegistrationIsAdmittedForWhoeverMayUpdateTheRecreatedStore(t *testing.T) {
	// the store and its DataSet were recreated: the reviewer finds the new registration, and the point, whichever
	// registration took it, restores into the store of the identity the reviewer stamps
	recreated := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Group: "platform.example", Version: "v1", Resource: "databases", Namespace: "shop", Name: "orders"},
		Cluster: "lab", DataSetUID: "recreated", DataSetGeneration: 1, SubjectUID: "recreated-store", Identity: shopOrders, RecoverAllowed: true}
	spec := func() map[string]any {
		return map[string]any{"mode": "recover", "reason": "a deleted row", "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": "sha256:" + strings.Repeat("1", 64)}}
	}
	for _, tc := range []struct {
		name      string
		source    enrollment.RestoreSource
		permitted bool
		allowed   bool
	}{
		{"with the right to update the store", recreated, true, true},
		{"without it", recreated, false, false},
		{"an identity of another namespace", func() enrollment.RestoreSource {
			s := recreated
			s.Identity.Namespace = "other"
			return s
		}(), true, false},
		{"an identity of another cluster", func() enrollment.RestoreSource {
			s := recreated
			s.Identity.Cluster = "other"
			return s
		}(), true, false},
		{"no identity", func() enrollment.RestoreSource {
			s := recreated
			s.Identity = enrollment.Identity{}
			return s
		}(), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			var reviewed *authorizationv1.ResourceAttributes
			client.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
				reviewed = a.(ktesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).Spec.ResourceAttributes
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: tc.permitted}}, nil
			})
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return tc.source, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, "")
			reply := review(t, handler, "/bind-restore", "requester", spec())
			if reply.Allowed != tc.allowed {
				t.Fatalf("want allowed=%v, got %+v", tc.allowed, reply)
			}
			if reviewed == nil || *reviewed != recreated.ResourceAttributes {
				t.Fatalf("the reviewer asks whether the person may update the store: %+v", reviewed)
			}
			if !tc.allowed {
				return
			}
			var patch []struct{ Value json.RawMessage }
			var auth api.RestoreAuthorization
			if err := json.Unmarshal(reply.Patch, &patch); err != nil || len(patch) == 0 || json.Unmarshal(patch[0].Value, &auth) != nil {
				t.Fatalf("wrong patch %s", reply.Patch)
			}
			want := api.RestoreAuthorization{Cluster: "lab", Store: api.StoreRef{APIVersion: "platform.example/v1", Kind: "Database", Name: "orders"},
				DataSetUID: "recreated", DataSetGeneration: 1, SubjectUID: "recreated-store", RequestedBy: "requester"}
			if auth != want {
				t.Fatalf("want %+v, got %+v", want, auth)
			}
		})
	}
}

func TestARestoreOfAMissingStoreIsRefusedSayingWhichStoreToRecreate(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("create", "subjectaccessreviews", func(ktesting.Action) (bool, runtime.Object, error) {
		t.Fatal("nothing to review without a store")
		return true, nil, nil
	})
	for _, missing := range []enrollment.MissingStoreError{{Namespace: "shop", Kind: "Database", Name: "orders"}, {Namespace: "shop", DataSet: "orders"}} {
		handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) {
			return enrollment.RestoreSource{}, fmt.Errorf("resolve: %w", missing)
		}, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, "")
		for _, path := range []string{"/bind-restore", "/validate-restore"} {
			reply := review(t, handler, path, "requester", map[string]any{"mode": "drill", "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": "point"}})
			if reply.Allowed || reply.Result == nil || reply.Result.Message != missing.Error() {
				t.Fatalf("%s: want refused with %q, got %+v", path, missing.Error(), reply.Result)
			}
		}
	}
	if got := (enrollment.MissingStoreError{Namespace: "shop", Kind: "Database", Name: "orders"}).Error(); got != "the store Database/orders does not exist in shop; recreate it to restore this point" {
		t.Fatal(got)
	}
}

// A restore beside the live data is admitted only for a kind whose procedure declares beside allowed: its data is inert
// without its app. Any other kind restores in a restore test, whoever asks and whatever their rights.
func TestARestoreBesideIsRefusedUnlessItsProcedureAllowsBeside(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("create", "subjectaccessreviews", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
	proc := enrollment.Procedure{Kind: "ClusterBackupProcedure", Name: "secrets-raft-v1"}
	refusal := enrollment.BesideRefusedError{Procedure: proc}.Error()
	source := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Resource: "configmaps", Namespace: "shop", Name: "source"},
		Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders, Procedure: proc}
	spec := func(mode string) map[string]any {
		return map[string]any{"mode": mode, "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": "sealed"}, "reason": "a deleted row"}
	}
	for _, tc := range []struct {
		name, mode string
		allows     bool
		allowed    bool
	}{
		{"beside of a kind that allows it", "beside", true, true},
		{"beside of a kind that does not", "beside", false, false},
		{"a restore test of a kind that does not", "drill", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := source
			s.BesideAllowed = tc.allows
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return s, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, "")
			for _, path := range []string{"/bind-restore", "/validate-restore"} {
				reply := review(t, handler, path, "requester", spec(tc.mode))
				if path == "/validate-restore" && tc.allowed {
					continue // an unbound request is refused for its missing binding, which the bind route adds
				}
				if reply.Allowed != tc.allowed {
					t.Fatalf("%s: want allowed=%v, got %+v", path, tc.allowed, reply)
				}
				if !tc.allowed && (reply.Result == nil || reply.Result.Message != refusal) {
					t.Fatalf("%s: want refused with %q, got %+v", path, refusal, reply.Result)
				}
			}
		})
	}
}

// A restore beside the live data creates a new store of the data set's kind in its namespace, which the coordinator
// creates for the person: so they need the right to create that kind there besides the right to update the store.
func TestARestoreBesideNeedsTheRightToCreateTheStoresKind(t *testing.T) {
	update := authorizationv1.ResourceAttributes{Verb: "update", Group: "platform.example", Version: "v1", Resource: "databases", Namespace: "shop", Name: "orders"}
	create := update
	create.Verb, create.Name = "create", ""
	source := enrollment.RestoreSource{ResourceAttributes: update, Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders,
		Procedure: enrollment.Procedure{Kind: "ClusterBackupProcedure", Name: "postgres-logical-v2"}, BesideAllowed: true}
	for _, tc := range []struct {
		name, mode string
		mayCreate  bool
		allowed    bool
	}{
		{"beside with the right to create", "beside", true, true},
		{"beside without it", "beside", false, false},
		{"a restore test without it", "drill", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			client.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
				attrs := *a.(ktesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).Spec.ResourceAttributes
				allowed := attrs == update || (attrs == create && tc.mayCreate)
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
			})
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, "")
			reply := review(t, handler, "/bind-restore", "requester", map[string]any{"mode": tc.mode, "dataSetRef": map[string]string{"name": "orders"},
				"recoveryPointRef": map[string]string{"id": "sealed"}, "reason": "a deleted row"})
			if reply.Allowed != tc.allowed {
				t.Fatalf("want allowed=%v, got %+v", tc.allowed, reply)
			}
		})
	}
}

// A Restore in mode into moves a data set's newest data into another existing store of its namespace: a real restore,
// so only a person requests it, with a reason, who may update both the data set's store and the target; the target is
// of a kind the procedure restores into and not the data set's own store; it names no point, since the coordinator
// takes the final one first. The reviewer stamps the target's UID, the one object the coordinator may write into.
func TestARestoreIntoAnotherStoreIsAPersonsRequestWithAReasonAndRightsOnBothStores(t *testing.T) {
	const scheduler = "system:serviceaccount:backup:yoink-coordinator"
	newDB := map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders-new"}
	source := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Group: "platform.example", Resource: "databases", Namespace: "shop", Name: "orders"},
		Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders,
		Procedure: enrollment.Procedure{Kind: "ClusterBackupProcedure", Name: "postgres-logical-v2"}, IntoTargets: []enrollment.StoreType{{APIVersion: "platform.example/v1", Kind: "Database"}}}
	targetAttrs := authorizationv1.ResourceAttributes{Verb: "update", Group: "platform.example", Resource: "databases", Namespace: "shop", Name: "orders-new"}
	targets := func(_ context.Context, ns string, ref api.StoreRef) (enrollment.TargetStore, error) {
		if ns != "shop" || ref.Kind != "Database" || ref.Name == "absent" {
			return enrollment.TargetStore{}, enrollment.MissingStoreError{Namespace: ns, Kind: ref.Kind, Name: ref.Name}
		}
		a := targetAttrs
		a.Name = ref.Name
		uid := types.UID(ref.Name + "-uid")
		if ref.Name == "source" {
			uid = source.SubjectUID
		}
		return enrollment.TargetStore{ResourceAttributes: a, UID: uid}, nil
	}
	spec := func(change map[string]any) map[string]any {
		s := map[string]any{"mode": "into", "dataSetRef": map[string]string{"name": "orders"}, "target": newDB, "reason": "move into the app's own instance"}
		for k, v := range change {
			if v == nil {
				delete(s, k)
			} else {
				s[k] = v
			}
		}
		return s
	}
	for _, tc := range []struct {
		name          string
		user          string
		change        map[string]any
		mayUpdateDest bool
		allowed       bool
		message       string
	}{
		{"a person with a reason and both rights", "requester", nil, true, true, ""},
		{"without a reason", "requester", map[string]any{"reason": nil}, true, false, ""},
		{"by the scheduler", scheduler, nil, true, false, ""},
		{"naming a point", "requester", map[string]any{"recoveryPointRef": map[string]string{"id": "sealed"}}, true, false, ""},
		{"without a target", "requester", map[string]any{"target": nil}, true, false, ""},
		{"into its own store", "requester", map[string]any{"target": shopOrdersRef}, true, false, ""},
		// the same object under another name of its kind, such as another served API version, is still the source
		{"into its own store by another name", "requester", map[string]any{"target": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "source"}}, true, false, ""},
		{"into a kind its procedure does not restore into", "requester", map[string]any{"target": map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "name": "c"}}, true, false,
			enrollment.IntoRefusedError{Procedure: source.Procedure, Target: enrollment.StoreType{APIVersion: "v1", Kind: "ConfigMap"}}.Error()},
		{"into an absent store", "requester", map[string]any{"target": map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "absent"}}, true, false,
			enrollment.MissingStoreError{Namespace: "shop", Kind: "Database", Name: "absent"}.Error()},
		{"without the right to update the target", "requester", nil, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			client.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
				attrs := a.(ktesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).Spec.ResourceAttributes
				target := *attrs
				target.Name = targetAttrs.Name
				allowed := *attrs == source.ResourceAttributes || (target == targetAttrs && tc.mayUpdateDest)
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
			})
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, targets, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, scheduler)
			reply := review(t, handler, "/bind-restore", tc.user, spec(tc.change))
			if reply.Allowed != tc.allowed {
				t.Fatalf("want allowed=%v, got %+v", tc.allowed, reply)
			}
			if tc.message != "" && (reply.Result == nil || reply.Result.Message != tc.message) {
				t.Fatalf("want %q, got %+v", tc.message, reply.Result)
			}
			if !tc.allowed {
				return
			}
			var patch []struct {
				Path  string
				Value json.RawMessage
			}
			var auth api.RestoreAuthorization
			if err := json.Unmarshal(reply.Patch, &patch); err != nil || patch[0].Path != "/spec/authorization" || json.Unmarshal(patch[0].Value, &auth) != nil {
				t.Fatalf("patch %s", reply.Patch)
			}
			if auth.Target != (api.StoreRef{APIVersion: "platform.example/v1", Kind: "Database", Name: "orders-new"}) || auth.TargetUID != "orders-new-uid" || auth.RequestedBy != "requester" {
				t.Fatalf("the binding names the target: %+v", auth)
			}
		})
	}
}

// A Restore into from another cluster's backups names an import and no target: it restores the other cluster's point
// into its DataSet's own store, which must be of a kind the procedure restores into. Only a person with a reason asks
// for it, who may update the store and use the import (verb use on its clusterbackupimports object), and only for a
// pair the import lists, while it has not expired. The reviewer stamps the DataSet's own store as the target.
func TestARestoreFromAnImportNeedsTheRightToUseItAndAPairItLists(t *testing.T) {
	const scheduler = "system:serviceaccount:backup:yoink-coordinator"
	now := time.Now()
	source := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Group: "platform.example", Resource: "databases", Namespace: "shop", Name: "orders"},
		Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders,
		Procedure: enrollment.Procedure{Kind: "ClusterBackupProcedure", Name: "postgres-logical-v2"}, IntoTargets: []enrollment.StoreType{{APIVersion: "platform.example/v1", Kind: "Database"}}}
	use := authorizationv1.ResourceAttributes{Verb: "use", Group: api.Group, Version: api.Version, Resource: "clusterbackupimports", Name: "sw-1"}
	imports := func(_ context.Context, name string) (api.ImportSpec, time.Time, error) {
		spec := api.ImportSpec{SourceCluster: "old", DataSets: []api.ImportPair{{From: "app/orders", To: "shop/orders"}}, Expires: now.Add(time.Hour).Format(time.RFC3339)}
		switch name {
		case "sw-1":
			return spec, now.Add(-time.Hour), nil
		case "ended":
			spec.Expires = now.Add(-time.Minute).Format(time.RFC3339)
			return spec, now.Add(-2 * time.Hour), nil
		}
		return api.ImportSpec{}, time.Time{}, errors.New("not found")
	}
	point := "sha256:" + strings.Repeat("a", 64)
	spec := func(change map[string]any) map[string]any {
		s := map[string]any{"mode": "into", "dataSetRef": map[string]string{"name": "orders"}, "reason": "the cluster takes over",
			"import": map[string]any{"name": "sw-1", "dataSet": "app/orders", "point": point}}
		for k, v := range change {
			if v == nil {
				delete(s, k)
			} else {
				s[k] = v
			}
		}
		return s
	}
	for _, tc := range []struct {
		name     string
		user     string
		change   map[string]any
		mayUse   bool
		noKind   bool
		resolver bool
		allowed  bool
	}{
		{"a person with a reason, the store's and the import's right", "requester", nil, true, false, true, true},
		{"without the right to use the import", "requester", nil, false, false, true, false},
		{"without a reason", "requester", map[string]any{"reason": nil}, true, false, true, false},
		{"by the scheduler", scheduler, nil, true, false, true, false},
		{"a pair the import does not list", "requester", map[string]any{"import": map[string]any{"name": "sw-1", "dataSet": "app/other", "point": point}}, true, false, true, false},
		{"an expired import", "requester", map[string]any{"import": map[string]any{"name": "ended", "dataSet": "app/orders", "point": point}}, true, false, true, false},
		{"an absent import", "requester", map[string]any{"import": map[string]any{"name": "gone", "dataSet": "app/orders", "point": point}}, true, false, true, false},
		{"with a target besides", "requester", map[string]any{"target": shopOrdersRef}, true, false, true, false},
		{"naming a point besides", "requester", map[string]any{"recoveryPointRef": map[string]string{"id": point}}, true, false, true, false},
		{"into a kind the procedure does not restore into", "requester", nil, true, true, true, false},
		{"by a reviewer without imports", "requester", nil, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			client.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
				attrs := *a.(ktesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).Spec.ResourceAttributes
				allowed := attrs == source.ResourceAttributes || (attrs == use && tc.mayUse)
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
			})
			s := source
			if tc.noKind {
				s.IntoTargets = nil
			}
			var resolver ImportResolver
			if tc.resolver {
				resolver = imports
			}
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return s, nil }, nil, resolver, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, scheduler)
			reply := review(t, handler, "/bind-restore", tc.user, spec(tc.change))
			if reply.Allowed != tc.allowed {
				t.Fatalf("want allowed=%v, got %+v", tc.allowed, reply)
			}
			if !tc.allowed {
				return
			}
			var patch []struct {
				Path  string
				Value json.RawMessage
			}
			var auth api.RestoreAuthorization
			if err := json.Unmarshal(reply.Patch, &patch); err != nil || patch[0].Path != "/spec/authorization" || json.Unmarshal(patch[0].Value, &auth) != nil {
				t.Fatalf("patch %s", reply.Patch)
			}
			if auth.Target != (api.StoreRef{APIVersion: "platform.example/v1", Kind: "Database", Name: "orders"}) || auth.TargetUID != "source-uid" {
				t.Fatalf("the binding names the DataSet's own store as the target: %+v", auth)
			}
		})
	}
}

// The reviewer reads an import from the API server with its creation time.
func TestTheReviewerReadsAnImportFromTheAPIServer(t *testing.T) {
	created := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/" + api.Version, "kind": "ClusterBackupImport",
		"metadata": map[string]any{"name": "sw-1", "creationTimestamp": created.Format(time.RFC3339)},
		"spec":     map[string]any{"sourceCluster": "old", "dataSets": []any{map[string]any{"from": "app/orders", "to": "shop/orders"}}, "expires": "2030-01-01T00:00:00Z"}}}
	dyn := reviewerAPI.Dynamic(dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{api.Imports: "ClusterBackupImportList"}, obj))
	spec, at, err := KubeImports(dyn)(t.Context(), "sw-1")
	if err != nil || !spec.Lists("app/orders", "shop/orders") || !at.Equal(created.Time) {
		t.Fatalf("%+v %v %v", spec, at, err)
	}
	if _, _, err := KubeImports(dyn)(t.Context(), "gone"); err == nil {
		t.Fatal("an absent import resolved")
	}
}

// The right to create Restores is the right to test one and not the right to restore: admission, not a client's form,
// refuses a person's restore of a store they may not update, whatever else they may do. A restore test, which restores
// into a private target, needs no right on the store: where the reviewer validates (without bindings) and where it binds.
func TestAPersonsRestoreButNoRestoreTestNeedsTheRightToUpdateTheStore(t *testing.T) {
	update := authorizationv1.ResourceAttributes{Verb: "update", Group: "platform.example", Version: "v1", Resource: "databases", Namespace: "shop", Name: "orders"}
	source := enrollment.RestoreSource{ResourceAttributes: update, Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders,
		Procedure: enrollment.Procedure{Kind: "ClusterBackupProcedure", Name: "postgres-logical-v2"}, BesideAllowed: true, RecoverAllowed: true}
	for _, mode := range []string{api.ModeDrill, api.ModeBeside, api.ModeRecover} {
		for _, path := range []string{"/validate-restore", "/bind-restore"} {
			for _, mayUpdate := range []bool{false, true} {
				client := fake.NewClientset()
				asked := false
				client.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
					attrs := *a.(ktesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).Spec.ResourceAttributes
					asked = asked || attrs == update
					// everything but the store's update is granted: creating Restores, creating a store of the kind
					return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: attrs != update || mayUpdate}}, nil
				})
				handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), path == "/bind-restore", "")
				reply := review(t, handler, path, "requester", map[string]any{"mode": mode, "dataSetRef": map[string]string{"name": "orders"},
					"recoveryPointRef": map[string]string{"id": "sealed"}, "reason": "a deleted row"})
				test := mode == api.ModeDrill
				if asked == test || reply.Allowed != (test || mayUpdate) {
					t.Errorf("%s on %s, may update the store %t: asked %t, admitted %t (%+v)", mode, path, mayUpdate, asked, reply.Allowed, reply.Result)
				}
			}
		}
	}
}

// A restore of an external point is a restore test or a beside, by whoever may update the store; into a store it is
// refused, and a data set whose points are observed only says why.
func TestARestoreOfAnExternalPointIsADrillOrABeside(t *testing.T) {
	client := fake.NewClientset()
	var asked []string
	client.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		asked = append(asked, a.(ktesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).Spec.ResourceAttributes.Verb)
		return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
	source := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Resource: "databases", Namespace: "shop", Name: "orders"},
		Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 1, SubjectUID: "source-uid", Identity: shopOrders, External: true, BesideAllowed: true}
	spec := func(mode string) map[string]any {
		s := map[string]any{"mode": mode, "dataSetRef": map[string]string{"name": "orders"}, "reason": "the state before the upgrade"}
		if mode == "into" {
			s["target"] = map[string]string{"apiVersion": "v1", "kind": "ConfigMap", "name": "other"}
		} else {
			s["recoveryPointRef"] = map[string]string{"id": "snap-2"}
		}
		return s
	}
	resolve := func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }
	handler := Handler(resolve, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, "")
	for mode, allowed := range map[string]bool{"drill": true, "beside": true, "into": false} {
		want := "update"
		if mode == "drill" {
			want = "" // a restore test needs no right on the store
		}
		asked = nil
		reply := review(t, handler, "/bind-restore", "requester", spec(mode))
		if reply.Allowed != allowed {
			t.Fatalf("%s: %+v", mode, reply.Result)
		}
		if !allowed && reply.Result.Message != errExternalMode.Error() {
			t.Fatalf("%s: %q", mode, reply.Result.Message)
		}
		if allowed && strings.Join(asked, " ") != want {
			t.Fatalf("%s asked for %v: the copy is made at the points' maker, so at most the store's update is asked", mode, asked)
		}
	}
	observed := enrollment.NotRestorableError{Reason: "the ExternalPointPolicy snapshots names no restore credential (credentials.restoreSecretRef)"}
	handler = Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) {
		return enrollment.RestoreSource{}, observed
	}, nil, nil,
		reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, "")
	if reply := review(t, handler, "/bind-restore", "requester", spec("drill")); reply.Allowed || reply.Result.Message != observed.Error() {
		t.Fatalf("observed only: %+v", reply.Result)
	}
}

// A Restore in mode recover overwrites the data set's own subject with a chosen point: a real restore over live data, so
// only a person requests it, with a reason and the right to update the subject, of a kind whose procedure declares
// recover; it names its point and neither a target nor an import, and only it chooses whether a final point is taken.
func TestARecoverIsAPersonsRequestWithAReasonOfAProcedureThatDeclaresIt(t *testing.T) {
	const scheduler = "system:serviceaccount:backup:yoink-coordinator"
	declared := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Group: "platform.example", Resource: "databases", Namespace: "shop", Name: "orders"},
		Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders,
		Procedure: enrollment.Procedure{Kind: "BackupProcedure", Name: "store-v1"}, RecoverAllowed: true}
	spec := func(change map[string]any) map[string]any {
		s := map[string]any{"mode": "recover", "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": "sealed"}, "reason": "the volume was lost"}
		for k, v := range change {
			if v == nil {
				delete(s, k)
			} else {
				s[k] = v
			}
		}
		return s
	}
	undeclared := declared
	undeclared.RecoverAllowed = false
	external := declared
	external.External = true
	for _, tc := range []struct {
		name      string
		user      string
		source    enrollment.RestoreSource
		change    map[string]any
		mayUpdate bool
		allowed   bool
		message   string
	}{
		{"a person with a reason and the right to update the subject", "requester", declared, nil, true, true, ""},
		{"skipping the final point", "requester", declared, map[string]any{"finalPoint": "Skip"}, true, true, ""},
		{"taking the final point", "requester", declared, map[string]any{"finalPoint": "Take"}, true, true, ""},
		{"another final point choice", "requester", declared, map[string]any{"finalPoint": "Later"}, true, false, ""},
		{"without a reason", "requester", declared, map[string]any{"reason": nil}, true, false, ""},
		{"by the scheduler", scheduler, declared, nil, true, false, ""},
		{"without a point", "requester", declared, map[string]any{"recoveryPointRef": nil}, true, false, ""},
		{"naming a target", "requester", declared, map[string]any{"target": shopOrdersRef}, true, false, ""},
		{"without the right to update the subject", "requester", declared, nil, false, false, ""},
		{"of a procedure without recover", "requester", undeclared, nil, true, false, enrollment.RecoverRefusedError{Procedure: declared.Procedure}.Error()},
		{"of External points", "requester", external, nil, true, false, errExternalMode.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			client.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
				attrs := a.(ktesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).Spec.ResourceAttributes
				allowed := *attrs == declared.ResourceAttributes && tc.mayUpdate
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
			})
			source := tc.source
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, scheduler)
			reply := review(t, handler, "/bind-restore", tc.user, spec(tc.change))
			if reply.Allowed != tc.allowed {
				t.Fatalf("want allowed=%v, got %+v", tc.allowed, reply)
			}
			if tc.message != "" && (reply.Result == nil || reply.Result.Message != tc.message) {
				t.Fatalf("want %q, got %+v", tc.message, reply.Result)
			}
			if !tc.allowed {
				return
			}
			var patch []struct {
				Path  string
				Value json.RawMessage
			}
			var auth api.RestoreAuthorization
			if err := json.Unmarshal(reply.Patch, &patch); err != nil || patch[0].Path != "/spec/authorization" || json.Unmarshal(patch[0].Value, &auth) != nil {
				t.Fatalf("patch %s", reply.Patch)
			}
			if auth.Target != (api.StoreRef{}) || auth.TargetUID != "" || auth.SubjectUID != "source-uid" || auth.RequestedBy != "requester" {
				t.Fatalf("a recover's binding names the subject and no target: %+v", auth)
			}
		})
	}
}

// The scheduler recovers over a store only in a change test, recorded on the request, of a DataSet that opted in to it
// (yoink-backup.org/change-test-recover): its fixture is disposable. Without the label, or without the record, it is
// refused like any other recover by the scheduler.
func TestTheSchedulerRecoversOnlyAFixtureThatOptedIn(t *testing.T) {
	const scheduler = "system:serviceaccount:backup:yoink-coordinator"
	fixture := enrollment.RestoreSource{ResourceAttributes: authorizationv1.ResourceAttributes{Verb: "update", Group: "platform.example", Resource: "databases", Namespace: "shop", Name: "orders"},
		Cluster: "lab", DataSetUID: "set-uid", DataSetGeneration: 3, SubjectUID: "source-uid", Identity: shopOrders,
		Procedure: enrollment.Procedure{Kind: "BackupProcedure", Name: "store-v1"}, RecoverAllowed: true, ChangeTestRecover: true}
	notOptedIn := fixture
	notOptedIn.ChangeTestRecover = false
	spec := map[string]any{"mode": "recover", "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": "sealed"},
		"reason": "the change test recovers its fixture", "finalPoint": "Skip", "changeTest": map[string]string{"digest": "sha256:" + strings.Repeat("a", 64), "stepImage": "registry.example/yoink@sha256:" + strings.Repeat("b", 64)}}
	withoutRecord := map[string]any{}
	for k, v := range spec {
		if k != "changeTest" {
			withoutRecord[k] = v
		}
	}
	for _, tc := range []struct {
		name    string
		source  enrollment.RestoreSource
		spec    map[string]any
		allowed bool
	}{
		{"a change test of a fixture that opted in", fixture, spec, true},
		{"a change test of a DataSet that did not opt in", notOptedIn, spec, false},
		{"a recover by the scheduler without a change test", fixture, withoutRecord, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			client.PrependReactor("create", "subjectaccessreviews", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: false}}, nil
			})
			source := tc.source
			handler := Handler(func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, nil, nil, reviewerAPI.Kube(client).AuthorizationV1().SubjectAccessReviews(), true, scheduler)
			if reply := review(t, handler, "/bind-restore", scheduler, tc.spec); reply.Allowed != tc.allowed {
				t.Fatalf("want allowed=%v, got %+v", tc.allowed, reply)
			}
		})
	}
}
