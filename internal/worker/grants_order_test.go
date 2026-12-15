package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A directory download reads its files in path order, which is not the order of the index's chunks: a restore asks
// the broker for the grants of the chunks it reads next, in the order it reads them, a batch per call, and asks for
// the next batch while the reads still hold grants, so its reads do not wait on a slow broker beyond the first batch.
func TestARestoreFetchesItsGrantsInTheOrderItReadsTheChunks(t *testing.T) {
	if testing.Short() || raceDetector {
		t.Skip("reads thousands of chunks against a store and a broker that answer after a delay")
	}
	const files, storeDelay, brokerDelay = 2000, 50 * time.Millisecond, 200 * time.Millisecond
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	objs := &objectServer{Server: nil, parts: map[string][]byte{}, delay: storeDelay}
	objs.Server = httptest.NewServer(objs)
	t.Cleanup(objs.Close)
	// the seal chunked the directory's files in another order than their paths': the index's chunk k belongs to
	// file order[k]
	x := &repository.ChunkIndex{Chunker: repository.ChunkerName, Directories: []string{"dir"}}
	order := rand.New(rand.NewPCG(3, 4)).Perm(files)
	x.Files = make([]repository.ChunkedFile, files)
	for k, f := range order {
		data := fmt.Appendf(nil, "file %05d of the directory", f)
		sealed, err := repository.Seal(data, []age.Recipient{id.Recipient()})
		if err != nil {
			t.Fatal(err)
		}
		oid := fmt.Sprintf("%032x", k)
		name := repository.ObjectPartName(oid, 0)
		objs.parts[name] = sealed
		sum := sha256.Sum256(data)
		x.Chunks = append(x.Chunks, repository.Chunk{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
			Compression: repository.CompressionNone, StoredSize: int64(len(data)), StoredSHA256: hex.EncodeToString(sum[:]), ID: oid,
			Parts: []repository.ObjectPart{{Name: name, VersionID: "v1", Size: int64(len(sealed)), SHA256: store.Checksum(sealed)}}})
		x.Files[f] = repository.ChunkedFile{Path: fmt.Sprintf("dir/%05d", f), Size: int64(len(data)),
			Digest: fmt.Sprintf("sha256:%x", sum), Chunks: []int{k}}
	}
	var calls, parts atomic.Int64
	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req broker.Objects
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Objects) > broker.MaxObjects {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		calls.Add(1)
		parts.Add(int64(len(req.Objects)))
		time.Sleep(brokerDelay)
		answer := broker.ObjectsAnswer{Identity: id.String(), Grants: map[string]store.Grant{}}
		for _, ref := range req.Objects {
			answer.Grants[ref.Name] = store.Grant{Method: http.MethodGet, URL: objs.URL + "/" + ref.Name, Expires: time.Now().Add(time.Hour)}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(brokerSrv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := &Job{Broker: &broker.Client{HTTP: brokerSrv.Client(), URL: brokerSrv.URL, TokenFile: token}, HTTP: &http.Client{},
		DataSet: "orders", Now: time.Now}
	d, err := repository.DirectoryDownload(x, "dir")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	stats := newReadStats(start)
	r := &chunkReader{job: j, point: "point", stats: stats}
	if n, err := r.serve(t.Context(), io.Discard, x, d); err != nil || n != d.Size {
		t.Fatalf("served %d of %d bytes: %v", n, d.Size, err)
	}
	took := time.Since(start)
	sum := stats.take(time.Now())
	waits := r.grantWaits.Load()
	t.Logf("%d reads took %s (%.0f reads/s): %d broker calls for %d parts, %d reads waited for a grant, grant wait p50 %s p90 %s",
		sum.Reads, took.Round(time.Millisecond), float64(sum.Reads)/took.Seconds(), calls.Load(), parts.Load(), waits,
		sum.GrantWait.P50, sum.GrantWait.P90)
	if want := int64((files + broker.MaxObjects - 1) / broker.MaxObjects); calls.Load() > want+1 || parts.Load() > int64(files)+broker.MaxObjects {
		t.Errorf("%d broker calls for %d parts, want about one call per %d reads (%d)", calls.Load(), parts.Load(), broker.MaxObjects, want)
	}
	// the first batch's call holds back the reads that start with it; every later batch arrives before it is needed
	if waits > 2*repository.ReadAheadChunks {
		t.Errorf("%d reads waited for a grant, want at most the first batch's %d", waits, 2*repository.ReadAheadChunks)
	}
}
