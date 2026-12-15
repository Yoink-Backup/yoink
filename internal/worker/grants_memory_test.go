package worker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// grantsPeak is the most live heap a restore's read grants hold above what the point's objects take, while it reads
// every part of objects single-part objects in order, with grants of a presigned request's size.
func grantsPeak(t *testing.T, objects int) uint64 {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	signature := strings.Repeat("s", 600) // a presigned URL's query: credential, date, expiry, signature
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req broker.Objects
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		answer := broker.ObjectsAnswer{Identity: id.String(), Grants: map[string]store.Grant{}}
		for _, ref := range req.Objects {
			answer.Grants[ref.Name] = store.Grant{Method: http.MethodGet, URL: "https://objects.example/" + ref.Name + "?" + signature,
				Headers: map[string]string{"x-amz-checksum-mode": "ENABLED"}, Expires: now.Add(time.Hour)}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := &Job{Broker: &broker.Client{HTTP: srv.Client(), URL: srv.URL, TokenFile: token}, Now: func() time.Time { return now }}
	stored := make([]repository.StoredObject, objects)
	for i := range stored {
		oid := fmt.Sprintf("%032x", i)
		stored[i] = repository.StoredObject{ID: oid, Parts: []repository.ObjectPart{{Name: repository.ObjectPartName(oid, 0), VersionID: fmt.Sprintf("v%d", i)}}}
	}
	base := liveHeap()
	most := uint64(0)
	g := j.newPartGrants(t.Context(), "point", stored)
	for i, o := range stored {
		if _, _, err := g.grant(t.Context(), o, 0); err != nil {
			t.Fatal(err)
		}
		if i%5000 == 4999 {
			if used := liveHeap(); used > base && used-base > most {
				most = used - base
			}
		}
	}
	runtime.KeepAlive(g)
	runtime.KeepAlive(stored)
	return most
}

// A restore's read grants hold what the parts it reads next need, not a grant of every part it read: its memory does
// not grow with the chunks it serves, so a point of many chunks restores within the fetch's memory.
func TestARestoresReadGrantsDoNotGrowWithThePartsItRead(t *testing.T) {
	if testing.Short() {
		t.Skip("reads 120,000 parts")
	}
	small, large := grantsPeak(t, 20_000), grantsPeak(t, 100_000)
	perPart := (large - min(small, large)) / 80_000
	t.Logf("a restore's read grants peaked %d KiB above the point's objects for 20,000 parts and %d KiB for 100,000: %d bytes a part",
		small>>10, large>>10, perPart)
	if perPart > 200 {
		t.Fatalf("a restore holds %d bytes of grants a part it read", perPart)
	}
}
