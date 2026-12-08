package worker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	g := j.newPartGrants("point", []repository.StoredObject{first, large})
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
	cold := j.newPartGrants("point", []repository.StoredObject{large})
	if _, _, err := cold.grant(t.Context(), large, 0); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 {
		t.Errorf("first read of a large object fetched %d batches, want one", len(requests))
	}
}
