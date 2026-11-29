package offline_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestSignedRecoveryInventoryChecksTrustBeforeReadingSites(t *testing.T) {
	f := setup(t)
	var primaryLost atomic.Bool
	var visited []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visited = append(visited, r.URL.Path)
		if primaryLost.Load() && strings.HasPrefix(r.URL.Path, "/repo-region-a/") {
			http.Error(w, "site unavailable", http.StatusServiceUnavailable)
			return
		}
		f.srv.Server.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	var out, errs bytes.Buffer
	reads := 0
	env := &offline.Env{Now: f.env.Now, Out: &out, Err: &errs, Secret: f.env.Secret, Getenv: func(key string) string {
		reads++
		return map[string]string{"YOINK_STORE_RECOVERY_ACCESS_KEY": "restore", "YOINK_STORE_RECOVERY_SECRET_KEY": "one-day"}[key]
	}, Client: func(region string, endpoint func(string) string, c store.Credentials) *s3.Client {
		client := f.srv.Client(region, c.AccessKey)
		client.Endpoint = endpoint
		client.Creds = c
		client.HTTP = server.Client()
		return client
	}}
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "root.pem")
	inventory := filepath.Join(dir, "inventory.json")
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	profile := func(bucket string) map[string]any {
		return map[string]any{"version": 1, "endpoint": server.URL, "region": strings.TrimPrefix(bucket, "repo-"), "bucket": bucket, "addressing": "path", "credentialProfile": "RECOVERY"}
	}
	sites := []map[string]any{{"id": "local", "state": "active", "store": profile("repo-region-a")}, {"id": "former", "state": "retired", "store": profile("repo-region-b")}}
	payload := map[string]any{"version": 1, "issuedAt": "2026-01-01T00:00:00Z", "sites": sites}
	const purpose = "application/vnd.yoink.recovery-inventory.v1+json"
	write := func(path, typ string, payload map[string]any, badSig bool) {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		message := fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(typ), typ, len(b))
		message = append(message, b...)
		sig := ed25519.Sign(priv, message)
		if badSig {
			sig[0] ^= 1
		}
		envelope := map[string]any{"payloadType": typ, "payload": base64.StdEncoding.EncodeToString(b), "signatures": []map[string]string{{"sig": base64.StdEncoding.EncodeToString(sig)}}}
		raw, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(want int, extra ...string) {
		t.Helper()
		out.Reset()
		errs.Reset()
		args := append([]string{"status", "--inventory", inventory, "--inventory-key", keyFile}, extra...)
		if got := offline.Main(t.Context(), withStores(args), env); got != want {
			t.Fatalf("got %d want %d: %s", got, want, errs.String())
		}
	}
	digest := func(value any) string {
		t.Helper()
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("sha256:%x", sha256.Sum256(b))
	}
	expectedInventory := digest(payload)
	stale := map[string]any{"version": 1, "issuedAt": "2025-01-01T00:00:00Z", "sites": sites[:1]}
	write(inventory, purpose, stale, false)
	run(2, "--inventory-digest", expectedInventory)
	if !strings.Contains(errs.String(), "differs from the independently pinned payload") {
		t.Fatal(errs.String())
	}
	run(2, "--inventory-digest", "")
	run(2, "--inventory-digest", expectedInventory, "--inventory-digest", digest(stale))
	run(2, "--inventory", inventory)
	if reads != 0 || len(visited) != 0 {
		t.Fatal("consulted credentials or a store before inventory checks")
	}
	write(inventory, purpose, payload, false)
	run(0, "--inventory-digest", expectedInventory)
	if !strings.Contains(errs.String(), expectedInventory) {
		t.Fatal("inventory digest not reported")
	}
	if !slices.Contains(visited, "/repo-region-a/") || !slices.Contains(visited, "/repo-region-b/") {
		t.Fatalf("active and former stores not visited: %v", visited)
	}
	if !strings.Contains(errs.String(), "2026-01-01") {
		t.Fatal("inventory issuance time not reported")
	}
	primaryLost.Store(true)
	dest := t.TempDir()
	restoreArgs := []string{"restore", "web-app/web-app-postgresql", "--inventory", inventory, "--inventory-key", keyFile, "--inventory-digest", expectedInventory, "--to", dest, "--cluster", ds.Cluster, "--run", "20261123t040000z"}
	if code := offline.Main(t.Context(), withStores(restoreArgs), env); code != 0 {
		t.Fatalf("restore exit %d: %s", code, errs.String())
	}
	b, err := os.ReadFile(filepath.Join(dest, "steel-web-app-web-app-postgresql-20261123t040000z.tar"))
	if err != nil || !bytes.Equal(b, f.plain) {
		t.Fatalf("wrong point from retired site: %v", err)
	}
	// A site qualification must read every byte from the nominated repository, even when a peer is healthy.
	manifestKey, _ := ds.ObjectKey("20261123t040000z", repository.ManifestName)
	manifest := f.srv.Object("repo-region-b", manifestKey).Body
	point := filepath.Join(dir, "point.json")
	exact := map[string]any{"version": 1, "dataSet": ds, "run": "20261123t040000z", "manifestSize": len(manifest), "manifestSHA256": store.Checksum(manifest)}
	write(point, "application/vnd.yoink.repository-point.v1+json", exact, false)
	// Derive the test targets from frozen expected placement while the primary is already gone.
	frozen, signedHistory := filepath.Join(dir, "history.json"), filepath.Join(dir, "history.receipt")
	cutoff := "2026-11-24T04:00:00Z"
	start := "2026-11-23T04:00:00Z"
	oldCopy := func(site, class string) map[string]string {
		return map[string]string{
			"site": site, "class": class, "from": start, "until": "2026-12-01T00:00:00Z",
		}
	}
	history := []map[string]any{{"id": digest(exact), "sourceTime": start, "copies": []map[string]string{
		oldCopy("local", "online"), oldCopy("former", "online"), oldCopy("archive", "cold"),
	}}}
	rawHistory, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(frozen, rawHistory, 0600); err != nil {
		t.Fatal(err)
	}
	checkpoint := map[string]any{"version": 1, "dataSet": ds, "dataSetUID": "fixture-uid", "cutoff": cutoff, "windowStart": start, "maxCaptureGap": "24h", "restoreBudget": "1h", "historySize": len(rawHistory), "historySHA256": digest(history)}
	write(signedHistory, "application/vnd.yoink.drill-history.v1+json", checkpoint, false)
	planArgs := []string{"plan-drill", ds.String(), "--dataset-uid", "fixture-uid", "--cluster", ds.Cluster, "--cutoff", cutoff, "--history", frozen, "--receipt", signedHistory, "--history-key", keyFile, "--select", "latest", "--select", "oldest"}
	beforeVisits, beforeLookups := len(visited), reads
	out.Reset()
	if code := offline.Main(t.Context(), withStores(planArgs), env); code != 0 {
		t.Fatalf("drill plan: %d %s", code, errs.String())
	}
	var planned struct {
		Targets []struct {
			PointID, Site string
			Selectors     []string
		}
	}
	if err := json.Unmarshal(out.Bytes(), &planned); err != nil || len(planned.Targets) != 2 || planned.Targets[0].Site != "former" || planned.Targets[1].Site != "local" {
		t.Fatalf("bad plan: %s %v", out.String(), err)
	}
	for _, p := range planned.Targets {
		if p.PointID != digest(exact) || !slices.Equal(p.Selectors, []string{"latest", "oldest"}) {
			t.Fatalf("unpinned selection: %+v", p)
		}
	}
	if err := os.WriteFile(frozen, bytes.Replace(rawHistory, []byte("former"), []byte("forger"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if code := offline.Main(t.Context(), withStores(planArgs), env); code == 0 {
		t.Fatal("accepted altered history")
	}
	if err := os.WriteFile(frozen, rawHistory, 0600); err != nil {
		t.Fatal(err)
	}
	if code := offline.Main(t.Context(), withStores(append(slices.Clone(planArgs), "--cutoff", "2026-11-25T04:00:00Z")), env); code == 0 {
		t.Fatal("reused stale cutoff")
	}
	if beforeVisits != len(visited) || beforeLookups != reads {
		t.Fatal("point selection contacted a store")
	}
	for _, bucket := range f.srv.Buckets {
		bucket.Policy["restore"] = append(bucket.Policy["restore"], s3test.ListVersions, s3test.GetVersion)
	}
	for _, tc := range []struct {
		site, bucket string
		success      bool
	}{{"former", "repo-region-b", true}, {"local", "repo-region-a", false}, {"absent", "", false}} {
		visited = nil
		before := reads
		location := t.TempDir()
		args := []string{"restore", ds.String(), "--inventory", inventory, "--inventory-key", keyFile, "--point", point, "--point-key", keyFile, "--to", location, "--data-site", tc.site, "--selection-digest", planned.Targets[0].PointID}
		code := offline.Main(t.Context(), withStores(args), env)
		if (code == 0) != tc.success || (tc.bucket != "" && (len(visited) == 0 || reads-before != 2)) || (tc.bucket == "" && reads != before) {
			t.Fatalf("site %s: exit %d, visited %v: %s", tc.site, code, visited, errs.String())
		}
		for _, path := range visited {
			if tc.bucket == "" || !strings.HasPrefix(path, "/"+tc.bucket+"/") {
				t.Fatalf("site %s also contacted %s", tc.site, path)
			}
		}
		if tc.success {
			data, err := os.ReadFile(filepath.Join(location, "steel-web-app-web-app-postgresql-20261123t040000z.tar"))
			if err != nil || !bytes.Equal(data, f.plain) {
				t.Fatalf("site %s: recovered bytes differ: %v", tc.site, err)
			}
		}
	}
	cut := []byte("application-consistent test boundary")
	receipt := filepath.Join(dir, "cut")
	if err := os.WriteFile(receipt, cut, 0600); err != nil {
		t.Fatal(err)
	}
	setFile := filepath.Join(dir, "set.json")
	set := map[string]any{"version": 1, "id": "test-cut", "evidenceSHA256": fmt.Sprintf("sha256:%x", sha256.Sum256(cut)), "members": []map[string]any{exact}}
	write(setFile, "application/vnd.yoink.repository-point-set.v1+json", set, false)
	for _, site := range []string{"local", "former"} {
		output := t.TempDir()
		args := []string{"restore-set", "--set", setFile, "--set-id", "test-cut", "--set-key", keyFile, "--evidence", receipt,
			"--member", ds.Cluster + "/" + ds.String(), "--inventory", inventory, "--inventory-key", keyFile, "--data-site", site, "--to", output, "--selection-digest", digest(set)}
		code := offline.Main(t.Context(), withStores(args), env)
		entries, err := os.ReadDir(output)
		if err != nil || (code == 0) != (site == "former") || (len(entries) > 0) != (code == 0) {
			t.Fatalf("set at %s: exit %d, files %v, error %v", site, code, entries, err)
		}
	}
	// A person's pinned restore may use any surviving repository, including a retired one.
	for _, cmd := range []string{"restore", "restore-set"} {
		parent := t.TempDir()
		args := []string{cmd}
		if cmd == "restore" {
			args = append(args, ds.String(), "--point", point, "--point-key", keyFile, "--point-id", digest(exact))
		} else {
			args = append(args, "--set", setFile, "--set-id", "test-cut", "--set-key", keyFile, "--evidence", receipt, "--member", ds.Cluster+"/"+ds.String(), "--point-id", digest(set))
		}
		args = append(args, "--inventory", inventory, "--inventory-key", keyFile, "--to", parent)
		if code := offline.Main(t.Context(), withStores(args), env); code != 0 {
			t.Fatalf("%s lost the selected point across sites: %s", cmd, errs.String())
		}
		found := false
		if err := filepath.WalkDir(parent, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			b, err := os.ReadFile(path)
			if bytes.Equal(b, f.plain) {
				found = true
			}
			return err
		}); err != nil || !found {
			t.Fatalf("restored source bytes absent: %v", err)
		}
	}
	// Use the Kubernetes record directly, even when the primary site is unavailable.
	requestFile := filepath.Join(dir, "restore.json")
	for _, cmd := range []string{"restore", "restore-set"} {
		id := digest(exact)
		args := []string{"restore", "--point", point, "--point-key", keyFile}
		if cmd == "restore-set" {
			id = digest(set)
			args = []string{cmd, "--set", setFile, "--set-id", "test-cut", "--set-key", keyFile, "--evidence", receipt, "--member", ds.Cluster + "/" + ds.String()}
		}
		history[0]["id"] = id
		historyBytes, err := json.Marshal(history)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(frozen, historyBytes, 0600); err != nil {
			t.Fatal(err)
		}
		checkpoint["historySHA256"] = digest(history)
		checkpoint["historySize"] = len(historyBytes)
		write(signedHistory, "application/vnd.yoink.drill-history.v1+json", checkpoint, false)
		auth := map[string]any{"cluster": ds.Cluster, "dataSetUID": "fixture-uid", "dataSetGeneration": 1, "subjectUID": "subject", "requestedBy": "operator"}
		pointRef := map[string]string{"id": id}
		spec := map[string]any{"mode": "drill", "dataSetRef": map[string]string{"name": ds.Name}, "recoveryPointRef": pointRef, "authorization": auth}
		req := map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": "Restore", "metadata": map[string]string{"name": "requested", "namespace": ds.Namespace, "uid": "restore-uid"}, "spec": spec, "status": map[string]string{"phase": "Pending"}}
		saveRequest := func() {
			t.Helper()
			b, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(requestFile, b, 0600); err != nil {
				t.Fatal(err)
			}
		}
		args = append(args, "--inventory", inventory, "--inventory-key", keyFile, "--restore-request", requestFile, "--history", frozen, "--receipt", signedHistory, "--history-key", keyFile)
		verify := func(want bool, extra ...string) {
			t.Helper()
			parent := t.TempDir()
			visits, lookups := len(visited), reads
			saveRequest()
			a := append(slices.Clone(args), "--to", parent)
			code := offline.Main(t.Context(), withStores(append(a, extra...)), env)
			files, err := os.ReadDir(parent)
			if err != nil || (code == 0) != want || (len(files) > 0) != want || (!want && (len(visited) != visits || reads != lookups)) {
				t.Fatalf("%s request: success=%v exit=%d files=%v err=%v: %s", cmd, want, code, files, err, errs.String())
			}
		}
		verify(true)
		auth["dataSetUID"] = "recreated"
		verify(false)
		auth["dataSetUID"] = "fixture-uid"
		auth["cluster"] = "another"
		verify(false)
		auth["cluster"] = ds.Cluster
		pointRef["id"] = "sha256:" + strings.Repeat("e", 64)
		verify(false)
		pointRef["id"] = id
		verify(false, "--point-id", id)
		req["apiVersion"] = "backup.yoink-backup.org/v1alpha2"
		verify(true)
		delete(spec, "authorization")
		verify(false)
	}
	visits, lookups := len(visited), reads
	for _, extra := range [][]string{
		{"--data-site", "former"},
		{"--point-id", digest(exact)},
		{"--point", point, "--point-key", keyFile, "--point-id", digest(set)},
		{"--point", point, "--point-key", keyFile, "--point-id", digest(exact), "--selection-digest", digest(exact), "--data-site", "former"},
		{"--point", point, "--point-key", keyFile, "--point-id="},
		{"--point", point, "--point-key", keyFile, "--data-site", "former", "--selection-digest", digest(set)},
		{"--point", point, "--point-key", keyFile, "--selection-digest", digest(exact)},
		{"--point", point, "--point-key", keyFile, "--data-site", "former", "--selection-digest="},
		{"--point", point, "--point-key", keyFile, "--data-site="},
		{"--point", point, "--point-key", keyFile, "--data-site", "former", "--data-site", "local"},
	} {
		if code := offline.Main(t.Context(), withStores(append(append([]string(nil), restoreArgs...), extra...)), env); code == 0 {
			t.Fatalf("accepted invalid qualification %v", extra)
		}
	}
	write(inventory, purpose, payload, true)
	run(2)
	write(inventory, "application/vnd.yoink.recovery-asset.v1+json", payload, false)
	run(2)
	write(inventory, purpose, payload, false)
	run(2, "--bucket", "new/unsigned")
	sites[1]["id"] = "local"
	write(inventory, purpose, payload, false)
	run(2)
	if len(visited) != visits || reads != lookups {
		t.Fatal("invalid inventory accessed credentials or a site")
	}
}
