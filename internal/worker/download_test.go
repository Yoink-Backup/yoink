package worker_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// downloaders allows a person to download the points of a namespace: name => namespace, as the cluster's
// SubjectAccessReview would answer for the right to get recoverypoints/download.
type downloaders map[string]string

func (d downloaders) MayDownload(_ context.Context, who broker.DownloadUser, namespace, point string) (bool, string, error) {
	if d[who.Name] != namespace {
		return false, "no RBAC rule allows it", nil
	}
	return true, "", nil
}

// audit keeps the downloads the broker records.
type audit struct {
	mu      sync.Mutex
	records []broker.DownloadRecord
}

func (a *audit) RecordDownload(_ context.Context, r broker.DownloadRecord) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.records = append(a.records, r)
	return nil
}

// downloadPlatform seals a point of web-app/orders and lets the archive API's account (backup/yoink-api) ask the
// broker for downloads of it.
func downloadPlatform(t *testing.T) (*platform, repository.Manifest, string, []byte, *audit, *metrics.Registry) {
	t.Helper()
	p, point := sealPlatform(t)
	dump := dumpLike(3, 5<<20)
	if err := os.WriteFile(filepath.Join(point, "database.dump"), dump, 0o600); err != nil {
		t.Fatal(err)
	}
	sealed, m := sealAgain(t, p, point, repository.DefaultCompression)
	p.server.Reviewer = reviewer{"archive": "backup/yoink-api", "web-app-fetch": "web-app/yoink-fetch", "web-app-seal": "web-app/yoink-seal"}
	p.server.Config.Archive = "backup/yoink-api"
	p.server.Downloads = downloaders{"alice": "web-app", "bob": "shop"}
	a := &audit{}
	p.server.Audit = a
	reg := &metrics.Registry{}
	// the broker's families now count into reg; its handler serves them as before
	p.server.Register(reg)
	return p, *m, sealed.Run, dump, a, reg
}

// served says whether the registry serves the series line.
func served(reg *metrics.Registry, line string) bool {
	var out bytes.Buffer
	reg.Write(&out)
	return slices.Contains(strings.Split(out.String(), "\n"), line)
}

func download(t *testing.T, p *platform, token string, in broker.DownloadRequest) (*http.Response, []byte) {
	t.Helper()
	data, _ := json.Marshal(in)
	req, _ := http.NewRequest(http.MethodPost, p.broker.URL+"/v1/download", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.broker.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	return resp, body
}

// A person the cluster allows to download the point gets a range of its file, decrypted by the broker, with the
// file's size and SHA-256; the broker records who downloaded what as an audit record and in its metrics.
func TestAPermittedPersonDownloadsARangeOfAPointsFile(t *testing.T) {
	p, _, run, dump, a, reg := downloadPlatform(t)
	// Reading a known point needs no listing of its parts.
	p.srv.Refuse = func(method, bucket, key string) bool {
		return method == http.MethodGet && bucket == siteABackups && key == ""
	}
	alice := broker.DownloadUser{Name: "alice", UID: "u-1", Groups: []string{"operators"}}
	resp, body := download(t, p, "archive", broker.DownloadRequest{User: alice, Namespace: "web-app", DataSet: "orders", Run: run,
		Path: "/point/database.dump", Offset: 1000, Length: 2 << 20})
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, dump[1000:1000+2<<20]) {
		t.Fatalf("alice's range: %d, %d bytes", resp.StatusCode, len(body))
	}
	if resp.Header.Get(broker.SizeHeader) != strconv.Itoa(len(dump)) || resp.Header.Get(broker.DigestHeader) == "" {
		t.Fatalf("the download names its size and digest: %v", resp.Header)
	}
	resp, body = download(t, p, "archive", broker.DownloadRequest{User: alice, Namespace: "web-app", DataSet: "orders", Run: run, Path: "/point/database.dump"})
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, dump) {
		t.Fatalf("alice's whole file: %d, %d bytes", resp.StatusCode, len(body))
	}
	if len(a.records) != 2 {
		t.Fatalf("the broker recorded %d downloads", len(a.records))
	}
	r := a.records[0]
	if r.User != "alice" || r.Cluster != "steel" || r.Namespace != "web-app" || r.DataSet != "orders" || r.Run != run ||
		r.Path != "/point/database.dump" || r.Offset != 1000 || r.Bytes != 2<<20 || r.Time.IsZero() || r.Err != nil {
		t.Fatalf("the audit record: %+v", r)
	}
	if !served(reg, `yoink_broker_downloads_total{dataSet="orders",namespace="web-app",outcome="served"} 2`) ||
		!served(reg, `yoink_broker_download_bytes_total{dataSet="orders",namespace="web-app"} `+strconv.Itoa(2<<20+len(dump))) {
		t.Fatal("the downloads were not counted")
	}
}

