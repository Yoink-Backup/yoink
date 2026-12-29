package web_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/web"
)

// coverageCluster answers what a coverage read asks of a cluster whose one enrollment policy selects widgets: in
// namespace shop one registered, one without a DataSet and one opted out. It refuses the caller the list of denied and
// gets the token of every request checked.
func coverageCluster(t *testing.T, denied string) http.HandlerFunc {
	t.Helper()
	const group = "/apis/backup.yoink-backup.org/v1alpha2"
	widget := func(name, annotations string) string {
		return fmt.Sprintf(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata","metadata":{"namespace":"shop","name":%q,"uid":%q,"annotations":{%s}}}`, name, name+"-uid", annotations)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer viewer" {
			t.Errorf("%s without the caller's token", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("coverage wrote: %s %s", r.Method, r.URL.Path)
		}
		reply := func(body string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}
		if denied != "" && strings.HasSuffix(r.URL.Path, "/"+denied) {
			w.WriteHeader(http.StatusForbidden)
			reply(fmt.Sprintf(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403,"message":"%s is forbidden"}`, denied))
			return
		}
		switch r.URL.Path {
		case "/apis/test.example/v1":
			reply(`{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"test.example/v1","resources":[{"name":"widgets","kind":"Widget","namespaced":true,"verbs":["list"]}]}`)
		case group:
			reply(`{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"backup.yoink-backup.org/v1alpha2","resources":[{"name":"datasets","kind":"DataSet","namespaced":true,"verbs":["list"]}]}`)
		case group + "/backupenrollmentpolicies":
			list(w, "BackupEnrollmentPolicy", `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"BackupEnrollmentPolicy","metadata":{"name":"widgets"},"spec":{
				"subjects":[{"apiVersion":"test.example/v1","kind":"Widget"}],"procedureRef":{"kind":"ClusterBackupProcedure","name":"widget"},
				"instanceAnnotation":{"key":"test.example/enrollment","values":["enabled","disabled"]},
				"defaultEnrollment":{"otherwise":"enabled"},"tierAssignment":{"otherwise":"daily"}}}`, "")
		case group + "/datasets", group + "/namespaces/shop/datasets":
			list(w, "DataSet", `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"DataSet","metadata":{"namespace":"shop","name":"kept"},"spec":{
				"subjectRef":{"apiVersion":"test.example/v1","kind":"Widget","name":"kept"},"procedureRef":{"kind":"ClusterBackupProcedure","name":"widget"}}}`, "")
		case group + "/namespaces/other/datasets":
			list(w, "DataSet", "", "")
		case group + "/clusterbackupprocedures/widget":
			reply(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"ClusterBackupProcedure","metadata":{"name":"widget"},"spec":{"subjectTypes":[{"apiVersion":"test.example/v1","kind":"Widget"}]}}`)
		case group + "/backupquotas":
			list(w, "BackupQuota", "", "")
		case "/apis/test.example/v1/widgets", "/apis/test.example/v1/namespaces/shop/widgets":
			reply(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList","metadata":{},"items":[` +
				widget("kept", "") + "," + widget("forgotten", "") + "," + widget("scratch", `"test.example/enrollment":"disabled"`) + `]}`)
		case "/apis/test.example/v1/namespaces/other/widgets":
			reply(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList","metadata":{},"items":[]}`)
		case "/api/v1/namespaces/shop":
			reply(`{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadata","metadata":{"name":"shop"}}`)
		default:
			t.Errorf("unexpected read %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}
}

const everyStoreRegistered = "Every subject the policies select here that is not opted out has a Registered DataSet."

func TestTheCoveragePageNamesTheStoresWithoutABackup(t *testing.T) {
	h := handler(t, coverageCluster(t, ""))
	if w := request(h, "GET", "/coverage", ""); w.Code != 401 {
		t.Fatalf("anonymous: %d", w.Code)
	}
	w := request(h, "GET", "/coverage", "viewer")
	body := w.Body.String()
	for _, want := range []string{"Without a backup", "forgotten", "WouldRegister", "the enrollment has not registered it", "Opted out on purpose", "scratch", "Disabled",
		`href="/coverage" data-nav="coverage" aria-current="page"`, "1 registered"} {
		if w.Code != 200 || !strings.Contains(body, want) {
			t.Errorf("the page lacks %q: %d", want, w.Code)
		}
	}
	if strings.Contains(body, ">kept<") || strings.Contains(body, everyStoreRegistered) {
		t.Errorf("a registered store listed, or all claimed registered")
	}
	if w := request(h, "GET", "/coverage?namespace=other", "viewer"); !strings.Contains(w.Body.String(), "The policies select nothing here") {
		t.Errorf("an empty namespace: %d %s", w.Code, w.Body.String())
	}
	if w := request(h, "GET", "/coverage?namespace=No", "viewer"); w.Code != 400 {
		t.Errorf("an invalid namespace: %d", w.Code)
	}
}

// Overview and Data sets count registered data sets only, and link to the stores they leave out.
func TestTheListsOfDataSetsLinkToTheCoveragePage(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/datasets") {
			list(w, "DataSet", dataset, "")
			return
		}
		list(w, "Restore", "", "")
	})
	fleet, err := web.NewFleet([]web.FleetCluster{fleetTarget(t, "alpha", func(w http.ResponseWriter, r *http.Request) { list(w, "Restore", "", "") }),
		fleetTarget(t, "bravo", func(w http.ResponseWriter, r *http.Request) { list(w, "Restore", "", "") })}, web.Jobs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, console := range []http.Handler{h, fleet} {
		for path, href := range map[string]string{"/": `href="/coverage"`, "/datasets": `href="/coverage"`, "/?namespace=payments": `href="/coverage?namespace=payments"`} {
			main := request(console, "GET", path, "viewer").Body.String()
			if main = main[strings.Index(main, `<main`):]; !strings.Contains(main, href) {
				t.Errorf("%s does not link to %s", path, href)
			}
		}
	}
}

func TestTheCoveragePageNeverClaimsWhatTheCallerMayNotRead(t *testing.T) {
	body := request(handler(t, coverageCluster(t, "widgets")), "GET", "/coverage", "viewer").Body.String()
	if !strings.Contains(body, "You may not list widgets.test.example") || strings.Contains(body, everyStoreRegistered) || strings.Contains(body, "The policies select nothing here") {
		t.Errorf("a refused kind: %s", body)
	}
	for _, denied := range []string{"datasets", "backupenrollmentpolicies"} {
		body := request(handler(t, coverageCluster(t, denied)), "GET", "/coverage", "viewer").Body.String()
		if !strings.Contains(body, "Access denied") || !strings.Contains(body, denied+" is forbidden") || strings.Contains(body, everyStoreRegistered) {
			t.Errorf("refused %s: %s", denied, body)
		}
	}
}

func TestOneFailingClusterHidesNoOtherFromTheCoveragePage(t *testing.T) {
	alpha := fleetTarget(t, "alpha", coverageCluster(t, ""))
	bravo := fleetTarget(t, "bravo", coverageCluster(t, "datasets"))
	charlie := fleetTarget(t, "charlie", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "gone", http.StatusServiceUnavailable) })
	h, err := web.NewFleet([]web.FleetCluster{alpha, bravo, charlie}, web.Jobs{})
	if err != nil {
		t.Fatal(err)
	}
	body := request(h, "GET", "/coverage", "viewer").Body.String()
	for _, want := range []string{"forgotten", "Access denied", "Unavailable"} {
		if !strings.Contains(body, want) {
			t.Errorf("the fleet's page lacks %q", want)
		}
	}
	if one := request(h, "GET", "/coverage?cluster=alpha", "viewer").Body.String(); !strings.Contains(one, "forgotten") || strings.Contains(one, "Access denied") {
		t.Errorf("one cluster's coverage: %s", one)
	}
	if moved := request(h, "GET", "/clusters/alpha/coverage", "viewer"); moved.Code != http.StatusMovedPermanently || moved.Header().Get("Location") != "/coverage?cluster=alpha" {
		t.Errorf("a cluster's own list: %d to %q", moved.Code, moved.Header().Get("Location"))
	}
	// the fleet's MCP server of one cluster answers for that cluster
	out := clusterMCPAs(h, "alpha", toolCall("backup_coverage", `{}`), "viewer")
	if !strings.Contains(out, `"name":"forgotten"`) || !strings.Contains(out, `"cluster":"alpha"`) {
		t.Errorf("the fleet's MCP: %s", out)
	}
}

