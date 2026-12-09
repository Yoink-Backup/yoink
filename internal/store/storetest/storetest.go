// Package storetest is the conformance suite every driver of internal/store passes: what the broker, the copier, the
// reader and the restore tests rely on, run against a driver's backend (a stand-in or an emulator in the tests).
package storetest

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Backend is a driver's store under test, empty, with what the suite cannot ask of the interface.
type Backend struct {
	// Store is the driver's store of an empty bucket that locks each object for LockDays from its write.
	Store store.Store
	// HTTP performs the grants.
	HTTP *http.Client
	// LockDays is the bucket's default lock; 0 when the backend (an emulator) cannot lock, so the suite skips the
	// lock's checks.
	LockDays int
	// Versions says whether the backend keeps versions; false when an emulator cannot, so the suite skips the checks
	// that read an object by its version.
	Versions bool
}

// Run runs the suite.
func Run(t *testing.T, b Backend) {
	ctx := context.Background()
	s := b.Store
	caps := s.Capabilities()
	if caps.Driver == "" || caps.MaxObject < 32<<20 || caps.LongestGrant < time.Hour {
		t.Fatalf("capabilities %+v: a driver names itself, takes a 32 MiB part and grants for an hour at least", caps)
	}
	if missing := caps.Missing(store.Compliance); len(missing) > 0 {
		t.Fatalf("the driver lacks %v", missing)
	}

	t.Run("reject overflowing ranges before sending a request", func(t *testing.T) {
		_, err := s.GetRange(ctx, "range", "", math.MaxInt64, 2)
		if err == nil || !strings.Contains(err.Error(), "an invalid range") {
			t.Fatalf("overflowing range: %v", err)
		}
	})
	t.Run("put, get and head", func(t *testing.T) {
		body := []byte("first part")
		version, err := s.Put(ctx, "c/ns/ds/backups/run/data/00000.age", body, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, "c/ns/ds/backups/run/data/00000.age", "", "", 1<<20)
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("Get = %q, %v", got, err)
		}
		info, err := s.Head(ctx, "c/ns/ds/backups/run/data/00000.age", "")
		if err != nil || info.Size != int64(len(body)) {
			t.Fatalf("Head = %+v, %v", info, err)
		}
		if b.Versions && (version == "" || info.VersionID != version) {
			t.Fatalf("Put named version %q, Head %q", version, info.VersionID)
		}
		if b.LockDays > 0 {
			CheckLock(t, s, "c/ns/ds/backups/run/data/00000.age", "", b.LockDays)
		}
		if _, err := s.Get(ctx, "c/ns/ds/backups/run/data/00000.age", "", "", 3); err == nil {
			t.Fatal("Get read more than its limit")
		}
	})

	t.Run("a create of an existing object fails with 412", func(t *testing.T) {
		if _, err := s.Put(ctx, "exists", []byte("one"), true); err != nil {
			t.Fatal(err)
		}
		_, err := s.Put(ctx, "exists", []byte("two"), true)
		if store.StatusOf(err) != http.StatusPreconditionFailed {
			t.Fatalf("second create: %v, want 412", err)
		}
		got, _ := s.Get(ctx, "exists", "", "", 1<<20)
		if string(got) != "one" {
			t.Fatalf("the object reads %q after a refused create", got)
		}
	})

	t.Run("a missing object is 404", func(t *testing.T) {
		_, err := s.Get(ctx, "missing", "", "", 1<<20)
		if store.StatusOf(err) != http.StatusNotFound {
			t.Fatalf("Get: %v, want 404", err)
		}
		if _, err := s.Head(ctx, "missing", ""); store.StatusOf(err) != http.StatusNotFound {
			t.Fatalf("Head: %v, want 404", err)
		}
	})

	t.Run("lists", func(t *testing.T) {
		for _, k := range []string{"l/a/1", "l/a/2", "l/b/1", "l/c"} {
			if _, err := s.Put(ctx, k, []byte(k), true); err != nil {
				t.Fatal(err)
			}
		}
		objects, err := s.List(ctx, "l/")
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, o := range objects {
			keys = append(keys, o.Key)
			sum := md5.Sum([]byte(o.Key))
			if o.Size != int64(len(o.Key)) || o.LastModified.IsZero() || o.MD5 != hex.EncodeToString(sum[:]) {
				t.Errorf("listed %+v", o)
			}
		}
		slices.Sort(keys)
		if strings.Join(keys, ",") != "l/a/1,l/a/2,l/b/1,l/c" {
			t.Fatalf("List = %v", keys)
		}
		// a listing's ETag reads the object it listed
		for _, o := range objects {
			if o.ETag == "" {
				continue
			}
			if got, err := s.Get(ctx, o.Key, "", o.ETag, 1<<20); err != nil || string(got) != o.Key {
				t.Fatalf("Get under the listed ETag = %q, %v", got, err)
			}
		}
	})

	t.Run("open streams an object", func(t *testing.T) {
		if _, err := s.Put(ctx, "stream", []byte("streamed"), true); err != nil {
			t.Fatal(err)
		}
		r, err := s.Open(ctx, "stream", "")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got, _ := io.ReadAll(r); string(got) != "streamed" {
			t.Fatalf("Open read %q", got)
		}
	})

	t.Run("a streamed write lands whole under its checksum, once", func(t *testing.T) {
		body := bytes.Repeat([]byte("streamed part "), 700_000) // more than one block of a backend that writes in blocks
		sum := store.Checksum(body)
		if _, err := s.PutStream(ctx, "stream/whole", bytes.NewReader(body), int64(len(body)), sum, true); err != nil {
			t.Fatal(err)
		}
		r, size, checksum, err := s.OpenChecked(ctx, "stream/whole")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(r)
		r.Close()
		if !bytes.Equal(got, body) || size != int64(len(body)) || (checksum != "" && checksum != sum) {
			t.Fatalf("streamed object reads %d bytes, size %d, checksum %q", len(got), size, checksum)
		}
		objects, _ := s.List(ctx, "stream/whole")
		m := md5.Sum(body)
		if len(objects) != 1 || objects[0].MD5 != hex.EncodeToString(m[:]) {
			t.Fatalf("the streamed object lists as %+v", objects)
		}
		if b.LockDays > 0 {
			CheckLock(t, s, "stream/whole", "", b.LockDays)
		}
		_, err = s.PutStream(ctx, "stream/whole", bytes.NewReader(body), int64(len(body)), sum, true)
		if store.StatusOf(err) != http.StatusPreconditionFailed {
			t.Fatalf("a streamed write over an existing object: %v, want 412", err)
		}
		other := []byte("other bytes")
		if _, err := s.PutStream(ctx, "stream/wrong", bytes.NewReader(other), int64(len(other)), sum, true); err == nil {
			t.Fatal("a streamed write took a body its checksum does not match")
		}
		if _, err := s.Head(ctx, "stream/wrong", ""); store.StatusOf(err) != http.StatusNotFound {
			t.Fatalf("a refused streamed write left an object: %v", err)
		}
	})

	t.Run("a granted create writes once and names its version", func(t *testing.T) {
		body := []byte("sealed part")
		g, err := s.GrantPut("granted", store.SumsOf(body), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := store.Send(ctx, b.HTTP, g, body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("granted create: %d", resp.StatusCode)
		}
		if b.Versions && (g.VersionHeader == "" || resp.Header.Get(g.VersionHeader) == "") {
			t.Fatalf("the granted create named no version in %q", g.VersionHeader)
		}
		if got, _ := s.Get(ctx, "granted", "", "", 1<<20); !bytes.Equal(got, body) {
			t.Fatalf("granted object reads %q", got)
		}
		if b.LockDays > 0 {
			CheckLock(t, s, "granted", "", b.LockDays)
		}
		again, err := s.GrantPut("granted", store.SumsOf([]byte("other")), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		resp, err = store.Send(ctx, b.HTTP, again, []byte("other"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			t.Fatal("a granted create replaced an existing object")
		}
		if got, _ := s.Get(ctx, "granted", "", "", 1<<20); !bytes.Equal(got, body) {
			t.Fatalf("granted object reads %q after a second grant", got)
		}
	})

	t.Run("a grant holder cannot replace an object or write another", func(t *testing.T) {
		body := []byte("kept")
		if _, err := s.Put(ctx, "kept", body, true); err != nil {
			t.Fatal(err)
		}
		g, err := s.GrantPut("kept", store.SumsOf([]byte("replaced")), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		// the holder leaves out the conditional header it was given (If-None-Match, x-goog-if-generation-match)
		for name := range g.Headers {
			if lower := strings.ToLower(name); strings.HasPrefix(lower, "if-") || strings.Contains(lower, "-if-") {
				delete(g.Headers, name)
			}
		}
		resp, err := store.Send(ctx, b.HTTP, g, []byte("replaced"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got, _ := s.Get(ctx, "kept", "", "", 1<<20); !bytes.Equal(got, body) {
			t.Fatalf("a grant without its condition replaced the object: %q", got)
		}
		other, err := s.GrantPut("granted-key", store.SumsOf([]byte("x")), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		other.URL = strings.Replace(other.URL, "granted-key", "another-key", 1)
		resp, err = store.Send(ctx, b.HTTP, other, []byte("x"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			t.Fatal("a grant wrote a key it was not given for")
		}
	})

	t.Run("a granted create checks its body", func(t *testing.T) {
		g, err := s.GrantPut("checked", store.SumsOf([]byte("what was sealed")), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := store.Send(ctx, b.HTTP, g, []byte("something else"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			t.Fatal("a granted create took a body its checksum does not match")
		}
	})

	t.Run("a granted read reads the object", func(t *testing.T) {
		version, err := s.Put(ctx, "read", []byte("to be read"), true)
		if err != nil {
			t.Fatal(err)
		}
		if !b.Versions {
			version = ""
		}
		g, err := s.GrantGet("read", version, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := store.Send(ctx, b.HTTP, g, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(got) != "to be read" {
			t.Fatalf("granted read: %d %q", resp.StatusCode, got)
		}
		if _, err := s.GrantGet("read", "", 30*24*time.Hour); err == nil {
			t.Fatal("a grant of 30 days was signed")
		}
	})

	t.Run("versions", func(t *testing.T) {
		if !b.Versions {
			t.Skip("the backend keeps no versions")
		}
		version, err := s.Put(ctx, "v/one", []byte("versioned"), true)
		if err != nil {
			t.Fatal(err)
		}
		versions, err := s.ListVersions(ctx, "v/")
		if err != nil || len(versions) != 1 || versions[0].VersionID != version || !versions[0].Latest || versions[0].Size != 9 {
			t.Fatalf("ListVersions = %+v, %v", versions, err)
		}
		got, err := s.Get(ctx, "v/one", version, "", 1<<20)
		if err != nil || string(got) != "versioned" {
			t.Fatalf("Get by version = %q, %v", got, err)
		}
		info, err := s.Head(ctx, "v/one", version)
		if err != nil || info.VersionID != version {
			t.Fatalf("Head by version = %+v, %v", info, err)
		}
	})
}

// CheckLock fails the test unless the object (its version, unless "") is locked in compliance mode, without a legal
// hold, until about days from now: the lock every write of a repository gets.
func CheckLock(t *testing.T, s store.Store, key, version string, days int) store.Info {
	t.Helper()
	info, err := s.Head(context.Background(), key, version)
	if err != nil {
		t.Fatalf("Head %s: %v", key, err)
	}
	want := time.Now().AddDate(0, 0, days)
	if info.Lock.Mode != store.Compliance || info.Lock.Until.Sub(want).Abs() > time.Hour || info.Lock.LegalHold {
		t.Fatalf("%s is locked %+v, want COMPLIANCE until about %s", key, info.Lock, want)
	}
	return info
}

// RunRemover runs the checks of a store whose driver removes objects (store.Remover), against a bucket that locks
// nothing: a removed object is gone, and one that was gone already counts as removed.
func RunRemover(t *testing.T, s store.Store) {
	ctx := context.Background()
	r, ok := s.(store.Remover)
	if !ok {
		t.Fatalf("the %s driver removes no object", s.Capabilities().Driver)
	}
	if _, err := s.Put(ctx, "logs/a.json", []byte("a"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, "logs/a.json", []byte("b"), false); err != nil {
		t.Fatalf("an unconditional write over an object: %v", err)
	}
	if got, _ := s.Get(ctx, "logs/a.json", "", "", 1<<10); string(got) != "b" {
		t.Fatalf("the object reads %q after an unconditional write", got)
	}
	if err := r.Delete(ctx, "logs/a.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Head(ctx, "logs/a.json", ""); store.StatusOf(err) != http.StatusNotFound {
		t.Fatalf("a removed object: %v", err)
	}
	if objects, _ := s.List(ctx, "logs/"); len(objects) != 0 {
		t.Fatalf("a removed object is listed: %v", objects)
	}
	if err := r.Delete(ctx, "logs/never"); err != nil {
		t.Fatalf("removing an object that is gone: %v", err)
	}
}
