package web_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/web"
)

// preserveAPI is one cluster's API as a preservation through the console uses it; it records each write with the
// credential it came with.
type preserveAPI struct {
	mu     sync.Mutex
	writes []string
}

func (a *preserveAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	platform := "/apis/" + api.Group + "/" + api.Version
	set := `{"metadata":{"namespace":"payments","name":"orders","uid":"set-1","generation":1},"spec":{"procedureRef":{"kind":"ClusterBackupProcedure","name":"postgres"}},"status":{"enrollment":{"decision":"Enrolled","tier":"t2"}}}`
	point := `{"apiVersion":"archive.yoink-backup.org/v1alpha1","kind":"RecoveryPoint","metadata":{"namespace":"payments","name":"orders.20261127t120000z"},"spec":{"dataSet":{"name":"orders","exists":true},"id":"sha256:` + strings.Repeat("5", 64) + `","run":"20261127t120000z","tier":"t2","finished":"2026-11-27T12:05:00Z","size":1024}}`
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews"):
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`)
	case r.Method == http.MethodPost && r.URL.Path == platform+"/namespaces/payments/preservations":
		a.writes = append(a.writes, "preservation as "+r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusCreated)
		_, _ = io.Copy(w, r.Body)
	case r.Method != http.MethodGet:
		a.writes = append(a.writes, r.Method+" "+r.URL.Path)
		notFound(w)
	case r.URL.Path == platform+"/datasets" || r.URL.Path == platform+"/namespaces/payments/datasets":
		list(w, "DataSet", set, "")
	case r.URL.Path == platform+"/namespaces/payments/datasets/orders":
		object(w, "DataSet", set)
	case strings.HasSuffix(r.URL.Path, "/recoverypoints"):
		list(w, "RecoveryPoint", point, "")
	case r.URL.Path == platform+"/backuptiers":
		list(w, "BackupTier", `{"apiVersion":"`+api.Group+`/v1alpha2","kind":"BackupTier","metadata":{"name":"t2"},"spec":{"planRef":"pair"}}`, "")
	case r.URL.Path == platform+"/backupplans/pair":
		object(w, "BackupPlan", `{"metadata":{"name":"pair"},"spec":{"preservation":[{"name":"long","siteRef":"b","storeClass":"keep"}]}}`)
	case r.URL.Path == platform+"/backupsites/b":
		object(w, "BackupSite", `{"metadata":{"name":"b"},"spec":{"stores":{"keep":"b-keep"}}}`)
	case r.URL.Path == platform+"/backupstores/b-keep":
		object(w, "BackupStore", `{"metadata":{"name":"b-keep"},"spec":{"immutability":{"bucketDefault":{"days":3650}}}}`)
	case strings.HasSuffix(r.URL.Path, "/preservations"), strings.HasSuffix(r.URL.Path, "/restores"), strings.HasSuffix(r.URL.Path, "/backups"):
		list(w, "Preservation", "", "")
	default:
		notFound(w)
	}
}

// A fleet console plans and preserves in the cluster of the path alone, with the caller's token, and its page shows the
// same plan as a form.
func TestAFleetPreservesInItsClusterAsTheCaller(t *testing.T) {
	alpha, bravo := &preserveAPI{}, &preserveAPI{}
	h, err := web.NewFleet([]web.FleetCluster{fleetTarget(t, "alpha", alpha.serve), fleetTarget(t, "bravo", bravo.serve)},
		web.Jobs{Enabled: true, Origin: "https://yoink.example"})
	if err != nil {
		t.Fatal(err)
	}
	args := `"namespace":"payments","dataSet":"orders","point":"sha256:` + strings.Repeat("5", 64) + `"`
	var plan struct {
		Result struct {
			Structured struct {
				Confirmation string `json:"confirmation"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	out := clusterMCP(h, "alpha", toolCall("plan_preserve", "{"+args+"}"), nil).Body.String()
	if err := json.Unmarshal([]byte(out), &plan); err != nil || plan.Result.Structured.Confirmation == "" {
		t.Fatalf("%v %s", err, out)
	}
	confirmed := `{` + args + `,"reason":"incident 7","confirmation":"` + plan.Result.Structured.Confirmation + `"}`
	if out := clusterMCP(h, "bravo", toolCall("preserve", confirmed), nil).Body.String(); !strings.Contains(out, `"isError":true`) || len(bravo.writes) != 0 {
		t.Fatalf("alpha's confirmation in bravo: %s %v", out, bravo.writes)
	}
	if out := clusterMCP(h, "alpha", toolCall("preserve", confirmed), nil).Body.String(); strings.Contains(out, `"isError":true`) || strings.Join(alpha.writes, ",") != "preservation as Bearer operator" {
		t.Fatalf("%s %v", out, alpha.writes)
	}
	page := request(h, "GET", "/clusters/alpha/namespaces/payments/datasets/orders?do=preserve&point="+url.QueryEscape("sha256:"+strings.Repeat("5", 64)), "operator")
	for _, want := range []string{"Preserve a point", `name="confirmation"`, "cannot be undone", `action="/clusters/alpha/jobs?namespace=payments"`} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("%d: the page lacks %s: %s", page.Code, want, page.Body)
		}
	}
}
