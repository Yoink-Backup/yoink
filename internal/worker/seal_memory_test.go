package worker

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"runtime"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// sealPeak is the most live heap a seal holds above what it started with, for a point whose one directory artifact
// streamed and carried files files of chunksPerFile chunks each from a checkpoint of the same files: from reading the
// stream server's record, through storing the point's files, to its chunk index's archive entry and references.
func sealPeak(t *testing.T, files int) uint64 {
	t.Helper()
	runStart := time.Now().UTC().Truncate(time.Second)
	run := repository.NewRun(runStart)
	records := t.TempDir()
	// the stream server's record, as it writes it, and the checkpoint the seal would read again
	written := func() *repository.ChunkIndex {
		merge := repository.NewCheckpointMerge()
		for _, raw := range checkpointSegments(t, files, runStart.Add(-time.Hour)) {
			x, err := repository.ReadCheckpointSegment(raw)
			if err != nil {
				t.Fatal(err)
			}
			merge.Add(x)
		}
		return merge.Index()
	}
	x := written()
	dir := &procedure.Input{Path: "/point/repository", Bytes: 1, Digest: "sha256:" + string(make([]byte, 0)), Directory: true}
	if err := writeRecord(records, "repository.json", recordOf(x, x.Files, dir, storedCount{Chunks: 1, Bytes: 1024})); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(streamRun{Run: run, Compression: repository.Compression{Algorithm: repository.CompressionNone}})
	if err := os.WriteFile(records+"/"+streamRunFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	x = nil
	base := liveHeap()
	most := uint64(0)
	note := func() {
		if used := liveHeap(); used > base && used-base > most {
			most = used - base
		}
	}
	_, adopted, err := streamRecords(records)
	if err != nil {
		t.Fatal(err)
	}
	note()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	j := &Job{DataSet: "orders", Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	begin := broker.BeginAnswer{Run: run, ChunkKey: make([]byte, 32)}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	r := sealReuse(false, func() reuse { return reuse{checkpoint: written()} })
	note()
	stored, err := j.storeChunks(t.Context(), begin, []age.Recipient{id.Recipient()}, root, nil, nil, nil, adopted, r,
		repository.Compression{Algorithm: repository.CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	adopted, r = nil, reuse{}
	note()
	entry, err := chunkIndexEntry(&stored.index)
	if err != nil {
		t.Fatal(err)
	}
	note()
	if err := entry.write(io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, _, err := chunkReferences(stored.index.Chunks); err != nil {
		t.Fatal(err)
	}
	note()
	runtime.KeepAlive(stored)
	return most
}

// A seal of a streamed directory artifact holds, per chunk of its point, little more than the chunk's entry in the
// stream server's record and in the point's index: it reads no earlier index it would only count reused chunks with,
// and writes the point's index into its archive without holding its bytes.
func TestASealsMemoryGrowsByLittleMoreThanTheIndexEntriesOfItsChunks(t *testing.T) {
	if testing.Short() {
		t.Skip("seals 400,000 chunks")
	}
	small, large := sealPeak(t, 20_000), sealPeak(t, 100_000)
	perChunk := (large - min(small, large)) / (80_000 * chunksPerFile)
	t.Logf("a seal's live heap peaked %d MiB above its start for 80,000 chunks and %d MiB for 400,000: %d bytes a chunk", small>>20, large>>20, perChunk)
	if perChunk > 900 {
		t.Fatalf("a seal holds %d bytes a chunk of its point", perChunk)
	}
}

// A seal counts what its run stored by the counts its stream records carry, and by the earlier indexes for a record of
// a server that counted nothing: a chunk of the checkpoint was reused, any other one stored.
func TestASealCountsTheStoredChunksOfCountedAndUncountedRecords(t *testing.T) {
	runStart := time.Now().UTC().Truncate(time.Second)
	merge := repository.NewCheckpointMerge()
	for _, raw := range checkpointSegments(t, 10, runStart.Add(-time.Hour)) {
		x, err := repository.ReadCheckpointSegment(raw)
		if err != nil {
			t.Fatal(err)
		}
		merge.Add(x)
	}
	x := merge.Index()
	// the record carries the checkpoint's files but the first, which the stream stored again in a new chunk
	record := streamRecord{Index: repository.SubIndex(x, x.Files)}
	record.Index.Chunks[0].ID = "0123456789abcdef0123456789abcdef"
	record.Index.Chunks[0].Parts[0].Name = repository.ObjectPartName(record.Index.Chunks[0].ID, 0)
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	j := &Job{DataSet: "orders", Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	begin := broker.BeginAnswer{Run: repository.NewRun(runStart), ChunkKey: make([]byte, 32)}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for name, c := range map[string]struct {
		stored *storedCount
		r      reuse
		want   int
	}{
		"counted":   {&storedCount{Chunks: 3, Bytes: 3072}, reuse{}, 3},
		"uncounted": {nil, reuse{checkpoint: x}, 1},
	} {
		rec := record
		rec.Stored = c.stored
		stored, err := j.storeChunks(t.Context(), begin, []age.Recipient{id.Recipient()}, root, nil, nil, nil, []streamRecord{rec}, c.r,
			repository.Compression{Algorithm: repository.CompressionNone})
		if err != nil {
			t.Fatal(err)
		}
		if stored.stored != c.want {
			t.Errorf("%s: %d chunks stored, want %d", name, stored.stored, c.want)
		}
	}
}
