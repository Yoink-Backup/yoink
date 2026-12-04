// Package web_test exercises the status API and browser page against a TLS Kubernetes API.
package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/web"
)

const dataset = `{
    "metadata":{"name":"orders","namespace":"payments","uid":"orders-uid","generation":1,"annotations":{"private":"never-return-this"}},
    "spec":{"subjectRef":{"apiVersion":"stores.example.com/v1alpha1","kind":"PostgreSQLDatabase","name":"orders"},
        "procedureRef":{"kind":"ClusterBackupProcedure","name":"postgres"}},
    "status":{"enrollment":{"observedGeneration":1,"state":"Registered","policy":"managed","tier":"t1"}}
}`
const restore = `{
    "metadata":{"namespace":"payments","name":"restore-orders","creationTimestamp":"2026-11-25T05:00:00Z"},
    "spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sha256:1111111111111111111111111111111111111111111111111111111111111111"},"mode":"beside",
        "authorization":{"cluster":"cell","dataSetUID":"orders-uid","dataSetGeneration":1,"subjectUID":"s","requestedBy":"oidc:jonas"}},
    "status":{
        "phase":"Succeeded","steps":[{"name":"restore-1","state":"Succeeded","message":"3 tables restored"}]
    }
}`

func handler(t *testing.T, upstream http.HandlerFunc) http.Handler {
	t.Helper()
	return handlerWithJobs(t, upstream, false, "")
}

func handlerWithJobs(t *testing.T, upstream http.HandlerFunc, enableJobs bool, origin string) http.Handler {
	t.Helper()
	return testConsole(t, upstream, enableJobs, origin)
}

// commonAPI is an API server that says who its caller is, as every page asks for the person menu, lets the caller list
// Events but holds none, which the pages show, and serves the rest from upstream.
func commonAPI(upstream http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" {
			body, _ := io.ReadAll(r.Body)
			object, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
			if review, ok := object.(*authorizationv1.SelfSubjectAccessReview); err == nil && ok && review.Spec.ResourceAttributes != nil && review.Spec.ResourceAttributes.Resource == "events" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`))
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events") && r.URL.Query().Get("watch") == "" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"EventList","items":[]}`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/apis/authentication.k8s.io/v1/selfsubjectreviews" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"oidc:jonas","groups":["operators","system:authenticated"]}}}`))
			return
		}
		upstream(w, r)
	}
}

func testConsole(t *testing.T, upstream http.HandlerFunc, enableJobs bool, origin string) http.Handler {
	t.Helper()
	server := httptest.NewTLSServer(commonAPI(upstream))
	t.Cleanup(server.Close)
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := web.NewHandler("cell", server.Listener.Addr().String(), file, web.Jobs{Enabled: enableJobs, Origin: origin})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func request(h http.Handler, method, path, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// object answers a get of one object of the platform's API.
func object(w http.ResponseWriter, kind, item string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, strings.Replace(item, "{", fmt.Sprintf(`{"apiVersion":%q,"kind":%q,`, api.Group+"/"+api.Version, kind), 1))
}

func notFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
}

func list(w http.ResponseWriter, kind, items, next string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"apiVersion":%q,"kind":%q,"metadata":{"continue":%q},"items":[%s]}`, api.Group+"/"+api.Version, kind+"List", next, items)
}

func TestStatusReadsOnlyBackupObjectsWithTheCurrentCaller(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		if procedureReads(w, r) {
			return
		}
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer viewer" {
			t.Error("unexpected method or caller")
			w.WriteHeader(403)
			return
		}
		prefix := "/apis/" + api.Group + "/" + api.Version + "/"
		switch r.URL.Path {
		case prefix + "datasets":
			if r.URL.Query().Get("continue") == "" {
				list(w, "DataSet", `{"metadata":{"namespace":"z","name":"unreconciled"}}`, "second")
			} else {
				list(w, "DataSet", dataset, "")
			}
		case prefix + "restores", prefix + "namespaces/payments/restores":
			list(w, "Restore", restore, "")
		case prefix + "namespaces/payments/datasets":
			// a data set's page reads its namespace
			list(w, "DataSet", dataset, "")
		case prefix + "namespaces/payments/restores/restore-orders":
			object(w, "Restore", restore)
		case prefix + "namespaces/payments/datasets/orders":
			object(w, "DataSet", dataset)
		case "/apis/" + api.Group + "/" + api.Version + "/namespaces/payments/backups/restore-orders":
			notFound(w)
		case "/apis/batch/v1/namespaces/payments/jobs":
			// a data set's runs: the earlier engine's worker Jobs
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"apiVersion":"batch/v1","kind":"JobList","items":[]}`)
		default:
			t.Errorf("unexpected resource %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	w := request(h, "GET", "/api/v1/status", "viewer")
	if w.Code != 200 || strings.Contains(w.Body.String(), "never-return-this") {
		t.Fatalf("status %d or private data disclosed", w.Code)
	}
	var s web.Status
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	// a DataSet that names no procedure is no part of the view
	if s.InventoryScope != "registeredDataSets" || len(s.DataSets) != 1 || s.DataSets[0].Name != "orders" || s.DataSets[0].Tier != "t1" {
		t.Fatalf("inventory: %+v", s)
	}
	if len(s.Restores) != 1 || len(s.Restores[0].Steps) != 1 {
		t.Fatalf("status: %+v", s)
	}
	page := request(h, "GET", "/datasets", "viewer").Body.String() + request(h, "GET", "/clusters/cell/namespaces/payments/datasets/orders", "viewer").Body.String() +
		request(h, "GET", "/clusters/cell/namespaces/payments/runs/restore-orders", "viewer").Body.String()
	for _, want := range []string{"orders", "payments", "beside", "restore-orders", "3 tables restored"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, "never-return-this") {
		t.Fatal("private data disclosed")
	}
}