func clusterMCPAs(h http.Handler, cluster, body, token string) string {
	return clusterMCP(h, cluster, body, map[string]string{"Authorization": "Bearer " + token}).Body.String()
}

// postMCP calls a single cluster console's MCP server.
func postMCP(h http.Handler, body string) string {
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer viewer")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Body.String()
}

func TestTheMCPServerReportsTheStoresWithoutABackup(t *testing.T) {
	h := handler(t, coverageCluster(t, ""))
	call := func(body string) string { return postMCP(h, body) }
	if listed := call(toolList); !strings.Contains(listed, `"backup_coverage"`) {
		t.Fatalf("not listed: %s", listed)
	}
	var answer struct {
		Result struct {
			Structured struct {
				Clusters []struct {
					Coverage struct {
						Registered  int
						Unprotected []struct{ Namespace, Kind, Name, State string }
						OptedOut    []struct{ Name, State string }
						Reasons     map[string]string
					}
				}
			} `json:"structuredContent"`
		}
	}
	if err := json.Unmarshal([]byte(call(toolCall("backup_coverage", `{"namespace":"shop"}`))), &answer); err != nil {
		t.Fatal(err)
	}
	if len(answer.Result.Structured.Clusters) != 1 {
		t.Fatalf("got %+v", answer)
	}
	got := answer.Result.Structured.Clusters[0].Coverage
	if got.Registered != 1 || len(got.Unprotected) != 1 || got.Unprotected[0].Name != "forgotten" || got.Unprotected[0].State != "WouldRegister" ||
		len(got.OptedOut) != 1 || got.OptedOut[0].State != "Disabled" || got.Reasons["WouldRegister"] == "" {
		t.Errorf("got %+v", got)
	}
	for _, arguments := range []string{`{"namespace":"No"}`, `{"cluster":"alpha"}`, `{"namespace":null}`} {
		if out := call(toolCall("backup_coverage", arguments)); !strings.Contains(out, "-32602") {
			t.Errorf("%s: %s", arguments, out)
		}
	}
	denied := handler(t, coverageCluster(t, "datasets"))
	if out := postMCP(denied, toolCall("backup_coverage", `{}`)); !strings.Contains(out, `"isError":true`) || !strings.Contains(out, "datasets is forbidden") {
		t.Errorf("a refused read: %s", out)
	}
}
