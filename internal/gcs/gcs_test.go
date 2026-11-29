package gcs_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/gcs"
	"github.com/Yoink-Backup/yoink/internal/gcs/gcstest"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/store/storetest"
)

// No emulator serves Google Cloud Storage's XML API with signatures, preconditions, hashes and Object Retention Lock,
// so the suite runs against the stand-in written from the specification (gcstest).
func TestABucketIsAStore(t *testing.T) {
	srv := gcstest.New(map[string]string{"GOOG1WRITER": "secret"}, "repository")
	defer srv.Close()
	b, err := gcs.New(gcs.Config{Endpoint: srv.URL, Bucket: "repository", Days: 30, Key: store.Credentials{AccessKey: "GOOG1WRITER", SecretKey: "secret"}})
	if err != nil {
		t.Fatal(err)
	}
	storetest.Run(t, storetest.Backend{Store: b, HTTP: srv.Client(), LockDays: 30, Versions: true})
}

func TestAWrongKeyIsRefused(t *testing.T) {
	srv := gcstest.New(map[string]string{"GOOG1WRITER": "secret"}, "repository")
	defer srv.Close()
	b, _ := gcs.New(gcs.Config{Endpoint: srv.URL, Bucket: "repository", Days: 30, Key: store.Credentials{AccessKey: "GOOG1WRITER", SecretKey: "wrong"}})
	if _, err := b.Put(context.Background(), "k", []byte("x"), true); store.StatusOf(err) != http.StatusForbidden {
		t.Fatalf("a wrong secret: %v", err)
	}
}

// A grant's holder cannot leave out or shorten the lock it was granted: the service refuses an x-goog- header the
// signature does not cover, and the lock headers are signed with their values.
func TestAGrantBindsTheLock(t *testing.T) {
	srv := gcstest.New(map[string]string{"GOOG1WRITER": "secret"}, "repository")
	defer srv.Close()
	b, _ := gcs.New(gcs.Config{Endpoint: srv.URL, Bucket: "repository", Days: 30, Key: store.Credentials{AccessKey: "GOOG1WRITER", SecretKey: "secret"}})
	body := []byte("sealed")
	for name, change := range map[string]func(g *store.Grant){
		"shorter":    func(g *store.Grant) { g.Headers[gcs.HeaderLockUntil] = time.Now().Add(time.Hour).Format(time.RFC3339) },
		"governance": func(g *store.Grant) { g.Headers[gcs.HeaderLockMode] = "GOVERNANCE" },
		"left out": func(g *store.Grant) {
			delete(g.Headers, gcs.HeaderLockMode)
			delete(g.Headers, gcs.HeaderLockUntil)
		},
	} {
		g, err := b.GrantPut("granted-"+strings.ReplaceAll(name, " ", "-"), store.SumsOf(body), 15*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		change(&g)
		resp, err := store.Send(context.Background(), srv.Client(), g, body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			t.Errorf("%s: a changed lock was written", name)
		}
	}
}

func TestInfoReadsTheObjectsLock(t *testing.T) {
	h := http.Header{}
	h.Set(gcs.HeaderLockMode, "COMPLIANCE")
	h.Set(gcs.HeaderLockUntil, "2026-12-24T04:00:00Z")
	h.Set(gcs.HeaderGeneration, "1700000000000001")
	info := gcs.InfoOf(h)
	if info.Lock.Mode != store.Compliance || !info.Lock.Until.Equal(time.Date(2026, 12, 24, 4, 0, 0, 0, time.UTC)) || info.VersionID != "1700000000000001" {
		t.Fatalf("%+v", info)
	}
}

func TestAClientIdentityIsRefused(t *testing.T) {
	if _, err := gcs.New(gcs.Config{Bucket: "b", Key: store.Credentials{Tenant: "t", Client: "c", ClientSecret: "s"}}); err == nil {
		t.Fatal("a client identity was taken")
	}
}
