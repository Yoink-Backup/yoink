package web_test

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/web"
)

func fleetTarget(t *testing.T, name string, handler http.HandlerFunc) web.FleetCluster {
	t.Helper()
	server := httptest.NewTLSServer(commonAPI(handler))
	t.Cleanup(server.Close)
	return web.FleetCluster{Name: name, Server: server.URL, CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
}

func TestFleetIsolatesCallersFailuresAndClusterOperations(t *testing.T) {
	var reads, denials, actions atomic.Int32
	a := fleetTarget(t, "alpha", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer viewer" {
			t.Error("wrong caller on alpha")
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/datasets"):
			reads.Add(1)
			list(w, "DataSet", dataset, "")
		case strings.HasSuffix(r.URL.Path, "/restores"):
			list(w, "Restore", restore, "")
		case strings.HasSuffix(r.URL.Path, "/datasets/orders"):
			// a run's start first reads its DataSet: the mutation reached this cluster
			actions.Add(1)
			http.Error(w, "Forbidden", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	})
	b := fleetTarget(t, "bravo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer viewer" {
			t.Error("wrong caller on bravo")
		}
		denials.Add(1)
		http.Error(w, "Forbidden", http.StatusForbidden)
	})
	c := fleetTarget(t, "charlie", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
	})
	h, err := web.NewFleet([]web.FleetCluster{a, b, c}, web.Jobs{Enabled: true, Origin: "https://yoink.example"})
	if err != nil {
		t.Fatal(err)
	}
	if w := request(h, "GET", "/", ""); w.Code != 401 || reads.Load() != 0 || denials.Load() != 0 {
		t.Fatal("anonymous call reached a cluster")
	}
	page := request(h, "GET", "/datasets?namespace=payments", "viewer")
	for _, want := range []string{"All clusters", "Access denied", "Unavailable", "/clusters/alpha/namespaces/payments/datasets/orders"} {
		if page.Code != 200 || !strings.Contains(page.Body.String(), want) {
			t.Errorf("fleet page lacks %q: %d", want, page.Code)
		}
	}
	before := denials.Load()
	filtered := request(h, "GET", "/api/v1/status?cluster=alpha&namespace=payments", "viewer")
	if filtered.Code != 200 || !strings.Contains(filtered.Body.String(), `"orders"`) || strings.Contains(filtered.Body.String(), `"bravo"`) || denials.Load() != before {
		t.Error("filter did not isolate alpha")
	}
	// a cluster's own list, as links from before name it, is the fleet's list of that cluster
	if moved := request(h, "GET", "/clusters/alpha/?namespace=payments", "viewer"); moved.Code != http.StatusMovedPermanently || moved.Header().Get("Location") != "/?cluster=alpha&namespace=payments" {
		t.Errorf("a cluster's own list: %d to %q", moved.Code, moved.Header().Get("Location"))
	}
	detail := request(h, "GET", "/?cluster=alpha&namespace=payments", "viewer")
	if detail.Code != 200 || !strings.Contains(detail.Body.String(), `action="/"`) || !strings.Contains(detail.Body.String(), `<option value="alpha" selected>`) {
		t.Error("namespace navigation lost the cluster")
	}
	// a cluster's MCP server in the fleet only reads (TestAFleetServesEachClustersReadingMCPTools): no tool starts a run
	mcp := httptest.NewRequest(http.MethodPost, "/clusters/alpha/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcp.Header.Set("Authorization", "Bearer viewer")
	mcp.Header.Set("Content-Type", "application/json")
	listed := httptest.NewRecorder()
	h.ServeHTTP(listed, mcp)
	if listed.Code != http.StatusOK || strings.Contains(listed.Body.String(), "start_backup") || strings.Contains(listed.Body.String(), "stop_run") {
		t.Fatalf("the fleet's MCP server offers mutations: %d %s", listed.Code, listed.Body.String())
	}
	beforeActions := actions.Load()
	for _, path := range []string{"/api/v1/jobs", "/clusters/unregistered/api/v1/jobs", "/clusters/alpha/api/v1/jobs"} {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"kind":"backup","namespace":"payments","dataSet":"orders"}`))
		r.Header.Set("Authorization", "Bearer viewer")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code < 400 {
			t.Errorf("unexpected mutation success on %s", path)
		}
	}
	if actions.Load()-beforeActions != 1 || denials.Load() != before {
		t.Fatalf("mutation routed to an unexpected cluster: %d and %d", actions.Load(), denials.Load())
	}
	before = denials.Load()
	if w := request(h, "GET", "/?cluster=outside", "viewer"); w.Code != 200 || !strings.Contains(w.Body.String(), "which this console does not have") || strings.Contains(w.Body.String(), "orders") {
		t.Error("a cluster the console does not have was not shown as such")
	}
	if w := request(h, "GET", "/api/v1/status?cluster=outside", "viewer"); w.Code != 404 || denials.Load() != before {
		t.Error("unregistered target accepted")
	}
	if _, err := web.NewFleet([]web.FleetCluster{a, a}, web.Jobs{Enabled: false, Origin: ""}); err == nil {
		t.Error("duplicate cluster accepted")
	}
	for _, server := range []string{"http://untrusted", "https://user@example.com", "https://example.com/path"} {
		a.Server = server
		if _, err := web.NewFleet([]web.FleetCluster{a}, web.Jobs{Enabled: false, Origin: ""}); err == nil {
			t.Errorf("accepted invalid API origin %s", server)
		}
	}
}

func TestFleetSameNameDataSetsHaveDifferentTargets(t *testing.T) {
	api := func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/datasets") {
			list(w, "DataSet", dataset, "")
			return
		}
		list(w, "Restore", "", "")
	}
	h, err := web.NewFleet([]web.FleetCluster{fleetTarget(t, "one", api), fleetTarget(t, "two", api)}, web.Jobs{Enabled: false, Origin: ""})
	if err != nil {
		t.Fatal(err)
	}
	page := request(h, "GET", "/datasets", "viewer").Body.String()
	for _, cluster := range []string{"one", "two"} {
		link := fmt.Sprintf("/clusters/%s/namespaces/payments/datasets/orders", cluster)
		if !strings.Contains(page, link) {
			t.Errorf("missing distinct link %s", link)
		}
	}
}

func TestFleetChecksAdmittedClusterBeforeCreatingRestore(t *testing.T) {
	var persisted, previews atomic.Int32
	reported := "other"
	target := fleetTarget(t, "cell", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/namespaces/app/restores") || r.Header.Get("Authorization") != "Bearer operator" {
			t.Errorf("unexpected API request")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var obj map[string]any
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			t.Error(err)
			return
		}
		spec := obj["spec"].(map[string]any)
		if r.URL.Query().Get("dryRun") == "All" {
			previews.Add(1)
			spec["authorization"] = map[string]any{"cluster": reported, "requestedBy": "operator", "dataSetUID": "uid", "dataSetGeneration": 1, "subjectUID": "subject",
				"store": map[string]any{"apiVersion": "postgresql.example/v1", "kind": "Database", "name": "orders"}}
		} else {
			persisted.Add(1)
			auth, ok := spec["authorization"].(map[string]any)
			if !ok || auth["cluster"] != "cell" {
				t.Error("create did not carry the target binding")
			}
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(obj)
	})
	h, err := web.NewFleet([]web.FleetCluster{target}, web.Jobs{Enabled: true, Origin: "https://yoink.example"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		cluster string
		code    int
	}{{"other", 409}, {"cell", 201}} {
		reported = tc.cluster
		r := httptest.NewRequest("POST", "/clusters/cell/api/v1/jobs", strings.NewReader(`{"kind":"request-point-drill","namespace":"app","dataSet":"orders","requestName":"check","point":"p1"}`))
		r.Header.Set("Authorization", "Bearer operator")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Errorf("cluster %s got %d, want %d", reported, w.Code, tc.code)
		}
	}
	if persisted.Load() != 1 || previews.Load() != 2 {
		t.Fatalf("unexpected calls: %d previews, %d writes", previews.Load(), persisted.Load())
	}
}

func TestFleetNavigationAndNamespaceChoices(t *testing.T) {
	target := fleetTarget(t, "alpha", func(w http.ResponseWriter, r *http.Request) {
		if procedureReads(w, r) {
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/datasets"):
			list(w, "DataSet", dataset, "")
		case strings.HasSuffix(r.URL.Path, "/restores"):
			list(w, "Restore", restore, "")
		default:
			t.Errorf("unexpected inventory read %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	h, err := web.NewFleet([]web.FleetCluster{target}, web.Jobs{Enabled: false, Origin: ""})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/?cluster=alpha"} {
		body := request(h, "GET", path, "viewer").Body.String()
		if strings.Contains(body, `aria-label="Breadcrumb"`) {
			t.Errorf("%s, a list, has breadcrumbs", path)
		}
		for _, want := range []string{`aria-label="Main navigation"`, `name="namespace" data-namespace-picker`, `value="payments"`, `data-nav="runs"`, "oidc:jonas"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %s", path, want)
			}
		}
	}
}