func TestEachRequestNeedsItsOwnCredentialsAndAllReadsMustSucceed(t *testing.T) {
	calls := 0
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		user := r.Header.Get("Authorization")
		if user == "Bearer good" && strings.HasSuffix(r.URL.Path, "/datasets") {
			list(w, "DataSet", dataset, "")
			return
		}
		code := 403
		if user == "Bearer expired" {
			code = 401
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":%q,"message":"never-return-this","code":%d}`, http.StatusText(code), code)
	})
	for _, path := range []string{"/", "/api/v1/status"} {
		for _, c := range []struct {
			token string
			code  int
		}{{"", 401}, {"expired", 401}, {"good", 403}} {
			w := request(h, "GET", path, c.token)
			if w.Code != c.code || strings.Contains(w.Body.String(), "orders") || strings.Contains(w.Body.String(), "never-return-this") || w.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s returned %d: %s", path, w.Code, w.Body.String())
			}
		}
		if w := request(h, "POST", path, "good"); w.Code != 405 {
			t.Errorf("POST returned %d", w.Code)
		}
	}
	if calls != 6 {
		t.Fatalf("%d API calls", calls)
	}
}

func TestStatusRefusesRedirectsWithoutForwardingCredentials(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("redirect followed") }))
	defer other.Close()
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	if w := request(h, "GET", "/api/v1/status", "viewer"); w.Code != 502 {
		t.Fatalf("redirect returned %d", w.Code)
	}
}

func TestIdentityHeadersAndDuplicateCredentialsDoNotSelectACaller(t *testing.T) {
	h := handler(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid request reached Kubernetes") })
	for _, auth := range [][]string{nil, {"Basic example"}, {"Bearer first", "Bearer second"}, {"Bearer first,second"}, {"Bearer "}} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Forwarded-User", "example")
		r.Header.Set("Cookie", "session=test")
		for _, value := range auth {
			r.Header.Add("Authorization", value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("invalid credentials returned %d", w.Code)
		}
	}
}

func TestConcurrentViewersReadUnderTheirOwnIdentity(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		if procedureReads(w, r) {
			return
		}
		user := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case user != "alice" && user != "bob":
			t.Error("unexpected caller")
			w.WriteHeader(http.StatusUnauthorized)
		case strings.HasSuffix(r.URL.Path, "/datasets"):
			list(w, "DataSet", fmt.Sprintf(`{"metadata":{"name":%q,"namespace":"app"},"spec":{"procedureRef":{"kind":"ClusterBackupProcedure","name":"p"}}}`, user), "")
		case strings.HasSuffix(r.URL.Path, "/restores"):
			list(w, "Restore", fmt.Sprintf(`{"metadata":{"name":%q,"namespace":"app"},"spec":{"dataSetRef":{"name":%q},"mode":"drill"}}`, user, user), "")
		case procedureReads(w, r):
		default:
			t.Error("unexpected resource")
			w.WriteHeader(http.StatusNotFound)
		}
	})
	for _, user := range []string{"alice", "bob"} {
		t.Run(user, func(t *testing.T) {
			t.Parallel()
			w := request(h, http.MethodGet, "/api/v1/status", user)
			var s web.Status
			if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
				t.Fatal(err)
			}
			if w.Code != 200 || len(s.DataSets) != 1 || s.DataSets[0].Name != user || len(s.Restores) != 1 || s.Restores[0].Name != user {
				t.Fatal("received another caller's inventory")
			}
		})
	}
}

