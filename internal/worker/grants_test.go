package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestPartGrantPrefetchIsBoundedAcrossMultipartObjects(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	requests := make(chan []broker.ObjectRef, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req broker.Objects
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		requests <- req.Objects
		answer := broker.ObjectsAnswer{Identity: id.String(), Grants: map[string]store.Grant{}}
		for _, ref := range req.Objects {
			answer.Grants[ref.Name] = store.Grant{URL: ref.VersionID, Expires: now.Add(time.Hour)}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := &Job{Broker: &broker.Client{HTTP: srv.Client(), URL: srv.URL, TokenFile: token}, Now: func() time.Time { return now }}
	parts := make([]repository.ObjectPart, broker.MaxObjects+2)
	for i := range parts {
		parts[i] = repository.ObjectPart{Name: fmt.Sprintf("part-%d", i), VersionID: fmt.Sprintf("version-%d", i)}
	}
	first := repository.StoredObject{ID: "first", Parts: parts[:1]}
	large := repository.StoredObject{ID: "large", Parts: parts[1:]}
	g := j.newPartGrants(t.Context(), "point", []repository.StoredObject{first, large})
	read := func(o repository.StoredObject, n int) {
		t.Helper()
		grant, _, err := g.grant(t.Context(), o, n)
		if err != nil || grant.URL != o.Parts[n].VersionID {
			t.Fatalf("read %s part %d: unexpected grant or error %v", o.ID, n, err)
		}
	}
	nextBatch := func() []broker.ObjectRef {
		t.Helper()
		if len(requests) != 1 {
			t.Fatalf("got %d broker requests, want one", len(requests))
		}
		return <-requests
	}
	read(first, 0)
	if batch := nextBatch(); len(batch) != broker.MaxObjects {
		t.Fatalf("first prefetch requested %d parts, want %d", len(batch), broker.MaxObjects)
	}
	read(large, broker.MaxObjects-2)
	if len(requests) != 0 {
		t.Fatal("reading a prefetched part contacted the broker again")
	}
	read(large, broker.MaxObjects-1)
	if batch := nextBatch(); len(batch) != 2 || batch[0].Name != large.Parts[broker.MaxObjects-1].Name {
		t.Fatalf("unexpected second batch: %v", batch)
	}
	cold := j.newPartGrants(t.Context(), "point", []repository.StoredObject{large})
	if _, _, err := cold.grant(t.Context(), large, 0); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 {
		t.Errorf("first read of a large object fetched %d batches, want one", len(requests))
	}
}

// Reads that need grants no call brought yet wait for the one call in flight instead of asking the broker each, and
// once fewer than half a batch of grants is left the next batch is asked for in the background, one call at a time.
// A call's failure reaches the reads whose grants it was to bring.
func TestPartGrantsAskTheBrokerOnceAtATimeAndPassOnItsFailure(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var calls, inFlight, most atomic.Int64
	var refuse atomic.Bool
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		var req broker.Objects
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		if calls.Add(1) == 1 {
			<-release
		}
		if refuse.Load() {
			http.Error(w, "no open Restore asks for the point", http.StatusForbidden)
			return
		}
		answer := broker.ObjectsAnswer{Identity: id.String(), Grants: map[string]store.Grant{}}
		for _, ref := range req.Objects {
			answer.Grants[ref.Name] = store.Grant{URL: ref.VersionID, Expires: now.Add(time.Hour)}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := &Job{Broker: &broker.Client{HTTP: srv.Client(), URL: srv.URL, TokenFile: token}, Now: func() time.Time { return now }}
	objects := make([]repository.StoredObject, 3*broker.MaxObjects)
	for i := range objects {
		oid := fmt.Sprintf("%032x", i)
		objects[i] = repository.StoredObject{ID: oid, Parts: []repository.ObjectPart{{Name: repository.ObjectPartName(oid, 0), VersionID: fmt.Sprintf("v%d", i)}}}
	}
	g := j.newPartGrants(t.Context(), "point", objects)
	var waits atomic.Int64
	g.waits = &waits
	read := func(i int) error {
		gr, _, err := g.grant(t.Context(), objects[i], 0)
		if err == nil && gr.URL != objects[i].Parts[0].VersionID {
			err = fmt.Errorf("part %d got the grant of %s", i, gr.URL)
		}
		return err
	}
	// the first reads all wait for the first batch's call, which is held until each of them waits
	const readers = 32
	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for i := range readers {
		wg.Go(func() { errs <- read(i) })
	}
	for waits.Load() < readers {
		runtime.Gosched()
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("%d reads waiting for their grants made %d broker calls, want one", readers, calls.Load())
	}
	// reading on past half the batch asks for the next one in the background, which brings the next batch's first grant
	for i := readers; i <= broker.MaxObjects; i++ {
		if err := read(i); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 || waits.Load() > readers+1 || most.Load() != 1 {
		t.Fatalf("%d broker calls, at most %d at once, %d reads waited, want 2, 1 and the first batch's", calls.Load(), most.Load(), waits.Load())
	}
	// the third batch's call fails: the read that needs its grants gets the failure
	refuse.Store(true)
	var failed error
	for i := broker.MaxObjects + 1; i < len(objects) && failed == nil; i++ {
		failed = read(i)
	}
	if failed == nil || !strings.Contains(failed.Error(), "403") {
		t.Fatalf("a read whose grant the broker refused got %v", failed)
	}
}

// A fetch reads its files one download after the other with the same grants, and each download's reads end with it:
// the next batch's call a read of one file started in the background still brings the grants of the next file's reads.
func TestPartGrantsOutliveTheReadThatAskedForThem(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var calls atomic.Int64
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req broker.Objects
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		if calls.Add(1) == 2 {
			<-release
		}
		answer := broker.ObjectsAnswer{Identity: id.String(), Grants: map[string]store.Grant{}}
		for _, ref := range req.Objects {
			answer.Grants[ref.Name] = store.Grant{URL: ref.VersionID, Expires: now.Add(time.Hour)}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := &Job{Broker: &broker.Client{HTTP: srv.Client(), URL: srv.URL, TokenFile: token}, Now: func() time.Time { return now }}
	objects := make([]repository.StoredObject, 2*broker.MaxObjects)
	for i := range objects {
		oid := fmt.Sprintf("%032x", i)
		objects[i] = repository.StoredObject{ID: oid, Parts: []repository.ObjectPart{{Name: repository.ObjectPartName(oid, 0), VersionID: fmt.Sprintf("v%d", i)}}}
	}
	g := j.newPartGrants(t.Context(), "point", objects)
	first, done := context.WithCancel(t.Context())
	for i := range broker.MaxObjects * 3 / 4 {
		if _, _, err := g.grant(first, objects[i], 0); err != nil {
			t.Fatal(err)
		}
	}
	done() // the first download ended while the second batch's call is in flight
	close(release)
	for i := broker.MaxObjects * 3 / 4; i < len(objects); i++ {
		if _, _, err := g.grant(t.Context(), objects[i], 0); err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("%d broker calls, want 2", calls.Load())
	}
}

// A part the order reads twice, such as a deduplicated chunk's object that two files share, is read twice at once over
// one broker call: the call's grant serves both reads, where the first read used to take it and fail the second
// ("the broker granted no read of a stored part", a restore test of 333 GB once its stream server read fast enough).
func TestPartGrantsServeAPartTwoReadsWaitForAtOnce(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var calls atomic.Int64
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req broker.Objects
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		if calls.Add(1) == 1 {
			<-release
		}
		answer := broker.ObjectsAnswer{Identity: id.String(), Grants: map[string]store.Grant{}}
		for _, ref := range req.Objects {
			answer.Grants[ref.Name] = store.Grant{URL: ref.VersionID, Expires: now.Add(time.Hour)}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := &Job{Broker: &broker.Client{HTTP: srv.Client(), URL: srv.URL, TokenFile: token}, Now: func() time.Time { return now }}
	shared := repository.ObjectPart{Name: "shared-part", VersionID: "shared-version"}
	object := repository.StoredObject{ID: "shared", Parts: []repository.ObjectPart{shared}}
	objects := []repository.StoredObject{object, object}
	g := j.newPartGrants(t.Context(), "point", objects)
	var waits atomic.Int64
	g.waits = &waits
	errs := make(chan error, len(objects))
	var wg sync.WaitGroup
	for _, o := range objects {
		wg.Go(func() {
			gr, _, err := g.grant(t.Context(), o, 0)
			if err == nil && gr.URL != shared.VersionID {
				err = fmt.Errorf("a read got the grant of %s", gr.URL)
			}
			errs <- err
		})
	}
	for waits.Load() < int64(len(objects)) {
		runtime.Gosched()
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a read of a part another read took the grant of: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("two reads of one part made %d broker calls, want the one that brought its grant", calls.Load())
	}
}