// The whole point downloads as one tar of its files, streamed in ranges like a file.
func TestAPermittedPersonDownloadsTheWholePointAsATar(t *testing.T) {
	p, _, run, dump, a, _ := downloadPlatform(t)
	alice := broker.DownloadUser{Name: "alice"}
	resp, first := download(t, p, "archive", broker.DownloadRequest{User: alice, Namespace: "web-app", DataSet: "orders", Run: run, Length: 3 << 20})
	size, _ := strconv.ParseInt(resp.Header.Get(broker.SizeHeader), 10, 64)
	if resp.StatusCode != http.StatusOK || len(first) != 3<<20 || size <= int64(len(dump)) {
		t.Fatalf("the tar's first range: %d, %d bytes of %d", resp.StatusCode, len(first), size)
	}
	_, rest := download(t, p, "archive", broker.DownloadRequest{User: alice, Namespace: "web-app", DataSet: "orders", Run: run, Offset: 3 << 20})
	files := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(append(first, rest...)))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name], _ = io.ReadAll(tr)
	}
	if !bytes.Equal(files["point/database.dump"], dump) || string(files["point/meta/database.json"]) != `{"serverMajor":"17"}` {
		t.Fatalf("the tar holds %d files", len(files))
	}
	if len(a.records) != 2 || a.records[0].Path != "" || a.records[1].Offset != 3<<20 {
		t.Fatalf("the audit records: %+v", a.records)
	}
}

// The broker decrypts nothing for a person the cluster does not allow, for a person allowed in another namespace
// only, nor for anyone but the archive API's account; each refusal is counted and none is a download.
func TestTheBrokerRefusesADownloadTheClusterDoesNotAllow(t *testing.T) {
	p, _, run, _, a, reg := downloadPlatform(t)
	for _, c := range []struct {
		name, token string
		in          broker.DownloadRequest
		want        int
	}{
		{"a person without the right", "archive", broker.DownloadRequest{User: broker.DownloadUser{Name: "mallory"}}, http.StatusForbidden},
		{"a person with the right in another namespace", "archive", broker.DownloadRequest{User: broker.DownloadUser{Name: "bob"}}, http.StatusForbidden},
		{"a fetch account", "web-app-fetch", broker.DownloadRequest{User: broker.DownloadUser{Name: "alice"}}, http.StatusForbidden},
		{"a seal account", "web-app-seal", broker.DownloadRequest{User: broker.DownloadUser{Name: "alice"}}, http.StatusForbidden},
		{"an unknown token", "nobody", broker.DownloadRequest{User: broker.DownloadUser{Name: "alice"}}, http.StatusUnauthorized},
		{"no person", "archive", broker.DownloadRequest{}, http.StatusBadRequest},
		{"a range longer than a request may read", "archive", broker.DownloadRequest{User: broker.DownloadUser{Name: "alice"}, Length: broker.MaxDownload + 1}, http.StatusBadRequest},
	} {
		in := c.in
		in.Namespace, in.DataSet, in.Run, in.Path = "web-app", "orders", run, "/point/database.dump"
		if resp, body := download(t, p, c.token, in); resp.StatusCode != c.want {
			t.Fatalf("%s: %d %s", c.name, resp.StatusCode, body)
		}
	}
	if len(a.records) != 0 {
		t.Fatalf("refusals were recorded as downloads: %+v", a.records)
	}
	if !served(reg, `yoink_broker_downloads_total{dataSet="orders",namespace="web-app",outcome="refused"} 2`) {
		t.Fatal("the refused downloads were not counted")
	}
	alice := broker.DownloadUser{Name: "alice"}
	for _, c := range []struct {
		name string
		in   broker.DownloadRequest
		want int
	}{
		{"a file the point lacks", broker.DownloadRequest{User: alice, Namespace: "web-app", DataSet: "orders", Run: run, Path: "/point/missing"}, http.StatusNotFound},
		{"a run the data set lacks", broker.DownloadRequest{User: alice, Namespace: "web-app", DataSet: "orders", Run: "20200101t000000z"}, http.StatusNotFound},
		{"no run", broker.DownloadRequest{User: alice, Namespace: "web-app", DataSet: "orders", Run: "latest"}, http.StatusBadRequest},
	} {
		if resp, body := download(t, p, "archive", c.in); resp.StatusCode != c.want {
			t.Fatalf("%s: %d %s", c.name, resp.StatusCode, body)
		}
	}
}

func TestTheBrokerRecordsADownloadWhoseManifestCannotBeRead(t *testing.T) {
	p, _, run, _, a, reg := downloadPlatform(t)
	p.srv.Refuse = func(method, bucket, key string) bool {
		return method == http.MethodGet && bucket == siteABackups && strings.HasSuffix(key, "/"+repository.ManifestName)
	}
	in := broker.DownloadRequest{User: broker.DownloadUser{Name: "alice"}, Namespace: "web-app", DataSet: "orders",
		Run: run, Path: "/point/database.dump", Offset: 123}
	resp, body := download(t, p, "archive", in)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("unreadable manifest: %d %s", resp.StatusCode, body)
	}
	if len(a.records) != 1 {
		t.Fatalf("got %d audit records for an authorized download that failed", len(a.records))
	}
	r := a.records[0]
	if r.User != in.User.Name || r.Namespace != in.Namespace || r.DataSet != in.DataSet || r.Run != run ||
		r.Path != in.Path || r.Offset != in.Offset || r.Bytes != 0 || r.Time.IsZero() || r.Err == nil {
		t.Fatalf("failed download record: %+v", r)
	}
	if r.Err.Error() != strings.TrimSpace(string(body)) {
		t.Fatalf("audit error %q differs from client error %q", r.Err, body)
	}
	if !served(reg, `yoink_broker_downloads_total{dataSet="orders",namespace="web-app",outcome="failed"} 1`) {
		t.Fatal("the failed download was not counted")
	}
}