func TestMCPStatusReadsWithTheCurrentCaller(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer denied-staff" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","message":"never-return-this","code":403}`)
			return
		}
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer staff-viewer" {
			t.Errorf("unexpected method or Kubernetes credential")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/datasets") {
			list(w, "DataSet", dataset, "")
		} else {
			list(w, "Restore", restore, "")
		}
	})
	post := func(token, origin, payload string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	request := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"backup_status","arguments":{}}}`
	if w := post("", "", request); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated response: %d", w.Code)
	}
	if w := post("staff-viewer", "https://external.example", request); w.Code != http.StatusForbidden {
		t.Fatalf("browser origin response: %d", w.Code)
	}
	denied := post("denied-staff", "", request)
	if denied.Code != http.StatusOK || !strings.Contains(denied.Body.String(), `"isError":true`) ||
		strings.Contains(denied.Body.String(), "never-return-this") || strings.Contains(denied.Body.String(), "structuredContent") {
		t.Fatalf("denied status %d: %s", denied.Code, denied.Body)
	}
	w := post("staff-viewer", "", request)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"structuredContent":`) ||
		!strings.Contains(w.Body.String(), `"name":"orders"`) || strings.Contains(w.Body.String(), "never-return-this") {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
}

func TestMCPNegotiatesProtocolVersions(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("initialization should not access Kubernetes")
		w.WriteHeader(http.StatusInternalServerError)
	})
	for _, tc := range []struct {
		requested, header, negotiated string
		code                          int
	}{
		{"2025-06-18", "", "2025-06-18", http.StatusOK},
		{"unknown", "", "2025-11-25", http.StatusOK},
		{"2025-11-25", "unknown", "", http.StatusBadRequest},
	} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"initialize","params":{"protocolVersion":%q}}`, tc.requested)
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer staff-viewer")
		r.Header.Set("Content-Type", "application/json")
		if tc.header != "" {
			r.Header.Set("MCP-Protocol-Version", tc.header)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code || (tc.negotiated != "" && !strings.Contains(w.Body.String(), `"protocolVersion":"`+tc.negotiated+`"`)) {
			t.Errorf("requested %s with header %q: %d %s", tc.requested, tc.header, w.Code, w.Body)
		}
	}
}

