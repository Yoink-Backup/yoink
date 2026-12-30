package worker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

const (
	siteBPoints  = "points-steel-b-r30"
	siteBObjects = "objects-steel-b-r60"
)

// copiedPoint seals the fixture's point, copies it to site-b as the copier does, each object under a version of its
// own, and gives the broker the read-only key of site-b. The one open Restore is a restore test that names site-b.
func copiedPoint(t *testing.T) (*platform, worker.Sealed, string) {
	t.Helper()
	p, sealed, original := sealedPoint(t)
	p.srv.Secrets["site-b-reader"] = "br"
	p.srv.AddBucket(siteBPoints, "region-b", 30, map[string][]string{"site-b-reader": {s3test.Get, s3test.List}})
	// a reader of the copies needs neither a listing of the objects nor a read by version
	p.srv.AddBucket(siteBObjects, "region-b", 60, map[string][]string{"site-b-reader": {s3test.Get}})
	for from, to := range map[string]string{siteABackups: siteBPoints, siteAObjects: siteBObjects} {
		// the stand-in numbers a bucket's versions: those of the copies start later than their sources'
		for i := range 100 {
			p.srv.Store(to, fmt.Sprintf("another/%d", i), nil, time.Now(), nil)
		}
		for _, key := range p.srv.Keys(from) {
			p.srv.Store(to, key, p.srv.Object(from, key).Body, time.Now(), nil)
			if a, b := p.srv.Object(from, key).VersionID, p.srv.Object(to, key).VersionID; a == b {
				t.Fatalf("the copy of %s has its source's version %q: the test proves nothing of versions", key, a)
			}
		}
	}
	keys := t.TempDir()
	if err := errors.Join(os.MkdirAll(filepath.Join(keys, "site-b"), 0o700),
		os.WriteFile(filepath.Join(keys, "site-b", "access_key"), []byte("site-b-reader\n"), 0o600),
		os.WriteFile(filepath.Join(keys, "site-b", "secret_key"), []byte("br\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	p.server.Config.TestSites = map[string]broker.TestSite{"site-b": {BackupBucket: siteBPoints, ObjectBucket: siteBObjects}}
	p.server.Config.TestKeyDir = keys
	p.server.OpenTestSite = func(site, bucket string, creds store.Credentials) (store.Store, error) {
		if site != "site-b" {
			t.Errorf("opened a repository of %s", site)
		}
		c := p.srv.Client("region-b", creds.AccessKey)
		c.Creds = creds
		return c.Bucket(bucket), nil
	}
	p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point + "@site-b": true}
	return p, sealed, original
}

func empty(p *platform, buckets ...string) {
	for _, bucket := range buckets {
		for _, key := range p.srv.Keys(bucket) {
			p.srv.Delete(bucket, key)
		}
	}
}

func fetchAt(t *testing.T, p *platform, site, point string) (string, error) {
	t.Helper()
	job, dir := p.job(t, "web-app-fetch"), t.TempDir()
	job.Site = site
	_, err := job.Fetch(context.Background(), worker.FetchInput{Point: point, Dir: dir, Out: t.TempDir(), VerifyArtifacts: true})
	return dir, err
}

// A restore test that names a site reads the copy there, and nothing of the capture site, which it proves by restoring
// the point once the capture site holds nothing any more.
func TestARestoreTestReadsTheCopyAtItsSite(t *testing.T) {
	p, sealed, original := copiedPoint(t)
	empty(p, siteABackups, siteAObjects)

	code, body := call(t, p, "coordinator", "/v1/catalog", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point, Site: "site-b"})
	var catalog broker.CatalogAnswer
	if code != http.StatusOK || json.Unmarshal([]byte(body), &catalog) != nil || catalog.Run != sealed.Run || catalog.Site != "site-b" {
		t.Fatalf("the catalog at site-b: %d %s", code, body)
	}
	code, body = call(t, p, "coordinator", "/v1/chain", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point, Site: "site-b"})
	var chain broker.ChainAnswer
	if code != http.StatusOK || json.Unmarshal([]byte(body), &chain) != nil || chain.Point == nil || chain.Site != "site-b" {
		t.Fatalf("the chain at site-b: %d %s", code, body)
	}
	dir, err := fetchAt(t, p, "site-b", sealed.Point)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(filepath.Join(original, "database.dump"))
	if got, err := os.ReadFile(filepath.Join(dir, "database.dump")); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the restored copy differs: %v", err)
	}
}

