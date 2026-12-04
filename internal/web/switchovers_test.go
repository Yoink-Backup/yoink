package web_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

const (
	switchoverRolledBack = `{"metadata":{"name":"20261129t101500z-k3f9"},"spec":{"runID":"20261129t101500z-k3f9","mode":"fresh","plan":"move-to-b",
	"planDigest":"sha256:abc","source":"cell-a","target":"cell","runBy":"oidc:jonas","outcome":"RolledBack",
	"started":"2026-11-29T10:15:00Z","ended":"2026-11-29T10:47:30Z","points":{"shop/orders":"sha256:point-orders"},
	"phases":[{"name":"provision","state":"Succeeded","steps":[{"name":"create-cluster","type":"action","action":"cluster-create","state":"Undone","attempts":1,
		"outputs":{"apiServer":"https://cell.example.com:6443"},"confirmations":[{"point":"before","by":"oidc:jonas","at":"2026-11-29T10:16:00Z"}]}]},
	{"name":"restore","state":"Failed","steps":[{"name":"orders","type":"procedure","state":"Failed","attempts":2,
		"error":"psql: connection refused\nthe target's store is not ready"}]}]}}`
	switchoverRetired = `{"metadata":{"name":"20261130t080000z-p2q7"},"spec":{"runID":"20261130t080000z-p2q7","mode":"adopt","plan":"adopt-a",
	"source":"cell","target":"cell","outcome":"Retired","started":"2026-11-30T08:00:00Z","ended":"2026-11-30T09:00:00Z"}}`
)

// switchoverAPI serves the Switchover records to the viewer only, and refuses every other caller.
func switchoverAPI(t *testing.T) http.HandlerFunc {
	prefix := "/apis/" + api.Group + "/" + api.Version + "/switchovers"
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer viewer" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
			return
		}
		switch r.URL.Path {
		case prefix:
			list(w, "Switchover", switchoverRolledBack+","+switchoverRetired, "")
		case prefix + "/20261129t101500z-k3f9":
			object(w, "Switchover", switchoverRolledBack)
		case "/apis/archive.yoink-backup.org/v1alpha1/namespaces/shop/recoverypoints":
			// the point the rolled-back run took of shop/orders, which the cluster still lists
			list(w, "RecoveryPoint", `{"apiVersion":"archive.yoink-backup.org/v1alpha1","kind":"RecoveryPoint","metadata":{"name":"orders.20261129t100000z","namespace":"shop"},`+
				`"spec":{"dataSet":{"name":"orders"},"id":"sha256:point-orders","run":"20261129t100000z"}}`, "")
		case prefix + "/gone":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404,"details":{"name":"gone","kind":"switchovers"}}`)
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			notFound(w)
		}
	}
}

func TestSwitchoversAreListedNewestFirstWithTheirOutcome(t *testing.T) {
	h := handler(t, switchoverAPI(t))
	w := request(h, "GET", "/switchovers", "viewer")
	page := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("HTTP %d", w.Code)
	}
	retired, rolledBack := strings.Index(page, "20261130t080000z-p2q7"), strings.Index(page, "20261129t101500z-k3f9")
	if retired < 0 || rolledBack < 0 || retired > rolledBack {
		t.Errorf("not newest first: %d, %d", retired, rolledBack)
	}
	for _, want := range []string{
		`href="/clusters/cell/switchovers/20261129t101500z-k3f9"`, `<span class="badge warn">Rolled back</span>`, `<span class="badge ok">Retired</span>`,
		`href="/clusters/cell/switchovers/20261129t101500z-k3f9#step-restore.orders">restore · orders</a>: psql: connection refused…`, "cell-a → cell", "oidc:jonas", "32 min", `data-nav="switchovers" aria-current="page"`, "2 switchovers",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the list lacks %q", want)
		}
	}
}

func TestASwitchoversPageShowsEveryPhaseAndStep(t *testing.T) {
	h := handler(t, switchoverAPI(t))
	w := request(h, "GET", "/clusters/cell/switchovers/20261129t101500z-k3f9", "viewer")
	page := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("HTTP %d", w.Code)
	}
	for _, want := range []string{
		"<h1>20261129t101500z-k3f9</h1>", "move-to-b", "sha256:abc", "shop/orders",
		`<a href="/clusters/cell/namespaces/shop/datasets/orders/points/20261129t100000z" title="sha256:point-orders"><code>sha256:point-orders</code></a>`,
		// the provision phase's only step was undone: the phase did not succeed
		`id="phase-provision">provision <span class="badge off">Undone</span></h3>`,
		`id="step-provision.create-cluster"`, "cluster-create", `<span class="badge off">Undone</span>`, "Undone: the step ran, and the rollback took it back through its action&#39;s undo.", "https://cell.example.com:6443",
		"before the step ran by <strong>oidc:jonas</strong>", `id="step-restore.orders"`, "failed after 2 attempts",
		"psql: connection refused\nthe target&#39;s store is not ready</pre>", `href="#step-restore.orders"`,
		"kubectl --context cell get switchover 20261129t101500z-k3f9 -o yaml", `<a href="/switchovers">Switchovers</a>`, `<a href="/switchovers?cluster=cell">cell</a>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
}

func TestAViewerWhoMayNotReadSwitchoversIsToldSo(t *testing.T) {
	h := handler(t, switchoverAPI(t))
	w := request(h, "GET", "/switchovers", "stranger")
	if page := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(page, "Switchovers need the right to list switchovers ("+api.Group+")") ||
		!strings.Contains(page, "<strong>cell</strong>") || !strings.Contains(page, "0 switchovers shown") || strings.Contains(page, "No switchover has written") {
		t.Errorf("a refused list: HTTP %d\n%s", w.Code, page)
	}
	w = request(h, "GET", "/clusters/cell/switchovers/20261129t101500z-k3f9", "stranger")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "You may not read this switchover") ||
		!strings.Contains(w.Body.String(), "the right to get switchovers") {
		t.Errorf("a refused page: HTTP %d", w.Code)
	}
}

func TestASwitchoverTheClusterDoesNotHoldIsNotFound(t *testing.T) {
	h := handler(t, switchoverAPI(t))
	w := request(h, "GET", "/clusters/cell/switchovers/gone", "viewer")
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "No such switchover") {
		t.Errorf("HTTP %d", w.Code)
	}
	// a cluster without the kind answers NotFound without naming an object
	h = handler(t, func(w http.ResponseWriter, r *http.Request) { notFound(w) })
	for _, path := range []string{"/switchovers", "/clusters/cell/switchovers/any"} {
		if page := request(h, "GET", path, "viewer").Body.String(); !strings.Contains(page, "does not serve the Switchover kind") {
			t.Errorf("%s does not say the kind is missing", path)
		}
	}
	if w := request(h, "GET", "/clusters/cell/switchovers/Not_A_Name", "viewer"); w.Code != http.StatusBadRequest {
		t.Errorf("an invalid name: HTTP %d", w.Code)
	}
}