func TestABackupOfAProcedureDataSetIsABackupTheCallerRequests(t *testing.T) {
	var created map[string]any
	h := handlerWithJobs(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer staff-operator" {
			t.Error("a Kubernetes request lacked the caller's credential")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/"+api.Group+"/"+api.Version+"/namespaces/shop/datasets/payments":
			fmt.Fprint(w, `{"apiVersion":"`+api.Group+`/`+api.Version+`","kind":"DataSet","metadata":{"namespace":"shop","name":"payments"},"spec":{"procedureRef":{"kind":"ClusterBackupProcedure","name":"postgres-logical-v2"}}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/apis/"+api.Group+"/"+api.Version+"/namespaces/shop/backups":
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"apiVersion":"`+api.Group+`/`+api.Version+`","kind":"Backup","metadata":{"namespace":"shop","name":"payments-x7k2p"}}`)
		default:
			// no CronJob, no Job and no admission guard of the earlier engine
			t.Errorf("unexpected Kubernetes request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, true, "")
	r := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(`{"kind":"backup","namespace":"shop","dataSet":"payments"}`))
	r.Header.Set("Authorization", "Bearer staff-operator")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"name":"payments-x7k2p"`) {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	want := map[string]any{"dataSetRef": map[string]any{"name": "payments"}, "trigger": "request"}
	if !reflect.DeepEqual(created["spec"], want) || !strings.HasPrefix(created["metadata"].(map[string]any)["name"].(string), "payments-r") {
		t.Errorf("unexpected Backup: %v", created)
	}
}

func TestBrowserJobFormsRequireTheConfiguredOrigin(t *testing.T) {
	action := "Deny"
	const origin = "https://backup.example"
	h := handlerWithJobs(t, func(w http.ResponseWriter, r *http.Request) {
		if procedureReads(w, r) {
			return
		}
		token := r.Header.Get("Authorization")
		if token != "Bearer staff-operator" && token != "Bearer staff-viewer" && token != "Bearer backup-only" {
			t.Error("unexpected Kubernetes credential")
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/datasets"):
			list(w, "DataSet", dataset, "")
		case strings.HasSuffix(r.URL.Path, "/restores"):
			list(w, "Restore", "", "")
		case strings.HasSuffix(r.URL.Path, "/datasets/orders"):
			object(w, "DataSet", dataset)
		case r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" && r.Method == http.MethodPost:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			object, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
			review, ok := object.(*authorizationv1.SelfSubjectAccessReview)
			if err != nil || !ok || review.Spec.ResourceAttributes == nil {
				t.Errorf("unexpected access review: %v", err)
				return
			}
			attrs := review.Spec.ResourceAttributes
			if attrs.Verb == "patch" && (attrs.Namespace != "payments" || attrs.Name != "orders" ||
				attrs.Group != "stores.example.com" || attrs.Resource != "postgresqldatabases") {
				t.Errorf("database access review is not scoped to the data set: %+v", attrs)
			}
			allowed := token == "Bearer staff-operator" ||
				token == "Bearer backup-only" && attrs.Resource == "backups"
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":%t}}`, allowed)
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"apiVersion":"admissionregistration.k8s.io/v1","kind":"ValidatingAdmissionPolicyBinding","spec":{"policyName":%q,"validationActions":[%q]}}`, filepath.Base(r.URL.Path), action)
		}
	}, true, origin)
	// a data set's forms are on its page; the earlier engine's online restore and its switch are gone
	const page = "/clusters/cell/namespaces/payments/datasets/orders"
	status := request(h, http.MethodGet, page+"?do=backup", "staff-operator")
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `action="/jobs?namespace=payments"`) ||
		!strings.Contains(status.Body.String(), `name="kind" value="backup"`) ||
		status.Header().Get("Referrer-Policy") != "same-origin" ||
		!strings.Contains(status.Header().Get("Content-Security-Policy"), "form-action 'self'") {
		t.Fatalf("status view did not include the job form")
	}
	for _, body := range []string{status.Body.String(), request(h, http.MethodGet, page, "staff-operator").Body.String()} {
		for _, gone := range []string{`value="restore-drill"`, `value="restore-beside"`, `value="restore-switch"`, `value="confirm-switch"`, `name="at"`} {
			if strings.Contains(body, gone) {
				t.Errorf("a page still offers the earlier engine's online restore: %s", gone)
			}
		}
	}
	viewer := request(h, http.MethodGet, page+"?do=backup", "staff-viewer")
	if viewer.Code != http.StatusOK || !strings.Contains(viewer.Body.String(), `<button type="submit" disabled>`) {
		t.Fatalf("read-only caller received job controls")
	}
	// the list no longer holds actions: the data set's page opens its backup's form
	backupOnly := request(h, http.MethodGet, page+"?do=backup", "backup-only")
	if backupOnly.Code != http.StatusOK || !strings.Contains(backupOnly.Body.String(), `name="kind" value="backup"`) ||
		strings.Contains(backupOnly.Body.String(), "disabled>Start backup") {
		t.Fatal("backup-only caller received incorrect controls")
	}
	for _, attempt := range []struct {
		origin, data string
		want         int
	}{
		{"", "namespace=payments&dataSet=orders&kind=backup", http.StatusForbidden},
		{"https://other.example", "namespace=payments&dataSet=orders&kind=backup", http.StatusForbidden},
		{origin, "namespace=payments&dataSet=orders&kind=backup&kind=restore", http.StatusBadRequest},
		// the earlier engine's online restore and its switch are no action any more
		{origin, "namespace=payments&dataSet=orders&kind=restore-drill", http.StatusBadRequest},
		{origin, "namespace=payments&dataSet=orders&kind=restore-drill&at=2026-11-25T12:00:00Z", http.StatusBadRequest},
		{origin, "namespace=payments&dataSet=orders&kind=restore-switch&at=2026-11-25T12:00:00Z&reason=why", http.StatusBadRequest},
		{origin, "namespace=payments&dataSet=orders&kind=confirm-switch&restore=orders-verified&target=orders_copy&backup=20261125t040000z&confirmation=orders", http.StatusBadRequest},
	} {
		r := httptest.NewRequest(http.MethodPost, "/jobs", strings.NewReader(attempt.data))
		r.Header.Set("Origin", attempt.origin)
		r.Header.Set("Authorization", "Bearer staff-operator")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != attempt.want {
			t.Errorf("origin %q: got %d, want %d", attempt.origin, w.Code, attempt.want)
		}
	}
}

func TestProcedureBindingShowsEnrollmentWithoutClaimingLegacyRuns(t *testing.T) {
	const bound = `{"metadata":{"namespace":"shop","name":"orders","generation":2},"spec":{"subjectRef":{"apiVersion":"apps/v1","kind":"StatefulSet","name":"source"},"procedureRef":{"kind":"BackupProcedure","name":"native"},"inputs":{"archive":{"apiVersion":"example.org/v1","kind":"Bucket","name":"app-backups"}}},"status":{"kind":"postgres","tier":"old-tier","lastBackup":{"job":"earlier-legacy-job","phase":"Succeeded"},"enrollment":{"observedGeneration":2,"state":"Registered","policy":"managed","tier":"new-tier","subjectUID":"private-id"}}}`
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer viewer" || r.Method != "GET" {
			t.Fatal("status access changed")
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/datasets"):
			list(w, "DataSet", bound, "")
		case strings.HasSuffix(r.URL.Path, "/restores"):
			list(w, "Restore", "", "")
		case strings.HasSuffix(r.URL.Path, "/backups"):
			list(w, "Backup", "", "")
		case strings.HasSuffix(r.URL.Path, "/backuptiers/new-tier"):
			http.Error(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`, http.StatusForbidden)
		default:
			t.Errorf("unexpected resource %v", r.URL)
			http.NotFound(w, r)
		}
	})
	for _, path := range []string{"/api/v1/status", "/clusters/cell/namespaces/shop/datasets/orders?tab=events"} {
		w := request(h, "GET", path, "viewer")
		body := w.Body.String()
		tier := "new-tier"
		if path != "/api/v1/status" {
			tier = "NEW-TIER" // the page shows every tier in capitals
		}
		for _, v := range []string{"Registered", "managed", tier, "StatefulSet", "native", "app-backups"} {
			if w.Code != 200 || !strings.Contains(body, v) {
				t.Errorf("%s missing %s, code %d", path, v, w.Code)
			}
		}
		for _, v := range []string{"private-id", "old-tier", "earlier-legacy-job"} {
			if strings.Contains(body, v) {
				t.Errorf("%s exposed %s", path, v)
			}
		}
	}
}

