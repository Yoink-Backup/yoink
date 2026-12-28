package web_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/web"
)

var runTools = []string{"request_point_drill", "request_point_beside", "start_backup", "start_restore_test", "stop_run",
	"plan_preserve", "preserve",
	"plan_recover", "recover", "recover_status", "finish_recover"}

// mcpCluster is one cluster's API as the run tools use it: it records each write with the credential it came with, and
// refuses every write when forbid is set, as the API server does for a caller without the right.
type mcpCluster struct {
	name     string
	forbid   bool
	mu       sync.Mutex
	requests int
	writes   []string
}

func (c *mcpCluster) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
	bound := "/apis/" + api.Group + "/" + api.Version + "/namespaces/payments"
	w.Header().Set("Content-Type", "application/json")
	body, _ := io.ReadAll(r.Body)
	dryRun := r.URL.Query().Get("dryRun") == "All"
	if r.Method != http.MethodGet && !dryRun {
		c.writes = append(c.writes, r.Method+" "+strings.TrimPrefix(r.URL.Path, bound)+" as "+r.Header.Get("Authorization"))
	}
	switch {
	case r.Method != http.MethodGet && c.forbid:
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
	case strings.Contains(r.URL.Path, "/validatingadmissionpolicybindings/"):
		fmt.Fprintf(w, `{"apiVersion":"admissionregistration.k8s.io/v1","kind":"ValidatingAdmissionPolicyBinding","spec":{"policyName":%q,"validationActions":["Deny"]}}`, filepath.Base(r.URL.Path))
	case r.URL.Path == bound+"/datasets/orders":
		object(w, "DataSet", `{"metadata":{"namespace":"payments","name":"orders"},"spec":{"procedureRef":{"kind":"ClusterBackupProcedure","name":"postgres"}}}`)
	case r.URL.Path == bound+"/backups" && r.Method == http.MethodGet:
		list(w, "Backup", `{"apiVersion":"`+api.Group+`/v1alpha2","kind":"Backup","metadata":{"namespace":"payments","name":"orders-1"},"spec":{"dataSetRef":{"name":"orders"}},"status":{"phase":"Succeeded","point":{"id":"p1"}}}`, "")
	case r.URL.Path == bound+"/backups" && r.Method == http.MethodPost:
		w.WriteHeader(http.StatusCreated)
		object(w, "Backup", `{"metadata":{"namespace":"payments","name":"orders-r1"}}`)
	case r.URL.Path == bound+"/restores" && r.Method == http.MethodPost:
		var restore map[string]any
		if json.Unmarshal(body, &restore) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if dryRun {
			restore["spec"].(map[string]any)["authorization"] = map[string]any{"cluster": c.name, "requestedBy": "operator", "dataSetUID": "uid",
				"dataSetGeneration": 1, "subjectUID": "subject",
				"store": map[string]any{"apiVersion": "postgresql.example/v1", "kind": "Database", "name": "orders"}}
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(restore)
	case r.URL.Path == bound+"/backups/orders-r1" && r.Method == http.MethodPatch:
		object(w, "Backup", `{"metadata":{"namespace":"payments","name":"orders-r1"}}`)
	default:
		notFound(w)
	}
}

func (c *mcpCluster) seen() (int, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests, slices.Clone(c.writes)
}

