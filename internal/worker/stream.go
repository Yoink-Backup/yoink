package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/stream"
)

// A capture's artifacts never lie on the run volume: a stream server of the seal's account runs beside the capture
// steps (ServeCapture) and cuts each capture step's standard output into chunks while the step writes it, stores the
// chunks the run holds no copy of yet, encrypted, in the objects repository, and keeps a record of the file and its
// chunks in a directory of the run volume that no step mounts. The pipe between them holds a pipe buffer, the chunker
// one largest chunk twice and each object worker a batch and its sealed copy, so a slow repository holds the step back
// instead of filling memory or the volume. The seal that follows (Seal) takes the records whose file its step reported,
// and the files the steps wrote into /point themselves, into the point's chunk index and writes the manifest: a record
// of a stream whose step failed is never part of a point.

// StreamInput is a capture's stream server's: its Backup, the directory the steps ask in, the directory of its records
// and how it compresses the chunks.
type StreamInput struct {
	Backup      string
	Streams     string
	Records     string
	Compression repository.Compression
}

// streamRun is what a capture's stream server began, which its seal continues: the run and the compression.
type streamRun struct {
	Run         string                 `json:"run"`
	Compression repository.Compression `json:"compression"`
}

// streamRunFile is the record of the run a capture's stream server began.
const streamRunFile = "run.json"

// streamRecord is what a capture's stream server stored of one stream: an index of the one file and its chunks.
type streamRecord struct {
	Index repository.ChunkIndex `json:"index"`
}

// ServeCapture serves the capture steps' streams of a Backup until ctx ends, which ends it without failure. A failure
// of the repository ends it with that failure, which fails the Backup: no stream after it could be stored.
func (j *Job) ServeCapture(ctx context.Context, in StreamInput) error {
	if in.Backup == "" || in.Streams == "" || in.Records == "" {
		return errors.New("a capture's stream server needs its Backup, its stream directory and its record directory")
	}
	compression := in.Compression
	if compression.Algorithm == "" {
		compression = repository.DefaultCompression
	}
	if err := compression.Validate(); err != nil {
		return err
	}
	var begin broker.BeginAnswer
	if err := j.Broker.Post(ctx, "/v1/begin", broker.Begin{DataSet: j.DataSet, Kind: api.KindBackup, DataSetKind: repository.KindProcedure, Backup: in.Backup}, &begin, answerLimit); err != nil {
		return err
	}
	recipients, err := repository.ParseRecipients(begin.Recipients)
	if err != nil {
		return at("begin", err)
	}
	raw, err := json.Marshal(streamRun{Run: begin.Run, Compression: compression})
	if err != nil {
		return err
	}
	if err := writeRecord(in.Records, streamRunFile, raw); err != nil {
		return err
	}
	previous, err := j.previousChunks(ctx)
	if err != nil {
		j.Log.Warn("the newest point's chunk index is unreadable: every chunk is stored again", "dataSet", j.DataSet, "error", err)
	}
	store, err := j.newChunkStore(ctx, begin, recipients, previous, compression)
	if err != nil {
		return err
	}
	defer store.close()
	serving, stop := context.WithCancel(ctx)
	defer stop()
	var mu sync.Mutex
	var broken error
	handle := func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		if req.Direction != stream.Capture {
			return stream.Result{Error: "the seal takes a capture step's standard output only"}
		}
		mu.Lock()
		defer mu.Unlock()
		rel := strings.TrimPrefix(req.Path, "/point/")
		chunks := len(store.out.index.Chunks)
		f, err := store.file(pipe, rel)
		if drained := store.drain(); err == nil {
			err = drained
		}
		if err == nil {
			err = writeRecord(in.Records, rand.Text()+".json", recordOf(store.out.index, f))
		}
		if err != nil {
			if store.failure() != nil {
				broken = err
				stop()
			}
			j.Log.Warn("a capture stream failed", "dataSet", j.DataSet, "backup", in.Backup, "path", req.Path, "error", err)
			return stream.Result{Error: err.Error(), Class: string(failure.ClassOf(err))}
		}
		j.Log.Info("a capture stream stored", "dataSet", j.DataSet, "backup", in.Backup, "path", req.Path, "bytes", f.Size,
			"chunks", len(f.Chunks), "newChunks", len(store.out.index.Chunks)-chunks)
		return stream.Result{Bytes: f.Size, Digest: f.Digest}
	}
	// the steps of a capture run one after the other: one stream at a time
	err = stream.Serve(serving, in.Streams, 1, handle)
	mu.Lock()
	defer mu.Unlock()
	return errors.Join(err, broken)
}