// A restore test never passes on another copy than the one it names, whichever of the two is missing, whole or in part.
func TestARestoreTestNeverFallsBackToAnotherCopy(t *testing.T) {
	missing := func(t *testing.T, p *platform, site, point string) {
		t.Helper()
		if code, body := call(t, p, "coordinator", "/v1/catalog", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: point, Site: site}); code != http.StatusNotFound {
			t.Fatalf("the catalog of a copy that is missing: %d %s", code, body)
		}
		if _, err := fetchAt(t, p, site, point); err == nil {
			t.Fatal("a restore test passed without the copy it names")
		}
	}
	t.Run("the named copy is missing", func(t *testing.T) {
		p, sealed, _ := copiedPoint(t)
		empty(p, siteBPoints, siteBObjects)
		missing(t, p, "site-b", sealed.Point)
	})
	t.Run("the capture site's copy is missing", func(t *testing.T) {
		p, sealed, _ := copiedPoint(t)
		empty(p, siteABackups, siteAObjects)
		p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
		missing(t, p, "", sealed.Point)
	})
	t.Run("the named copy lacks its chunks", func(t *testing.T) {
		p, sealed, _ := copiedPoint(t)
		empty(p, siteBObjects)
		if _, err := fetchAt(t, p, "site-b", sealed.Point); err == nil {
			t.Fatal("a restore test passed without the chunks of the copy it names")
		}
	})
	t.Run("a chunk of the named copy differs", func(t *testing.T) {
		p, sealed, _ := copiedPoint(t)
		key := p.srv.Keys(siteAObjects)[0]
		damaged := bytes.Clone(p.srv.Object(siteBObjects, key).Body)
		damaged[len(damaged)-1] ^= 1
		p.srv.Store(siteBObjects, key, damaged, time.Now(), nil)
		if _, err := fetchAt(t, p, "site-b", sealed.Point); err == nil {
			t.Fatal("a restore test passed on a damaged copy")
		}
	})
}

// The broker signs a read at a site only for an open Restore that names that site: a restore that names none gets
// nothing there, and one that names a site gets nothing at the capture site.
func TestTheBrokerSignsReadsAtASiteOnlyForATestThatNamesIt(t *testing.T) {
	p, sealed, _ := copiedPoint(t)
	read := func(site string) (int, string) {
		return call(t, p, "web-app-fetch", "/v1/read", broker.Read{DataSet: "orders", Point: sealed.Point, Site: site})
	}
	chunk := broker.ObjectRef{Name: strings.TrimPrefix(p.srv.Keys(siteAObjects)[0], "steel/web-app/orders/"), VersionID: "v"}
	objects := func(site string) (int, string) {
		return call(t, p, "web-app-fetch", "/v1/objects", broker.Objects{DataSet: "orders", Point: sealed.Point, Site: site, Objects: []broker.ObjectRef{chunk}})
	}
	granted := func(site, bucket, otherBucket string) {
		t.Helper()
		for _, ask := range []func(string) (int, string){read, objects} {
			if code, body := ask(site); code != http.StatusOK || !strings.Contains(body, bucket) || strings.Contains(body, otherBucket) {
				t.Fatalf("site %q: %d %s", site, code, body)
			}
		}
	}
	refused := func(site string) {
		t.Helper()
		for _, ask := range []func(string) (int, string){read, objects} {
			if code, body := ask(site); code != http.StatusForbidden || !strings.Contains(body, "no open Restore") {
				t.Fatalf("site %q: %d %s", site, code, body)
			}
		}
		if code, _ := call(t, p, "coordinator", "/v1/catalog", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point, Site: site}); site != "" && code != http.StatusForbidden {
			t.Fatalf("site %q: the coordinator read a catalog no open Restore asks for: %d", site, code)
		}
	}
	granted("site-b", "steel-b-", "steel-a-")
	refused("")

	p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
	clock := time.Now().Add(broker.VerdictsFor)
	p.server.Now = func() time.Time { return clock }
	granted("", "steel-a-", "steel-b-")
	refused("site-b")
}

// A broker without a read-only key of the site a test names refuses it and says which key is missing; it uses the
// writer's key for no other site.
func TestABrokerWithoutASitesKeySaysSo(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*platform)
		says   string
	}{
		"no such site": {func(p *platform) { p.server.Config.TestSites = nil }, "--test-site"},
		"no key":       {func(p *platform) { p.server.Config.TestKeyDir = t.TempDir() }, "--test-key-dir"},
	} {
		t.Run(name, func(t *testing.T) {
			p, sealed, _ := copiedPoint(t)
			tc.change(p)
			p.server.OpenTestSite = func(site, _ string, _ store.Credentials) (store.Store, error) {
				t.Errorf("opened a repository of %s without its key", site)
				return nil, errors.New("no key")
			}
			code, body := call(t, p, "coordinator", "/v1/catalog", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point, Site: "site-b"})
			if code != http.StatusConflict || !strings.Contains(body, "read-only key of site site-b") || !strings.Contains(body, tc.says) {
				t.Fatalf("%d %s", code, body)
			}
			if _, err := fetchAt(t, p, "site-b", sealed.Point); err == nil || !strings.Contains(err.Error(), "read-only key of site site-b") {
				t.Fatalf("a fetch without the site's key: %v", err)
			}
		})
	}
}

// A broker of a version that knows no sites ignores the request's site and serves the capture site's copy: the worker
// takes no answer that does not name its site.
func TestAWorkerTakesNoAnswerOfAnotherSite(t *testing.T) {
	p, sealed, _ := copiedPoint(t)
	p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
	earlier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		delete(in, "site")
		body, _ := json.Marshal(in)
		req, _ := http.NewRequest(r.Method, p.broker.URL+r.URL.Path, bytes.NewReader(body))
		req.Header = r.Header.Clone()
		req.Header.Del("Content-Length")
		resp, err := p.broker.Client().Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(earlier.Close)
	job := p.job(t, "web-app-fetch")
	job.Broker.URL, job.Site = earlier.URL, "site-b"
	_, err := job.Fetch(context.Background(), worker.FetchInput{Point: sealed.Point, Dir: t.TempDir(), Out: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "site-b") {
		t.Fatalf("a worker took the capture site's copy for site-b's: %v", err)
	}
}