// A data set's conditions show on its events tab in each status the API allows, each in its pill: a condition's status
// is a typed string, which the page's functions take as the word it is.
func TestTheEventsTabShowsConditionsOfEveryStatus(t *testing.T) {
	const set = `{"metadata":{"namespace":"shop","name":"shop","generation":1},"spec":{"subjectRef":{"apiVersion":"v1","kind":"ServiceAccount","name":"reader"},"procedureRef":{"kind":"BackupProcedure","name":"native"}},` +
		`"status":{"enrollment":{"observedGeneration":1,"state":"Registered","tier":"hourly"},"conditions":[` +
		`{"type":"RecoveryBundle","status":"True","reason":"ImagesHeld","message":"every image is held","lastTransitionTime":"2026-11-30T11:18:23Z"},` +
		`{"type":"Mirrored","status":"False","reason":"MirrorMissing","message":"no mirror holds it","lastTransitionTime":"2026-11-30T11:18:23Z"},` +
		`{"type":"Checked","status":"Unknown","reason":"","message":""}]}}`
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/datasets"):
			list(w, "DataSet", set, "")
		case strings.HasSuffix(r.URL.Path, "/restores"):
			list(w, "Restore", "", "")
		case strings.HasSuffix(r.URL.Path, "/backups"):
			list(w, "Backup", "", "")
		default:
			notFound(w)
		}
	})
	w := request(h, "GET", "/clusters/cell/namespaces/shop/datasets/shop?tab=events", "viewer")
	if w.Code != http.StatusOK {
		t.Fatalf("code %d: %s", w.Code, w.Body.String())
	}
	for _, want := range []string{`<span class="badge ok">True</span>`, `<span class="badge fail">False</span>`, `<span class="badge off">Unknown</span>`,
		"<code>RecoveryBundle</code>", "every image is held", "<code>MirrorMissing</code>", "no mirror holds it"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("the tab lacks %s", want)
		}
	}
}

// A page whose read of its cluster fails says which cluster did not answer and what it answered, instead of a bare
// status code.
func TestAPageWhoseReadFailsSaysWhy(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"etcdserver: request timed out","reason":"InternalError","code":500}`))
	})
	for _, path := range []string{"/clusters/cell/namespaces/shop/datasets/orders?tab=events", "/datasets?namespace=shop"} {
		w := request(h, "GET", path, "viewer")
		body := w.Body.String()
		if w.Code != http.StatusBadGateway {
			t.Errorf("%s: code %d", path, w.Code)
		}
		for _, want := range []string{"<h1>Cluster cell did not answer the console&#39;s read</h1>", "etcdserver: request timed out", "HTTP 502"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %s:\n%s", path, want, body)
			}
		}
	}
}

func TestNamespaceStatusWithOnlyLocalListPermission(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		if procedureReads(w, r) {
			return
		}
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer local-operator" {
			t.Errorf("unexpected request or credential for %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/apis/backup.yoink-backup.org/v1alpha2/namespaces/payments/datasets":
			list(w, "DataSet", dataset, "")
		case "/apis/backup.yoink-backup.org/v1alpha2/namespaces/payments/restores":
			list(w, "Restore", restore, "")
		case "/apis/backup.yoink-backup.org/v1alpha2/datasets":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`)
		default:
			t.Errorf("unexpected lookup %s", r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	})
	for _, tc := range []struct {
		path, body, want string
		code             int
	}{
		{"/", "", "Open namespace", 403},
		{"/?namespace=payments", "", "payments", 200},
		{"/api/v1/status?namespace=payments", "", `"namespace":"payments"`, 200},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"backup_status","arguments":{"namespace":"payments"}}}`, "structuredContent", 200},
		{"/?namespace=payments&namespace=other", "", "Bad Request", 400},
		{"/?namespace=..%2F", "", "Bad Request", 400},
		{"/?namespace=", "", "Open namespace", 403}, // the scope form's "All namespaces": every namespace
		{"/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"backup_status","arguments":{"namespace":null}}}`, "-32602", 200},
	} {
		method := http.MethodGet
		if tc.body != "" {
			method = http.MethodPost
		}
		req := httptest.NewRequest(method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer local-operator")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), "never-return-this") {
			t.Errorf("%s: got %d, expected %d and %q", tc.path, w.Code, tc.code, tc.want)
		}
	}
}

// firstEvent opens a page's live stream and returns its first event after "ready", or the error status that refused it.
func firstEvent(t *testing.T, h http.Handler, path, token string) (int, string) {
	t.Helper()
	server := httptest.NewServer(h)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w, err := server.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Body.Close()
	if w.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(w.Body)
		return w.StatusCode, string(body)
	}
	if w.Header.Get("Content-Type") != "text/event-stream" || w.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("stream headers %v", w.Header)
	}
	lines := bufio.NewScanner(w.Body)
	var event strings.Builder
	for lines.Scan() {
		line := lines.Text()
		if line == "" && event.Len() > 0 {
			if strings.HasPrefix(event.String(), "event: ready\n") {
				event.Reset() // the stream follows everything: not the event asked for
				continue
			}
			return w.StatusCode, event.String()
		}
		if line != "" && !strings.HasPrefix(line, ":") {
			event.WriteString(line + "\n")
		}
	}
	t.Fatal("the stream ended without an event")
	return 0, ""
}

