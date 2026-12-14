package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// chunksPerFile is how many chunks each file of a test checkpoint has: a snapshot repository's files are many and of
// all sizes, and its checkpoint's segments hold a few thousand files each.
const chunksPerFile = 4

// checkpointSegments are the plaintexts of the segments of an unfinished run's checkpoint of files files below
// repository, chunksPerFile chunks each, stored at run, as the segments are read back.
func checkpointSegments(t *testing.T, files int, run time.Time) [][]byte {
	t.Helper()
	hexOf := func(n int) string {
		b := make([]byte, n)
		_, _ = rand.Read(b)
		return hex.EncodeToString(b)
	}
	perSegment := segmentChunks / chunksPerFile
	var segments [][]byte
	for start := 0; start < files; start += perSegment {
		x := repository.ChunkIndex{Chunker: repository.ChunkerName, Chunks: []repository.Chunk{}, Files: []repository.ChunkedFile{}}
		for i := start; i < min(files, start+perSegment); i++ {
			f := repository.ChunkedFile{Path: fmt.Sprintf("repository/indices/%022d/0/__%022d", i/100, i), Size: chunksPerFile * 4096,
				Digest: "sha256:" + hexOf(32)}
			for range chunksPerFile {
				id := hexOf(16)
				x.Chunks = append(x.Chunks, repository.Chunk{
					SHA256: hexOf(32), Size: 4096, Compression: repository.CompressionZstd, StoredSize: 1024, StoredSHA256: hexOf(32), ID: id,
					Parts:    []repository.ObjectPart{{Name: repository.ObjectPartName(id, 0), VersionID: hexOf(16), Size: 1200, SHA256: hexOf(32)}},
					StoredAt: run,
				})
				f.Chunks = append(f.Chunks, len(x.Chunks)-1)
			}
			x.Files = append(x.Files, f)
		}
		raw, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		segments = append(segments, raw)
	}
	return segments
}

func liveHeap() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// resumePeak is the most live heap a capture that resumes from a checkpoint of files files holds above what the
// checkpoint's segment plaintexts take, before its first upload: from reading the segments, through the listing of the
// files it may carry and the first checkpoint segments, which take the resumed files, to carrying every file.
func resumePeak(t *testing.T, files int) uint64 {
	t.Helper()
	runStart := time.Now().UTC().Truncate(time.Second)
	segments := checkpointSegments(t, files, runStart.Add(-time.Hour))
	base := liveHeap()
	most := uint64(0)
	note := func() {
		if used := liveHeap(); used > base && used-base > most {
			most = used - base
		}
	}
	// as checkpointChunks reads them, one segment at a time
	merge := repository.NewCheckpointMerge()
	for _, raw := range segments {
		x, err := repository.ReadCheckpointSegment(raw)
		if err != nil {
			t.Fatal(err)
		}
		merge.Add(x)
		note()
	}
	r := reuse{checkpoint: merge.Index()}
	note()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	j := &Job{DataSet: "orders", Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	begin := broker.BeginAnswer{Run: repository.NewRun(runStart), ChunkKey: make([]byte, 32)}
	s, err := j.newChunkStore(t.Context(), begin, []age.Recipient{id.Recipient()}, r, repository.Compression{Algorithm: repository.CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	s.startCheckpoints(r.checkpoint)
	r = reuse{}
	written := 0
	s.checkpoints.upload = func(_ context.Context, _ string, body []byte) error {
		written++
		note()
		return nil
	}
	note()
	if err := s.writeCarryable(io.Discard, "repository"); err != nil {
		t.Fatal(err)
	}
	note()
	s.checkpoint(t.Context())
	if written == 0 {
		t.Fatal("the resumed files were not checkpointed")
	}
	note()
	for p, o := range s.offer {
		if _, err := s.carry(p, dirtar.File{Path: p, Size: o.file.Size, Digest: o.file.Digest}); err != nil {
			t.Fatal(err)
		}
	}
	note()
	runtime.KeepAlive(segments)
	runtime.KeepAlive(s)
	return most
}

// A capture that resumes from a checkpoint holds, per chunk of it, little more than the chunk's entry in the merged
// checkpoint and in the new point's index: it reads the checkpoint a segment at a time, keeps no further copy of its
// files or chunks, writes the listing of the files it may carry without holding it whole and writes the resumed files
// into its own checkpoint a segment at a time. So a checkpoint of many segments fits the stream server's memory.
func TestAResumedCapturesMemoryGrowsByLittleMoreThanTheIndexEntriesOfItsChunks(t *testing.T) {
	if testing.Short() {
		t.Skip("resumes from 400,000 chunks")
	}
	small, large := resumePeak(t, 20_000), resumePeak(t, 100_000)
	perChunk := (large - min(small, large)) / (80_000 * chunksPerFile)
	t.Logf("a resumed capture's live heap peaked %d MiB above its checkpoint's segments for 80,000 chunks and %d MiB for 400,000: %d bytes a chunk",
		small>>20, large>>20, perChunk)
	if perChunk > 1_000 {
		t.Fatalf("a resumed capture holds %d bytes a chunk of its checkpoint", perChunk)
	}
}
