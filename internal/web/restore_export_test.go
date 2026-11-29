package web_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

func TestDownloadOnlyOriginalBoundRestoreWithCallerAccess(t *testing.T) {
	const path = "/restore-request.json?namespace=shop&name=orders-drill&uid=original"
	id := "sha256:" + strings.Repeat("e", 64)
	uid, source := "original", "cell"
	binding := true
	var visits int
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		visits++
		if r.Method != "GET" || r.URL.Path != "/apis/"+api.Group+"/v1alpha2/namespaces/shop/restores/orders-drill" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer reader" {
			w.WriteHeader(403)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
			return
		}
		auth := map[string]any{"cluster": source, "dataSetUID": "dataset", "dataSetGeneration": 1, "subjectUID": "subject", "requestedBy": "first", "requesterUID": "original-actor"}
		spec := map[string]any{"mode": "drill", "dataSetRef": map[string]string{"name": "orders"}, "recoveryPointRef": map[string]string{"id": id}}
		if binding {
			spec["authorization"] = auth
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore", "metadata": map[string]any{"namespace": "shop", "name": "orders-drill", "uid": uid, "annotations": map[string]string{"example": "private-note"}}, "spec": spec, "status": map[string]string{"message": "private-message"}})
	})
	if got := request(h, "GET", path, ""); got.Code != 401 || visits != 0 {
		t.Fatal(got.Code, visits)
	}
	if got := request(h, "GET", path+"&name=other", "reader"); got.Code != 400 || visits != 0 {
		t.Fatal(got.Code, visits)
	}
	if got := request(h, "GET", path, "denied"); got.Code != 403 {
		t.Fatal(got.Code)
	}
	got := request(h, "GET", path, "reader")
	if got.Code != 200 || !strings.Contains(got.Header().Get("Content-Disposition"), "attachment") || got.Header().Get("Cache-Control") != "no-store" || !strings.Contains(got.Body.String(), id) || !strings.Contains(got.Body.String(), "original-actor") || strings.Contains(got.Body.String(), "private-") {
		t.Fatalf("bad export: %d %s", got.Code, got.Body.String())
	}
	uid = "replacement"
	if got := request(h, "GET", path, "reader"); got.Code != 409 {
		t.Fatal(got.Code)
	}
	uid = "original"
	source = "elsewhere"
	if got := request(h, "GET", path, "reader"); got.Code != 409 {
		t.Fatal(got.Code)
	}
	source = "cell"
	binding = false
	if got := request(h, "GET", path, "reader"); got.Code != 409 {
		t.Fatal(got.Code)
	}
}