func TestALiveStreamWatchesOnlyTheCallersNamespaceFromThePagesCursors(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer operator" || r.Method != "GET" {
			t.Error("the stream used the wrong caller or operation")
		}
		groups := "/apis/" + api.Group + "/"
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case groups + api.Version + "/namespaces/payments/datasets":
			if r.URL.Query().Get("watch") != "true" || r.URL.Query().Get("resourceVersion") != "41" {
				t.Error("wrong DataSet cursor")
			}
		case groups + api.Version + "/namespaces/payments/restores":
			if r.URL.Query().Get("watch") != "true" || r.URL.Query().Get("resourceVersion") != "62" {
				t.Error("wrong Restore cursor")
			}
			fmt.Fprintln(w, `{"type":"MODIFIED","object":{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Restore","metadata":{"name":"private-name","resourceVersion":"63"}}}`)
		case "/apis/batch/v1/namespaces/payments/jobs":
			// the steps' Jobs, the workers' and the coordinator's, each by its label
			if selector := r.URL.Query().Get("labelSelector"); selector != "yoink-backup.org/managed=true" && selector != "yoink-backup.org/run" {
				t.Errorf("Jobs watched with %q", selector)
			}
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
			return
		case groups + api.Version + "/namespaces/payments/backups":
			// a caller who may not read Backups: they are not followed
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
			return
		default:
			t.Errorf("unexpected watch path %s", r.URL.Path)
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	code, event := firstEvent(t, h, "/events?namespace=payments&since=cell.datasets.41&since=cell.restores.62", "operator")
	if code != http.StatusOK || event != "event: change\ndata: cell\n" {
		t.Fatalf("got %d %q", code, event)
	}
}

