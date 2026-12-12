package worker_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// dumpLike is a file like a database dump: rows of text with random values, which compress about threefold.
func dumpLike(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed))
	var b bytes.Buffer
	for b.Len() < n {
		fmt.Fprintf(&b, "%d\torder-%08x\t%d.%02d\tshipped\n", r.Uint32(), r.Uint32(), r.IntN(10000), r.IntN(100))
	}
	return b.Bytes()[:n]
}

// clock moves a second on at every reading, so every seal begins a run of its own.
func runClock() func() time.Time {
	var mu sync.Mutex
	t := time.Now().UTC()
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		t = t.Add(time.Second)
		return t
	}
}

func sealAgain(t *testing.T, p *platform, point string, c repository.Compression) (worker.Sealed, *repository.Manifest) {
	t.Helper()
	job := p.job(t, "web-app-seal")
	job.DataSet = "orders"
	sealed, err := job.Seal(context.Background(), worker.SealInput{Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`), Compression: c})
	if err != nil {
		t.Fatal(err)
	}
	d := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "orders"}
	dir, _ := d.BackupDir(sealed.Run)
	m, err := repository.ReadManifest(p.srv.Object(siteABackups, dir+repository.ManifestName).Body)
	if err != nil {
		t.Fatal(err)
	}
	return sealed, m
}

func storedObjects(p *platform) int {
	n := 0
	for _, k := range p.srv.Keys(siteAObjects) {
		if strings.HasSuffix(k, ".age") {
			n++
		}
	}
	return n
}

func TestASealStoresOnlyTheChunksItsDataSetsNewestPointLacks(t *testing.T) {
	p, point := sealPlatform(t)
	p.server.Now = runClock()
	dump := dumpLike(1, 9<<20)
	if err := os.WriteFile(filepath.Join(point, "database.dump"), dump, 0o600); err != nil {
		t.Fatal(err)
	}
	_, first := sealAgain(t, p, point, repository.DefaultCompression)
	stored := storedObjects(p)
	if stored < 5 || first.Checks["chunksStored"] != fmt.Sprint(stored) || first.Checks["chunkBytes"] != fmt.Sprint(len(dump)+len(`{"serverMajor":"17"}`)) {
		t.Fatalf("the first seal stored %d chunks: %v", stored, first.Checks)
	}
	var storedBytes int64
	if _, err := fmt.Sscan(first.Checks["storedBytes"], &storedBytes); err != nil || storedBytes == 0 || storedBytes > int64(len(dump))/2 {
		t.Fatalf("the chunks were not compressed: %d of %d bytes", storedBytes, len(dump))
	}

	// the same files again: every chunk is referenced, none stored
	_, second := sealAgain(t, p, point, repository.DefaultCompression)
	if storedObjects(p) != stored || second.Checks["chunksStored"] != "0" || len(second.References) != len(first.References) {
		t.Fatalf("an unchanged point stored chunks again: %v", second.Checks)
	}

	// a changed row stores about one chunk; a fetch puts the changed file back
	dump[4<<20] ^= 0xff
	if err := os.WriteFile(filepath.Join(point, "database.dump"), dump, 0o600); err != nil {
		t.Fatal(err)
	}
	third, m := sealAgain(t, p, point, repository.Compression{Algorithm: repository.CompressionNone})
	if fresh := storedObjects(p) - stored; fresh < 1 || fresh > 2 || m.Checks["compression"] != "none" {
		t.Fatalf("one changed byte stored %d chunks, %v", fresh, m.Checks)
	}
	p.server.Reviewer = reviewer{"web-app-fetch": "web-app/yoink-fetch"}
	p.server.Fetchable = restorable{"web-app/orders/" + third.Point: true}
	job := p.job(t, "web-app-fetch")
	job.DataSet = "orders"
	dir := t.TempDir()
	if _, err := job.Fetch(context.Background(), worker.FetchInput{Point: third.Point, Dir: dir, Out: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "database.dump")); !bytes.Equal(got, dump) {
		t.Fatal("the fetch did not reassemble the changed file")
	}
}

func TestAFetchRefusesAChunkThatDiffersFromTheIndex(t *testing.T) {
	p, sealed, _ := sealedPoint(t)
	for _, k := range p.srv.Keys(siteAObjects) {
		o := p.srv.Object(siteAObjects, k)
		o.Body[len(o.Body)-1] ^= 1
		break
	}
	job := p.job(t, "web-app-fetch")
	job.DataSet = "orders"
	if _, err := job.Fetch(context.Background(), worker.FetchInput{Point: sealed.Point, Dir: t.TempDir(), Out: t.TempDir()}); err == nil {
		t.Fatal("fetched a point whose chunk was changed")
	}
}

// countingReviewer and countingSealable count the broker's calls of the API server.
type countingReviewer struct {
	reviewer
	calls *atomic.Int64
}

func (c countingReviewer) Review(ctx context.Context, token string) (string, string, error) {
	c.calls.Add(1)
	return c.reviewer.Review(ctx, token)
}

type countingSealable struct {
	captured
	calls *atomic.Int64
}

func (c countingSealable) Sealable(ctx context.Context, namespace, dataSet, backup string) error {
	c.calls.Add(1)
	return c.captured.Sealable(ctx, namespace, dataSet, backup)
}

func TestASealOfManyChunksAsksTheAPIServerOnlyOnceAWhile(t *testing.T) {
	p, point := sealPlatform(t)
	if err := os.WriteFile(filepath.Join(point, "database.dump"), dumpLike(3, 12<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	var reviews, checks atomic.Int64
	p.server.Reviewer = countingReviewer{p.server.Reviewer.(reviewer), &reviews}
	p.server.Sealable = countingSealable{p.server.Sealable.(captured), &checks}
	_, m := sealAgain(t, p, point, repository.DefaultCompression)
	p.grantMu.Lock()
	batches := p.calls["/v1/uploads"]
	p.grantMu.Unlock()
	if stored, _ := strconv.Atoi(m.Checks["chunksStored"]); stored < 8 || reviews.Load() > 2 || checks.Load() > 2 || batches > 2 || batches == 0 {
		t.Fatalf("%d chunks took %d token reviews, %d run checks and %d batches of grants", stored, reviews.Load(), checks.Load(), batches)
	}
}

// A seal that cannot read its data set's newest point, here one its broker's restore master no longer opens, warns with
// the reason the read failed, not with a claim about the archive's layout.
func TestASealNamesWhyTheNewestPointsChunkIndexIsUnreadable(t *testing.T) {
	p, point := sealPlatform(t)
	p.server.Now = runClock()
	sealAgain(t, p, point, repository.DefaultCompression)
	master := make([]byte, 32)
	master[0] = 1
	if err := os.WriteFile(p.server.Config.MasterFile, []byte(base64.RawURLEncoding.EncodeToString(master)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	job := p.job(t, "web-app-seal")
	job.Log = slog.New(slog.NewTextHandler(&logs, nil))
	if _, err := job.Seal(context.Background(), worker.SealInput{Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`)}); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); !strings.Contains(out, "chunk index is unreadable") || !strings.Contains(out, "decrypt") || strings.Contains(out, "does not start with its catalog") {
		t.Fatalf("the warning does not name the failed decryption: %s", out)
	}
}
