package archiveserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/archive/archivetest"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapiserver "k8s.io/apiserver/pkg/server"
	restclient "k8s.io/client-go/rest"
)

// people are the test's callers by their X-Test-User header; the server sees them as the API server would name them.
var people = authenticator.RequestFunc(func(r *http.Request) (*authenticator.Response, bool, error) {
	name := r.Header.Get("X-Test-User")
	if name == "" {
		return nil, false, nil
	}
	return &authenticator.Response{User: &user.DefaultInfo{Name: name, Groups: []string{"system:authenticated"}}}, true, nil
})

// rights are what the test's RBAC allows: the coordinator creates in every namespace, alice reads in shop only but
// downloads no point, dora downloads points in shop only, admin may do anything.
var rights = authorizer.AuthorizerFunc(func(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
	if !a.IsResourceRequest() {
		return authorizer.DecisionAllow, "", nil
	}
	switch {
	case a.GetUser().GetName() == "admin":
		return authorizer.DecisionAllow, "", nil
	case a.GetUser().GetName() == "system:serviceaccount:backup:yoink-coordinator" && a.GetVerb() == "create":
		return authorizer.DecisionAllow, "", nil
	case a.GetUser().GetName() == "alice" && a.GetNamespace() == "shop" && slices.Contains([]string{"get", "list"}, a.GetVerb()) &&
		a.GetSubresource() != archive.DownloadSubresource:
		return authorizer.DecisionAllow, "", nil
	case a.GetUser().GetName() == "dora" && a.GetNamespace() == "shop" && a.GetVerb() == "get" &&
		a.GetResource() == archive.RecoveryPointResource && a.GetSubresource() == archive.DownloadSubresource:
		return authorizer.DecisionAllow, "", nil
	}
	return authorizer.DecisionNoOpinion, "not in the test's rules", nil
})

func testServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv, _ := testServerWithPoints(t)
	return srv
}

// testServerWithPoints is the test server and the object storage of its points.
func testServerWithPoints(t *testing.T) (*httptest.Server, *s3test.Server) {
	t.Helper()
	store, _ := archivetest.Store(t)
	points, repos, exist := archivetest.Points(t)
	exist["shop/orders"] = "uid-now"
	generic := genericapiserver.NewRecommendedConfig(Codecs)
	generic.ExternalAddress = "127.0.0.1:443" // the test serves the handler without a listener of the server's own
	generic.LoopbackClientConfig = &restclient.Config{}
	server, err := NewServer(generic, Config{Store: store, Points: points, Authenticator: people, Authorizer: rights})
	if err != nil {
		t.Fatal(err)
	}
	server.PrepareRun() // installs the schemas, as running it does
	srv := httptest.NewServer(server.Handler)
	t.Cleanup(srv.Close)
	return srv, repos
}

