package worker_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// countedRestorable is restorable, counting the broker's questions about an open Restore.
type countedRestorable struct {
	mu    sync.Mutex
	open  restorable
	asked int
}

func (c *countedRestorable) Fetchable(ctx context.Context, namespace, dataSet, point, site string) (broker.Source, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	return c.open.Fetchable(ctx, namespace, dataSet, point, site)
}

func (c *countedRestorable) set(key string, open bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.open[key] = open
}

func (c *countedRestorable) questions() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked
}

// The broker reads a point's manifest once for the many /v1/objects calls of a restore's fetch, while it keeps the
// point's references, and checks the open Restore on every call as before: a point no Restore asks for any more is
// refused although its references are kept, and another namespace's fetch never reads them.
func TestTheBrokerReadsAPointsManifestOnceForItsObjectGrants(t *testing.T) {
	p, sealed, _ := sealedPoint(t)
	var clockMu sync.Mutex
	now := time.Now()
	p.server.Now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	pass := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}
	open := &countedRestorable{open: restorable{"web-app/orders/" + sealed.Point: true, "shop/orders/" + sealed.Point: true}}
	p.server.Fetchable = open
	p.server.Reviewer = reviewer{"web-app-fetch": "web-app/yoink-fetch", "shop-fetch": "shop/yoink-fetch"}
	code, body := call(t, p, "web-app-fetch", "/v1/read", broker.Read{DataSet: "orders", Point: sealed.Point})
	var read broker.ReadAnswer
	if code != http.StatusOK || json.Unmarshal([]byte(body), &read) != nil {
		t.Fatalf("read: %d %s", code, body)
	}
	m, err := repository.ReadManifest(read.PointManifest)
	if err != nil || len(m.References) == 0 {
		t.Fatalf("the point's manifest references %d objects: %v", len(m.References), err)
	}
	var manifestReads atomic.Int64
	p.srv.Refuse = func(method, bucket, key string) bool {
		if method == http.MethodGet && bucket == siteABackups && strings.HasSuffix(key, "/"+repository.ManifestName) {
			manifestReads.Add(1)
		}
		return false
	}
	req := broker.Objects{DataSet: "orders", Point: sealed.Point,
		Objects: []broker.ObjectRef{{Name: repository.ObjectPartName(m.References[0], 0), VersionID: "v1"}}}
	grants := func(token string) int {
		t.Helper()
		code, body := call(t, p, token, "/v1/objects", req)
		var answer broker.ObjectsAnswer
		if code == http.StatusOK && (json.Unmarshal([]byte(body), &answer) != nil || len(answer.Grants) != 1) {
			t.Fatalf("objects: %s", body)
		}
		return code
	}
	for range 20 {
		if code := grants("web-app-fetch"); code != http.StatusOK {
			t.Fatalf("objects answered %d", code)
		}
	}
	if n := manifestReads.Load(); n != 1 {
		t.Fatalf("20 calls read the point's manifest %d times, want once", n)
	}
	// each call checks the open Restore as before: again once the verdict expired, with the references kept
	asked := open.questions()
	pass(broker.VerdictsFor + time.Second)
	if code := grants("web-app-fetch"); code != http.StatusOK || open.questions() != asked+1 {
		t.Fatalf("a call after the verdict expired answered %d and asked about the Restore %d times", code, open.questions()-asked)
	}
	open.set("web-app/orders/"+sealed.Point, false)
	pass(broker.VerdictsFor + time.Second)
	if code := grants("web-app-fetch"); code != http.StatusForbidden {
		t.Fatalf("a point no open Restore asks for answered %d", code)
	}
	if n := manifestReads.Load(); n != 1 {
		t.Fatalf("the calls read the point's manifest %d times, want once", n)
	}
	// another namespace's fetch finds no point of its own data set in the references kept of web-app's
	if code := grants("shop-fetch"); code == http.StatusOK {
		t.Fatal("another namespace's fetch was granted a read of web-app's point")
	}
	// the references go PointRefsFor after their last use, and the next call reads the manifest again
	open.set("web-app/orders/"+sealed.Point, true)
	pass(broker.PointRefsFor + time.Second)
	if code := grants("web-app-fetch"); code != http.StatusOK || manifestReads.Load() != 2 {
		t.Fatalf("a call after the references expired answered %d and read the manifest %d times in all", code, manifestReads.Load())
	}
}