// recordOf is the record of one file of the store's index: the file and the chunks it names, numbered anew.
func recordOf(x repository.ChunkIndex, f repository.ChunkedFile) []byte {
	r := streamRecord{Index: repository.ChunkIndex{Chunker: x.Chunker, Chunks: []repository.Chunk{}, Files: []repository.ChunkedFile{{Path: f.Path, Size: f.Size, Digest: f.Digest, Chunks: []int{}}}}}
	place := map[int]int{}
	for _, n := range f.Chunks {
		k, ok := place[n]
		if !ok {
			k = len(r.Index.Chunks)
			place[n] = k
			r.Index.Chunks = append(r.Index.Chunks, x.Chunks[n])
		}
		r.Index.Files[0].Chunks = append(r.Index.Files[0].Chunks, k)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		panic(fmt.Sprintf("a stream record: %v", err))
	}
	return raw
}

// writeRecord writes a file of the record directory whole: under a temporary name first.
func writeRecord(dir, name string, body []byte) error {
	tmp := filepath.Join(dir, "."+name+"."+rand.Text())
	if err := os.WriteFile(tmp, body, 0o640); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// streamRecords are the records of a capture's stream server in dir: the run it began, or none when no capture step
// streamed, and each stream's file.
func streamRecords(dir string) (*streamRun, []repository.ChunkIndex, error) {
	if dir == "" {
		return nil, nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, streamRunFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var run streamRun
	if err := json.Unmarshal(raw, &run); err != nil {
		return nil, nil, fmt.Errorf("the stream server's run: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	var records []repository.ChunkIndex
	for _, e := range entries {
		if e.Name() == streamRunFile || strings.HasPrefix(e.Name(), ".") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, nil, err
		}
		var r streamRecord
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, nil, fmt.Errorf("the stream record %s: %w", e.Name(), err)
		}
		if err := r.Index.Validate(); err != nil || len(r.Index.Files) != 1 || r.Index.Chunker != repository.ChunkerName {
			return nil, nil, fmt.Errorf("the stream record %s is no file's index: %v", e.Name(), err)
		}
		records = append(records, r.Index)
	}
	return &run, records, nil
}

// adopt adds a stream record's file and chunks to the store's index, each chunk once.
func (s *chunkStore) adopt(r repository.ChunkIndex) {
	src := r.Files[0]
	f := repository.ChunkedFile{Path: src.Path, Size: src.Size, Digest: src.Digest, Chunks: make([]int, 0, len(src.Chunks))}
	for _, n := range src.Chunks {
		c := r.Chunks[n]
		k, ok := s.place[c.SHA256]
		if !ok {
			k = s.add(c)
			s.place[c.SHA256] = k
		}
		f.Chunks = append(f.Chunks, k)
	}
	s.out.index.Files = append(s.out.index.Files, f)
}

// RestoreServerParallel is how many of a Restore's streams its fetch serves at once: each holds a few chunks.
const RestoreServerParallel = 2

// ServeRestore serves the artifacts of a fetched point to a Restore's steps until ctx ends, which ends it without
// failure: each stream is one file of the point, its chunks read from the repository a few ahead, each checked against
// the point's index before it reaches the step, and the whole file against its SHA-256 before its last bytes do.
func (j *Job) ServeRestore(ctx context.Context, point, streams string) error {
	if point == "" || streams == "" {
		return errors.New("a restore's stream server needs the point and its stream directory")
	}
	_, contents, err := j.pointContents(ctx, point)
	if err != nil {
		return err
	}
	x := contents.Index
	chunks := &chunkReader{job: j, point: point}
	handle := func(ctx context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		if req.Direction != stream.Restore {
			return stream.Result{Error: "the fetch gives the point's artifacts only"}
		}
		d, err := repository.FileDownload(x, strings.TrimPrefix(req.Path, "/point/"))
		if err != nil {
			return stream.Result{Error: err.Error(), Class: string(failure.VerifyMismatch)}
		}
		started := time.Now()
		n, err := d.WriteRange(ctx, pipe, x, chunks.read, 0, d.Size)
		if err != nil {
			j.Log.Warn("a restore stream ended", "dataSet", j.DataSet, "point", point, "path", req.Path, "bytes", n, "error", err)
			return stream.Result{Bytes: n, Error: err.Error(), Class: string(failure.ClassOf(err))}
		}
		j.Log.Info("a restore stream served", "dataSet", j.DataSet, "point", point, "path", req.Path, "bytes", n, "seconds", time.Since(started).Seconds())
		return stream.Result{Bytes: n, Digest: d.Digest}
	}
	return stream.Serve(ctx, streams, RestoreServerParallel, handle)
}