func call(t *testing.T, srv *httptest.Server, who, method, path, body, accept string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	req.Header.Set("X-Test-User", who)
	req.Header.Set("Content-Type", "application/json")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// The server serves the archive API as an aggregated API server must: discovery of steplogs with the verbs the
// namespace controller looks for, every request judged by the authorizer with the caller's identity, and the table
// kubectl asks for.
func TestTheServerServesStepLogsUnderTheCallersRights(t *testing.T) {
	srv := testServer(t)
	base := "/apis/" + archive.Group + "/" + archive.Version
	resp, body := call(t, srv, "alice", http.MethodGet, base, "", "")
	var discovery metav1.APIResourceList
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &discovery) != nil || len(discovery.APIResources) != 3 {
		t.Fatalf("discovery: %d %s", resp.StatusCode, body)
	}
	if r := resourceOf(discovery, archive.StepLogResource); r.Name != archive.StepLogResource || !r.Namespaced || r.Kind != "StepLog" ||
		!slices.Contains(r.Verbs, "deletecollection") || !slices.Contains(r.Verbs, "list") || slices.Contains(r.Verbs, "update") {
		t.Fatalf("discovery of steplogs: %+v", r)
	}
	log, _ := json.Marshal(archivetest.StepLog("", "uid-1", "capture-1", "yk-uid-1-c1-a1-x", "FATAL: password authentication failed"))
	if resp, body := call(t, srv, "alice", http.MethodPost, base+"/namespaces/shop/steplogs", string(log), ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("alice may not create: %d %s", resp.StatusCode, body)
	}
	if resp, body := call(t, srv, "system:serviceaccount:backup:yoink-coordinator", http.MethodPost, base+"/namespaces/shop/steplogs", string(log), ""); resp.StatusCode != http.StatusCreated {
		t.Fatalf("the coordinator creates: %d %s", resp.StatusCode, body)
	}
	name := archive.Name("uid-1", "capture-1", "yk-uid-1-c1-a1-x")
	resp, body = call(t, srv, "alice", http.MethodGet, base+"/namespaces/shop/steplogs/"+name, "", "")
	var got archive.StepLog
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Log != "FATAL: password authentication failed" || got.Kind != "StepLog" {
		t.Fatalf("alice reads in shop: %d %s", resp.StatusCode, body)
	}
	if resp, _ := call(t, srv, "bob", http.MethodGet, base+"/namespaces/shop/steplogs/"+name, "", ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob may not read: %d", resp.StatusCode)
	}
	if resp, _ := call(t, srv, "", http.MethodGet, base+"/namespaces/shop/steplogs/"+name, "", ""); resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an unknown caller: %d", resp.StatusCode)
	}
	resp, body = call(t, srv, "alice", http.MethodGet, base+"/namespaces/shop/steplogs?labelSelector="+archive.LabelRun+"%3Duid-1", "", "application/json;as=Table;v=v1;g=meta.k8s.io")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"kind":"Table"`) || !strings.Contains(body, "capture-1") || strings.Contains(body, "password authentication") {
		t.Fatalf("kubectl's table, without the logs: %d %s", resp.StatusCode, body)
	}
}

// The namespace controller asks for protobuf before JSON; StepLogs have no protobuf form, so the server offers none and
// answers in JSON, or the namespace never goes (found in the kind lab).
func TestTheServerAnswersAProtobufClientInJSON(t *testing.T) {
	srv := testServer(t)
	resp, body := call(t, srv, "alice", http.MethodGet, "/apis/"+archive.Group+"/"+archive.Version+"/namespaces/shop/steplogs", "",
		"application/vnd.kubernetes.protobuf, application/json")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("%d %s: %s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
}

func resourceOf(list metav1.APIResourceList, name string) metav1.APIResource {
	for _, r := range list.APIResources {
		if r.Name == name {
			return r
		}
	}
	return metav1.APIResource{}
}

// RecoveryPoints are read-only: discovery offers get and list only, a person who may list them in a namespace reads
// its points (a list without their files, a get with them, kubectl's table), another person nothing, and nobody
// creates, deletes or watches one.
func TestTheServerServesRecoveryPointsReadOnly(t *testing.T) {
	srv, repos := testServerWithPoints(t)
	files := []archive.PointFile{{Path: "/point/dump", Bytes: 4096, SHA256: "sha256:" + strings.Repeat("ab", 32)}}
	archivetest.Seed(t, repos, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "procedure", DataSetUID: "uid-then", Backup: "orders-x7", Files: files})
	archivetest.Seed(t, repos, archivetest.PointsB, archivetest.Point{Namespace: "shop", DataSet: "gone", Run: "20261127t040000z", Kind: "postgres"})
	base := "/apis/" + archive.Group + "/" + archive.Version
	_, body := call(t, srv, "alice", http.MethodGet, base, "", "")
	var discovery metav1.APIResourceList
	if err := json.Unmarshal([]byte(body), &discovery); err != nil {
		t.Fatal(err)
	}
	r := resourceOf(discovery, archive.RecoveryPointResource)
	slices.Sort(r.Verbs)
	if r.Kind != "RecoveryPoint" || !r.Namespaced || !slices.Equal(r.Verbs, []string{"get", "list"}) {
		t.Fatalf("discovery of recoverypoints: %+v", r)
	}
	resp, body := call(t, srv, "alice", http.MethodGet, base+"/namespaces/shop/recoverypoints", "", "")
	var list archive.RecoveryPointList
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &list) != nil || len(list.Items) != 2 || list.Kind != "RecoveryPointList" {
		t.Fatalf("alice lists shop's points: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(body, "/point/dump") {
		t.Fatalf("a list carries no files: %s", body)
	}
	resp, body = call(t, srv, "alice", http.MethodGet, base+"/namespaces/shop/recoverypoints?labelSelector="+archive.LabelDataSet+"%3Dorders", "", "application/json;as=Table;v=v1;g=meta.k8s.io")
	var table metav1.Table
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &table) != nil || len(table.Rows) != 1 {
		t.Fatalf("kubectl's table by data set: %d %s", resp.StatusCode, body)
	}
	var columns []string
	for _, c := range table.ColumnDefinitions {
		columns = append(columns, c.Name)
	}
	if !slices.Equal(columns, []string{"Name", "Data Set", "Exists", "Run", "Data", "Index", "Copies", "Age"}) {
		t.Fatalf("columns: %v", columns)
	}
	if cells := table.Rows[0].Cells; cells[0] != "orders.20261127t040000z" || cells[1] != "orders" || cells[2] != true || cells[5] != "4.1 kB" || cells[6] != "1/2" {
		t.Fatalf("row: %v", cells)
	}
	resp, body = call(t, srv, "alice", http.MethodGet, base+"/namespaces/shop/recoverypoints/orders.20261127t040000z", "", "")
	var point archive.RecoveryPoint
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &point) != nil || len(point.Files) != 1 || point.Kind != "RecoveryPoint" ||
		point.Spec.Registration == nil || point.Spec.Registration.DataSetUID != "uid-then" || point.Spec.DataSet.UID != "uid-now" {
		t.Fatalf("alice gets a point with its files: %d %s", resp.StatusCode, body)
	}
	if resp, _ := call(t, srv, "alice", http.MethodGet, base+"/namespaces/shop/recoverypoints/orders.20261126t040000z", "", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a point no repository holds: %d", resp.StatusCode)
	}
	if resp, _ := call(t, srv, "bob", http.MethodGet, base+"/namespaces/shop/recoverypoints", "", ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob may not list: %d", resp.StatusCode)
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/namespaces/shop/recoverypoints"},
		{http.MethodDelete, "/namespaces/shop/recoverypoints/orders.20261127t040000z"},
		{http.MethodDelete, "/namespaces/shop/recoverypoints"},
	} {
		if resp, body := call(t, srv, "admin", c.method, base+c.path, `{"metadata":{"name":"x"}}`, ""); resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: %d %s", c.method, c.path, resp.StatusCode, body)
		}
	}
	if resp, body := call(t, srv, "alice", http.MethodGet, base+"/namespaces/shop/recoverypoints?watch=true", "", ""); resp.StatusCode == http.StatusOK {
		t.Fatalf("a watch: %d %s", resp.StatusCode, body)
	}
}

// Each kind's schema says which kind it is: the server's field management and kubectl explain find it by that, and
// without it every write of a StepLog is logged as an error. A kept log never changes, so it keeps no field ownership.
func TestTheSchemasNameTheirKindsAndAStepLogKeepsNoManagedFields(t *testing.T) {
	srv := testServer(t)
	resp, body := call(t, srv, "alice", http.MethodGet, "/openapi/v3/apis/"+archive.Group+"/"+archive.Version, "", "application/json")
	var document struct {
		Components struct {
			Schemas map[string]struct {
				Kinds []metav1.GroupVersionKind `json:"x-kubernetes-group-version-kind"`
			}
		}
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &document) != nil {
		t.Fatalf("openapi: %d %s", resp.StatusCode, body)
	}
	named := map[string]bool{}
	for _, schema := range document.Components.Schemas {
		for _, k := range schema.Kinds {
			if k.Group == archive.Group {
				named[k.Kind] = true
			}
		}
	}
	for _, kind := range []string{"StepLog", "StepLogList", "RecoveryPoint", "RecoveryPointList"} {
		if !named[kind] {
			t.Errorf("no schema names the kind %s", kind)
		}
	}
	log, _ := json.Marshal(archivetest.StepLog("", "uid-1", "capture-1", "yk-uid-1-c1-a1-x", "FATAL"))
	resp, body = call(t, srv, "system:serviceaccount:backup:yoink-coordinator", http.MethodPost, "/apis/"+archive.Group+"/"+archive.Version+"/namespaces/shop/steplogs", string(log), "")
	if resp.StatusCode != http.StatusCreated || strings.Contains(body, "managedFields") {
		t.Fatalf("created: %d %s", resp.StatusCode, body)
	}
}