func TestALiveStreamRefusesWhatItCannotFollow(t *testing.T) {
	const path = "/events?namespace=payments&since=cell.datasets.41&since=cell.restores.62"
	for _, tc := range []struct {
		name, path, token, reason string
		upstream, want            int
		event                     string
	}{
		{"missing token", path, "", "", 0, 401, ""},
		{"invalid namespace", path + "&namespace=other", "viewer", "", 0, 400, ""},
		{"a resource it does not follow", path + "&since=cell.jobs.4", "viewer", "", 0, 400, ""},
		{"a cluster the console does not have", path + "&cluster=other", "viewer", "", 0, 400, ""},
		{"expired cursor", path, "viewer", "Expired", 410, 200, "event: change\ndata: cell\n"},
		{"expired token", path, "viewer", "Unauthorized", 401, 200, "event: access\ndata: cell\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := handler(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.upstream == 0 {
					t.Error("invalid request reached Kubernetes")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.upstream)
				fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"private-message","reason":%q,"code":%d}`, tc.reason, tc.upstream)
			})
			code, event := firstEvent(t, h, tc.path, tc.token)
			if code != tc.want || strings.Contains(event, "private-message") || (tc.event != "" && event != tc.event) {
				t.Fatalf("got %d %q, want %d %q", code, event, tc.want, tc.event)
			}
		})
	}
}

func TestLiveBoardLinksEachActiveOperationToItsRecord(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/backups"):
			list(w, "Backup", `{"metadata":{"namespace":"payments","name":"orders-backup","creationTimestamp":"2026-11-25T05:00:00Z"},"spec":{"dataSetRef":{"name":"orders"},"trigger":"schedule"},"status":{"phase":"Running"}}`, "")
		case procedureReads(w, r):
		case strings.HasSuffix(r.URL.Path, "/datasets"):
			list(w, "DataSet", dataset, "")
		case strings.HasSuffix(r.URL.Path, "/restores"):
			items := strings.ReplaceAll(restore, `"Succeeded"`, `"Running"`)
			items = strings.Replace(items, `"phase":"Running"`, `"phase":"Restoring"`, 1)
			items = strings.Replace(items, `"steps":[`, `"steps":[{"name":"prepare","state":"Succeeded"},`, 1)
			list(w, "Restore", items, "")
		default:
			t.Errorf("unexpected upstream lookup %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	// the cards open their runs
	w := request(h, "GET", "/?namespace=payments", "operator")
	for _, want := range []string{
		`data-active="2"`, `Step · restore`, `1 of 2 reported steps complete`,
		`href="/clusters/cell/namespaces/payments/runs/orders-backup"`,
		`href="/clusters/cell/namespaces/payments/runs/restore-orders"`,
	} {
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("live board missing %q, HTTP %d", want, w.Code)
		}
	}
	sets := request(h, "GET", "/datasets?namespace=payments", "operator").Body.String()
	for _, want := range []string{`id="dataset-payments/orders"`, `data-progress="Backup"`} {
		if !strings.Contains(sets, want) {
			t.Errorf("data sets missing %q", want)
		}
	}
}

// restoreRun is an API server holding one Restore of namespace shop and nothing else: no data set, no Backup.
func restoreRun(t *testing.T, item string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/datasets"):
			list(w, "DataSet", "", "")
		case strings.HasSuffix(r.URL.Path, "/backups"):
			list(w, "Backup", "", "")
		case strings.HasSuffix(r.URL.Path, "/restores"):
			list(w, "Restore", item, "")
		case strings.Contains(r.URL.Path, "/namespaces/shop/restores/"):
			object(w, "Restore", item)
		case strings.Contains(r.URL.Path, "/namespaces/shop/backups/"), strings.Contains(r.URL.Path, "/namespaces/shop/datasets/"):
			notFound(w)
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			notFound(w)
		}
	}
}

func TestProcedureRestoreShowsItsRequestedPointAndDataSet(t *testing.T) {
	const frozen = `{"metadata":{"namespace":"shop","name":"rehearsal"},"spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sealed-id"},"mode":"drill"},"status":{"phase":"Restoring","steps":[{"name":"native-replay","state":"Running"}]}}`
	h := handler(t, restoreRun(t, frozen))
	for _, path := range []string{"/api/v1/status?namespace=shop", "/clusters/cell/namespaces/shop/runs/rehearsal"} {
		w := request(h, "GET", path, "viewer")
		for _, v := range []string{"orders", "sealed-id", "native-replay"} {
			if w.Code != 200 || !strings.Contains(w.Body.String(), v) {
				t.Errorf("%s missing %q (HTTP %d)", path, v, w.Code)
			}
		}
	}
}

func TestAFailedRestoreShowsWhyItFailed(t *testing.T) {
	const failed = `{"metadata":{"namespace":"shop","name":"orders-test-latest"},"spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sealed-id"},"mode":"drill"},
	"status":{"phase":"Failed","conditions":[{"type":"Succeeded","status":"False","reason":"Failed","message":"target: exceeded quota: product, limited: limits.cpu=5","lastTransitionTime":"2026-11-28T00:03:30Z"}],
	"steps":[{"name":"target","state":"Failed","message":"exceeded quota: product, limited: limits.cpu=5"},{"name":"restore-1","state":"Failed","message":"stopped: the restore failed"}]}}`
	h := handler(t, restoreRun(t, failed))
	page := request(h, "GET", "/clusters/cell/namespaces/shop/runs/orders-test-latest", "viewer").Body.String()
	for _, want := range []string{"The platform gave no classification", "target: exceeded quota: product, limited: limits.cpu=5", "exceeded quota: product, limited: limits.cpu=5</pre>", "stopped: the restore failed"} {
		if !strings.Contains(page, want) {
			t.Errorf("the restore's page lacks %q", want)
		}
	}
}

func TestProcedureRequestUsesOnlyTheCallerAndCreatesNoWorker(t *testing.T) {
	const origin = "https://backup.example"
	calls, dryRuns, savedPins := 0, 0, 0
	h := handlerWithJobs(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/apis/"+api.Group+"/v1alpha2/namespaces/shop/restores" || r.Header.Get("Authorization") != "Bearer operator" {
			t.Errorf("unexpected upstream %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(body), `"dataSetRef":{"name":"orders.db"}`) || !strings.Contains(string(body), `"recoveryPointRef":{"id":"exact-id"}`) {
			t.Errorf("wrong request %s", body)
		}
		var object map[string]any
		if err := json.Unmarshal(body, &object); err != nil {
			t.Fatal(err)
		}
		spec := object["spec"].(map[string]any)
		binding := map[string]any{"dataSetUID": "source-id", "dataSetGeneration": float64(3), "subjectUID": "db-id", "cluster": "test", "requestedBy": "operator",
			"store": map[string]any{"apiVersion": "postgresql.example/v1", "kind": "Database", "name": "orders"}}
		if r.URL.Query().Get("dryRun") == "All" {
			dryRuns++
			spec["authorization"] = binding
		} else if auth, ok := spec["authorization"]; ok {
			savedPins++
			if !reflect.DeepEqual(auth, binding) {
				t.Errorf("wrong authorization: %v", auth)
			}
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(object)
	}, true, origin)
	for _, tc := range []struct {
		path, media, payload string
		status               int
	}{
		{"/api/v1/jobs", "application/json", `{"namespace":"shop","dataSet":"orders.db","kind":"request-point-drill","requestName":"my-drill","point":"exact-id"}`, 201},
		{"/mcp", "application/json", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"request_point_beside","arguments":{"namespace":"shop","dataSet":"orders.db","requestName":"my-copy","point":"exact-id","reason":"a deleted row"}}}`, 200},
		{"/jobs?namespace=shop", "application/x-www-form-urlencoded", "namespace=shop&dataSet=orders.db&kind=request-point-drill&requestName=my-drill&point=exact-id&sourceUID=source-id&sourceGeneration=3", 303},
		{"/jobs?namespace=shop", "application/x-www-form-urlencoded", "namespace=shop&dataSet=orders.db&kind=request-point-drill&requestName=my-drill&point=exact-id&sourceUID=deleted&sourceGeneration=3", 409},
		{"/jobs?namespace=shop", "application/x-www-form-urlencoded", "namespace=shop&dataSet=orders.db&kind=request-point-drill&requestName=my-drill&point=exact-id&sourceUID=source-id&sourceGeneration=2", 409},
		{"/jobs?namespace=shop", "application/x-www-form-urlencoded", "namespace=shop&dataSet=orders.db&kind=request-point-drill&requestName=my-drill&point=exact-id", 400},
	} {
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.payload))
		req.Header.Set("Authorization", "Bearer operator")
		req.Header.Set("Content-Type", tc.media)
		if tc.media == "application/x-www-form-urlencoded" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.status || strings.Contains(w.Body.String(), `"workerStarted":true`) || strings.Contains(w.Body.String(), `"isError":true`) {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body)
		}
		if tc.status == 303 && w.Header().Get("Location") != "/clusters/cell/namespaces/shop/runs/my-drill" {
			t.Errorf("wrong bookmarked restore: %s", w.Header().Get("Location"))
		}
	}
	if calls != 6 || dryRuns != 3 || savedPins != 1 {
		t.Errorf("calls=%d dryRuns=%d savedPins=%d", calls, dryRuns, savedPins)
	}
}