func mcpFleet(t *testing.T, jobs web.Jobs, clusters ...*mcpCluster) http.Handler {
	t.Helper()
	var targets []web.FleetCluster
	for _, c := range clusters {
		targets = append(targets, fleetTarget(t, c.name, c.serve))
	}
	h, err := web.NewFleet(targets, jobs)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func clusterMCP(h http.Handler, cluster, body string, header map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/clusters/"+cluster+"/mcp", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer operator")
	r.Header.Set("Content-Type", "application/json")
	for key, value := range header {
		r.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func toolCall(tool, arguments string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, arguments)
}

const toolList = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

var runCalls = []struct{ tool, arguments, write, result string }{
	{"start_backup", `{"namespace":"payments","dataSet":"orders"}`, "POST /backups", "orders-r1"},
	{"start_restore_test", `{"namespace":"payments","dataSet":"orders"}`, "POST /restores", "orders-t"},
	{"request_point_drill", `{"namespace":"payments","dataSet":"orders","requestName":"check","point":"p1"}`, "POST /restores", "check"},
	{"request_point_beside", `{"namespace":"payments","dataSet":"orders","requestName":"copy","point":"p1","reason":"compare rows"}`, "POST /restores", "copy"},
	{"stop_run", `{"namespace":"payments","run":"orders-r1"}`, "PATCH /backups/orders-r1", "orders-r1"},
}

// With jobs on, each cluster's MCP server in a fleet starts and stops runs: in that cluster alone, with the caller's
// token.
func TestAFleetsMCPServerStartsAndStopsRunsOfItsClusterAsTheCaller(t *testing.T) {
	for _, run := range runCalls {
		t.Run(run.tool, func(t *testing.T) {
			alpha, bravo := &mcpCluster{name: "alpha"}, &mcpCluster{name: "bravo"}
			h := mcpFleet(t, web.Jobs{Enabled: true}, alpha, bravo)
			if listed := clusterMCP(h, "alpha", toolList, nil).Body.String(); !strings.Contains(listed, `"`+run.tool+`"`) {
				t.Fatalf("the fleet's MCP lacks %s: %s", run.tool, listed)
			}
			out := clusterMCP(h, "alpha", toolCall(run.tool, run.arguments), nil).Body.String()
			if strings.Contains(out, `"isError":true`) || strings.Contains(out, `"error"`) || !strings.Contains(out, run.result) {
				t.Fatalf("got %s", out)
			}
			if _, writes := alpha.seen(); !slices.Equal(writes, []string{run.write + " as Bearer operator"}) {
				t.Errorf("alpha's writes: %q", writes)
			}
			if requests, _ := bravo.seen(); requests != 0 {
				t.Errorf("bravo got %d requests", requests)
			}
		})
	}
}

// The API server decides: its refusal of the caller comes back as the tool's error.
func TestAFleetsMCPServerPassesOnTheAPIsRefusal(t *testing.T) {
	for _, run := range runCalls {
		t.Run(run.tool, func(t *testing.T) {
			alpha := &mcpCluster{name: "alpha", forbid: true}
			h := mcpFleet(t, web.Jobs{Enabled: true}, alpha)
			out := clusterMCP(h, "alpha", toolCall(run.tool, run.arguments), nil).Body.String()
			if !strings.Contains(out, `"isError":true`) || !strings.Contains(out, "Forbidden") {
				t.Fatalf("got %s", out)
			}
		})
	}
}

func TestAFleetsMCPServerOnlyReadsWithoutJobs(t *testing.T) {
	alpha := &mcpCluster{name: "alpha"}
	h := mcpFleet(t, web.Jobs{}, alpha)
	listed := clusterMCP(h, "alpha", toolList, nil).Body.String()
	for _, tool := range []string{"backup_status", "list_point_files", "read_point_file"} {
		if !strings.Contains(listed, `"`+tool+`"`) {
			t.Errorf("the fleet's MCP lacks %s: %s", tool, listed)
		}
	}
	for _, tool := range runTools {
		if strings.Contains(listed, `"`+tool+`"`) {
			t.Errorf("the fleet's MCP offers %s without jobs", tool)
		}
	}
	for _, run := range runCalls {
		if out := clusterMCP(h, "alpha", toolCall(run.tool, run.arguments), nil).Body.String(); !strings.Contains(out, "Unknown tool") {
			t.Errorf("%s without jobs: %s", run.tool, out)
		}
	}
	if requests, _ := alpha.seen(); requests != 0 {
		t.Errorf("alpha got %d requests", requests)
	}
}

// A browser cannot use a fleet's MCP server: a request with an Origin, even the console's own, without a bearer token or
// not of JSON reaches no cluster.
func TestAFleetsMCPServerKeepsBrowsersOut(t *testing.T) {
	alpha := &mcpCluster{name: "alpha"}
	h := mcpFleet(t, web.Jobs{Enabled: true, Origin: "https://yoink.example"}, alpha)
	body := toolCall("start_backup", `{"namespace":"payments","dataSet":"orders"}`)
	for _, tc := range []struct {
		cluster string
		header  map[string]string
		code    int
	}{
		{"alpha", map[string]string{"Origin": "https://yoink.example"}, http.StatusForbidden},
		{"alpha", map[string]string{"Origin": "https://elsewhere.example"}, http.StatusForbidden},
		{"alpha", map[string]string{"Authorization": ""}, http.StatusUnauthorized},
		{"alpha", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, http.StatusUnsupportedMediaType},
		{"alpha", map[string]string{"Content-Type": "text/plain"}, http.StatusUnsupportedMediaType},
		{"bravo", nil, http.StatusNotFound},
	} {
		if w := clusterMCP(h, tc.cluster, body, tc.header); w.Code != tc.code {
			t.Errorf("%s %v: got %d, want %d", tc.cluster, tc.header, w.Code, tc.code)
		}
	}
	if requests, _ := alpha.seen(); requests != 0 {
		t.Errorf("alpha got %d requests", requests)
	}
}
