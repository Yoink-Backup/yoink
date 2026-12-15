package worker_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

const (
	siteABackups = "backup-steel-a-r30"
	siteARecords = "backup-steel-a-r730"
	siteBBackups = "backup-steel-b-r30"
	siteAObjects = "backup-steel-a-r60"
)

// reviewer knows tokens by value: token => namespace/account.
type reviewer map[string]string

func (r reviewer) Review(_ context.Context, token string) (string, string, error) {
	who, ok := r[token]
	if !ok {
		return "", "", errors.New("unknown token")
	}
	ns, sa, _ := strings.Cut(who, "/")
	return ns, sa, nil
}

type platform struct {
	srv     *s3test.Server
	broker  *httptest.Server
	server  *broker.Server
	escrow  *age.X25519Identity
	master  []byte
	grants  []store.Grant
	grantMu sync.Mutex
	calls   map[string]int // the broker's requests by path, under grantMu
	// uploads and uploadMD5s count the objects the workers asked upload grants for, and those of them with an MD5
	uploads, uploadMD5s int
}

func start(t *testing.T) *platform {
	t.Helper()
	p := &platform{escrow: must(age.GenerateX25519Identity())}
	p.srv = s3test.New(map[string]string{"writer": "w", "admin": "a"})
	t.Cleanup(p.srv.Close)
	writer := map[string][]string{"writer": {s3test.Put, s3test.Get, s3test.List}, "admin": {s3test.Get, s3test.List}}
	p.srv.AddBucket(siteABackups, "region-a", 30, writer)
	p.srv.AddBucket(siteARecords, "region-a", 730, map[string][]string{"writer": {s3test.Put}, "admin": {s3test.Get, s3test.List}})
	// the objects repository: the writer reads parts by version, and no key may change a retention
	p.srv.AddBucket(siteAObjects, "region-a", 60, map[string][]string{"writer": {s3test.Put, s3test.Get, s3test.List, s3test.GetVersion}, "admin": {s3test.Get, s3test.List}})
	p.srv.LockHeadersNeedRights = true
	// the second region's repository does not name the broker's identity
	p.srv.AddBucket(siteBBackups, "region-b", 30, map[string][]string{"admin": {s3test.Get, s3test.List}})
	dir := t.TempDir()
	keys := filepath.Join(dir, "writer")
	_ = os.MkdirAll(filepath.Join(keys, "region-a"), 0o700) // the writer key of the broker's region
	_ = os.WriteFile(filepath.Join(keys, "region-a", "access_key"), []byte("writer\n"), 0o600)
	_ = os.WriteFile(filepath.Join(keys, "region-a", "secret_key"), []byte("w\n"), 0o600)
	p.master = make([]byte, 32)
	_, _ = rand.Read(p.master)
	_ = os.WriteFile(filepath.Join(dir, "master"), []byte(base64.RawURLEncoding.EncodeToString(p.master)+"\n"), 0o600)
	p.server = &broker.Server{
		Config: broker.Config{
			Cluster: "steel", Region: "region-a", Site: "region-a", BackupBucket: siteABackups, RecordBucket: siteARecords, ObjectBucket: siteAObjects,
			Escrow: []string{p.escrow.Recipient().String()}, KeyDir: keys, MasterFile: filepath.Join(dir, "master"),
			UploadFor: 15 * time.Minute, ReadFor: time.Hour, PartSize: 1000,
		},
		Reviewer: reviewer{},
		Now:      time.Now,
		Open: func(bucket string, creds store.Credentials) (store.Store, error) {
			c := p.srv.Client("region-a", creds.AccessKey)
			c.Creds = creds
			return c.Bucket(bucket), nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	reg := &metrics.Registry{}
	p.server.Register(reg)
	handler := p.server.Handler(reg)
	// record every grant the broker answers with, to check what it signs
	p.broker = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var asked broker.Uploads
		switch r.URL.Path {
		case "/v1/upload":
			var one broker.Upload
			_ = json.Unmarshal(body, &one)
			asked.Objects = []broker.UploadObject{{Name: one.Name, SHA256: one.SHA256, MD5: one.MD5}}
		case "/v1/uploads":
			_ = json.Unmarshal(body, &asked)
		}
		p.grantMu.Lock()
		for _, o := range asked.Objects {
			p.uploads++
			if o.MD5 != "" {
				p.uploadMD5s++
			}
		}
		p.grantMu.Unlock()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		p.grantMu.Lock()
		if p.calls == nil {
			p.calls = map[string]int{}
		}
		p.calls[r.URL.Path]++
		p.grantMu.Unlock()
		if rec.Code == http.StatusOK && r.URL.Path == "/v1/upload" {
			var g store.Grant
			_ = json.Unmarshal(rec.Body.Bytes(), &g)
			p.grantMu.Lock()
			p.grants = append(p.grants, g)
			p.grantMu.Unlock()
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(p.broker.Close)
	return p
}

func (p *platform) job(t *testing.T, token string) *worker.Job {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte(token), 0o600)
	return &worker.Job{
		Broker: &broker.Client{URL: p.broker.URL, TokenFile: tokenFile, HTTP: p.broker.Client()},
		HTTP:   p.srv.Server.Client(), DataSet: "orders", Tier: "t1", Interval: 6 * time.Hour,
		Version: "test", Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func call(t *testing.T, p *platform, token, path string, body any) (int, string) {
	t.Helper()
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, p.broker.URL+path, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.broker.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

func objects(srv *s3test.Server, bucket string) []store.Object {
	var out []store.Object
	for _, k := range srv.Keys(bucket) {
		o := srv.Object(bucket, k)
		out = append(out, store.Object{Key: k, Size: int64(len(o.Body)), LastModified: o.LastModified})
	}
	return out
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