func TestASingleConsolesOldRestoresLinkNamesItsCluster(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected upstream request %s", r.URL.Path) })
	if w := request(h, "GET", "/restores?namespace=shop", "viewer"); w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != "/runs?cluster=cell&namespace=shop" {
		t.Errorf("%d to %q", w.Code, w.Header().Get("Location"))
	}
}

func TestAFailedReadIsNoMissingRun(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		if procedureReads(w, r) {
			return
		}
		if strings.HasSuffix(r.URL.Path, "/restores/orders-1") {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		notFound(w)
	})
	if w := request(h, "GET", "/clusters/cell/namespaces/shop/runs/orders-1", "viewer"); w.Code == http.StatusNotFound {
		t.Error("an unavailable API showed the run as gone")
	}
}

func TestARunThePersonMayNotReadIsNoMissingRun(t *testing.T) {
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/backups/"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
		case strings.HasSuffix(r.URL.Path, "/datasets"):
			list(w, "DataSet", "", "")
		default:
			notFound(w)
		}
	})
	if w := request(h, "GET", "/clusters/cell/namespaces/shop/runs/orders-1", "viewer"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "You may not read this run") {
		t.Errorf("a run behind a refused read: %d", w.Code)
	}
}

func TestMCPStartsABackupOfAProcedureDataSetAndStopsARunAsTheCaller(t *testing.T) {
	bound := "/apis/" + api.Group + "/" + api.Version + "/namespaces/payments"
	var created, patched string
	h := handlerWithJobs(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer staff-operator" {
			t.Error("a Kubernetes request lacked the caller's credential")
		}
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(r.URL.Path, "/validatingadmissionpolicybindings/"):
			fmt.Fprintf(w, `{"apiVersion":"admissionregistration.k8s.io/v1","kind":"ValidatingAdmissionPolicyBinding","spec":{"policyName":%q,"validationActions":["Deny"]}}`, filepath.Base(r.URL.Path))
		case r.URL.Path == bound+"/datasets/orders":
			fmt.Fprint(w, `{"apiVersion":"`+api.Group+`/v1alpha2","kind":"DataSet","metadata":{"namespace":"payments","name":"orders"},"spec":{"procedureRef":{"kind":"ClusterBackupProcedure","name":"postgres"}}}`)
		case r.URL.Path == bound+"/backups" && r.Method == http.MethodPost:
			created = string(body)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"apiVersion":"`+api.Group+`/v1alpha2","kind":"Backup","metadata":{"namespace":"payments","name":"orders-r1"}}`)
		case r.URL.Path == bound+"/backups/orders-r1" && r.Method == http.MethodPatch:
			patched = string(body)
			fmt.Fprint(w, `{"apiVersion":"`+api.Group+`/v1alpha2","kind":"Backup","metadata":{"namespace":"payments","name":"orders-r1"}}`)
		default:
			t.Errorf("unexpected Kubernetes request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, true, "")
	call := func(tool, arguments string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, arguments)))
		r.Header.Set("Authorization", "Bearer staff-operator")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"isError":true`) || strings.Contains(w.Body.String(), `"error"`) {
			t.Fatalf("%s: got %d %s", tool, w.Code, w.Body)
		}
		return w.Body.String()
	}
	if out := call("start_backup", `{"namespace":"payments","dataSet":"orders","reason":"before the upgrade"}`); !strings.Contains(out, "orders-r1") {
		t.Fatalf("the backup's name: %s", out)
	}
	if !strings.Contains(created, `"trigger":"request"`) || !strings.Contains(created, `"reason":"before the upgrade"`) {
		t.Fatalf("a requested Backup with the reason: %s", created)
	}
	if out := call("stop_run", `{"namespace":"payments","run":"orders-r1","reason":"wrong data set"}`); !strings.Contains(out, "orders-r1") {
		t.Fatalf("the stopped run: %s", out)
	}
	if patched != `{"spec":{"stop":{"reason":"wrong data set"}}}` {
		t.Fatalf("the stop names the reason and leaves the requester to admission: %s", patched)
	}
}

// procedureReads answers the reads every page of a data set makes beside its DataSets and Restores, for tests that serve
// none: no Backups, and no tier the caller may read.
func procedureReads(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/backups") && r.URL.Query().Get("watch") == "":
		list(w, "Backup", "", "")
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/backuptiers/"):
		notFound(w)
	default:
		return false
	}
	return true
}
