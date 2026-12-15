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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"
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
	// Directory is a directory artifact's evidence, whose files Index holds; nil for one streamed file.
	Directory *procedure.Input `json:"directory,omitempty"`
	// Stored are the chunks the stream server uploaded for this stream; nil in a record of a server that counted none
	Stored *storedCount `json:"stored,omitempty"`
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
	if err := writeRecord(in.Records, streamRunFile, recordBytes(raw)); err != nil {
		return err
	}
	reused := j.reuseFor(ctx, begin.Run)
	store, err := j.newChunkStore(ctx, begin, recipients, reused, compression)
	if err != nil {
		return err
	}
	defer store.close()
	store.startCheckpoints(reused.checkpoint)
	serving, stop := context.WithCancel(ctx)
	defer stop()
	var mu sync.Mutex
	var broken error
	handle := func(ctx context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		rel := strings.TrimPrefix(req.Path, "/point/")
		if req.Direction == stream.Carryable {
			counted := &countingWriter{w: pipe}
			if err := store.writeCarryable(counted, rel); err != nil {
				return stream.Result{Error: err.Error()}
			}
			return stream.Result{Bytes: counted.n}
		}
		if req.Direction != stream.Capture {
			return stream.Result{Error: "the seal takes a capture step's standard output only"}
		}
		mu.Lock()
		defer mu.Unlock()
		chunks := len(store.out.index.Chunks)
		before := store.uploadedSoFar()
		var files []repository.ChunkedFile
		var dir *procedure.Input
		var err error
		if req.Directory {
			var listing []dirtar.File
			files, listing, err = store.directory(pipe, rel)
			dir = &procedure.Input{Path: req.Path, Bytes: dirtar.Size(listing), Digest: dirtar.ListingDigest(listing), Directory: true}
		} else {
			var f repository.ChunkedFile
			f, err = store.file(pipe, rel)
			files = []repository.ChunkedFile{f}
		}
		if drained := store.drain(); err == nil {
			err = drained
		}
		if req.Directory {
			// the files it stored whole, whether or not the stream ended well
			store.checkpoint(ctx)
		}
		if err == nil {
			after := store.uploadedSoFar()
			stored := storedCount{Chunks: after.Chunks - before.Chunks, Bytes: after.Bytes - before.Bytes}
			err = writeRecord(in.Records, rand.Text()+".json", recordOf(&store.out.index, files, dir, stored))
		}
		if err != nil {
			if store.failure() != nil {
				broken = err
				stop()
			}
			j.Log.Warn("a capture stream failed", "dataSet", j.DataSet, "backup", in.Backup, "path", req.Path, "error", err)
			return stream.Result{Error: err.Error(), Class: string(failure.ClassOf(err))}
		}
		j.Log.Info("a capture stream stored", "dataSet", j.DataSet, "backup", in.Backup, "path", req.Path, "files", len(files),
			"newChunks", len(store.out.index.Chunks)-chunks)
		if dir != nil {
			return stream.Result{Bytes: dir.Bytes, Digest: dir.Digest}
		}
		return stream.Result{Bytes: files[0].Size, Digest: files[0].Digest}
	}
	// the steps of a capture run one after the other: one stream at a time
	err = stream.Serve(serving, in.Streams, 1, handle)
	mu.Lock()
	defer mu.Unlock()
	return errors.Join(err, broken)
}

// recordOf writes the record of files of the store's index, one streamed file or a directory's: the files and the
// chunks they name, numbered anew, dir, the directory's evidence, for a directory, and the chunks the stream stored. It writes the JSON of a
// streamRecord a chunk and a file at a time, without holding the record.
func recordOf(x *repository.ChunkIndex, files []repository.ChunkedFile, dir *procedure.Input, stored storedCount) func(io.Writer) error {
	return func(w io.Writer) error {
		if _, err := io.WriteString(w, `{"index":`); err != nil {
			return err
		}
		if err := repository.WriteSubIndex(w, x, files); err != nil {
			return err
		}
		if dir != nil {
			raw, err := json.Marshal(dir)
			if err != nil {
				return err
			}
			if _, err := io.WriteString(w, `,"directory":`+string(raw)); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(stored)
		if err != nil {
			return err
		}
		_, err = io.WriteString(w, `,"stored":`+string(raw)+"}")
		return err
	}
}

// writeRecord writes a file of the record directory whole, as body writes it: under a temporary name first.
func writeRecord(dir, name string, body func(io.Writer) error) error {
	tmp := filepath.Join(dir, "."+name+"."+rand.Text())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	err = body(f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, name))
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// recordBytes writes raw as a record's body.
func recordBytes(raw []byte) func(io.Writer) error {
	return func(w io.Writer) error {
		_, err := w.Write(raw)
		return err
	}
}

// streamRecords are the records of a capture's stream server in dir: the run it began, or none when no capture step
// streamed, and each stream's file.
func streamRecords(dir string) (*streamRun, []streamRecord, error) {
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
	var records []streamRecord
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
		if err := r.Index.Validate(); err != nil || r.Index.Chunker != repository.ChunkerName || (r.Directory == nil && len(r.Index.Files) != 1) {
			return nil, nil, fmt.Errorf("the stream record %s is no file's index: %v", e.Name(), err)
		}
		if r.Directory != nil {
			dir, ok := strings.CutPrefix(r.Directory.Path, "/point/")
			if !ok || !r.Directory.Directory || slices.ContainsFunc(r.Index.Files, func(f repository.ChunkedFile) bool { return !strings.HasPrefix(f.Path, dir+"/") }) {
				return nil, nil, fmt.Errorf("the stream record %s is no directory's index", e.Name())
			}
		}
		records = append(records, r)
	}
	return &run, records, nil
}

// adopt adds a stream record's files and chunks to the store's index, each chunk once, and its evidence: the one
// file's, or the directory's.
func (s *chunkStore) adopt(r streamRecord) {
	for _, src := range r.Index.Files {
		s.out.index.Files = append(s.out.index.Files, s.reference(r.Index, src))
	}
	if r.Directory != nil {
		s.out.index.Directories = append(s.out.index.Directories, strings.TrimPrefix(r.Directory.Path, "/point/"))
		s.out.evidence = append(s.out.evidence, *r.Directory)
		return
	}
	f := r.Index.Files[0]
	s.out.evidence = append(s.out.evidence, procedure.Input{Path: "/point/" + f.Path, Bytes: f.Size, Digest: f.Digest})
}

// reference adds the chunks of src, a file of the index x, to the store's index, each chunk once, and answers the
// file as the store's index numbers them.
func (s *chunkStore) reference(x repository.ChunkIndex, src repository.ChunkedFile) repository.ChunkedFile {
	f := repository.ChunkedFile{Path: src.Path, Size: src.Size, Digest: src.Digest, Chunks: make([]int, 0, len(src.Chunks))}
	for _, n := range src.Chunks {
		c := x.Chunks[n]
		k, ok := s.place[c.SHA256]
		if !ok {
			k = s.add(c)
			s.place[c.SHA256] = k
		}
		f.Chunks = append(f.Chunks, k)
	}
	return f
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
	stats := newReadStats(time.Now())
	chunks := &chunkReader{job: j, point: point, stats: stats}
	summarizing, stopSummary := context.WithCancel(ctx)
	summarized := make(chan struct{})
	go func() {
		defer close(summarized)
		j.logReads(summarizing, point, stats, j.readSummaryEvery())
	}()
	defer func() {
		stopSummary()
		<-summarized
	}()
	handle := func(ctx context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		if req.Direction == stream.Listing {
			return serveListing(pipe, x, strings.TrimPrefix(req.Path, "/point/"))
		}
		if req.Direction != stream.Restore {
			return stream.Result{Error: "the fetch gives the point's artifacts and their listings only"}
		}
		var d *repository.Download
		var err error
		if req.Directory {
			d, err = repository.DirectoryDownload(x, strings.TrimPrefix(req.Path, "/point/"))
		} else {
			d, err = repository.FileDownload(x, strings.TrimPrefix(req.Path, "/point/"))
		}
		if err != nil {
			return stream.Result{Error: err.Error(), Class: string(failure.VerifyMismatch)}
		}
		started := time.Now()
		n, err := chunks.serve(ctx, pipe, x, d)
		if err != nil {
			j.Log.Warn("a restore stream ended", "dataSet", j.DataSet, "point", point, "path", req.Path, "bytes", n, "error", err)
			return stream.Result{Bytes: n, Error: err.Error(), Class: string(failure.ClassOf(err))}
		}
		j.Log.Info("a restore stream served", "dataSet", j.DataSet, "point", point, "path", req.Path, "bytes", n, "seconds", time.Since(started).Seconds())
		return stream.Result{Bytes: n, Digest: d.Digest}
	}
	return stream.Serve(ctx, streams, RestoreServerParallel, handle)
}

// serveListing writes the listing of the point's directory artifact at dir (dirtar.Listing), as the point's index
// records its files, to w; the step that reads the artifact checks it against the point's record before its program
// may use it.
func serveListing(w io.Writer, x *repository.ChunkIndex, dir string) stream.Result {
	files, err := repository.DirectoryFiles(x, dir)
	if err != nil {
		return stream.Result{Error: err.Error(), Class: string(failure.VerifyMismatch)}
	}
	raw, err := json.Marshal(dirtar.Listing{Files: files})
	if err != nil {
		return stream.Result{Error: err.Error()}
	}
	c := stream.NewCounter()
	if _, err := io.MultiWriter(w, c).Write(raw); err != nil {
		return stream.Result{Bytes: c.Bytes(), Error: err.Error()}
	}
	return c.Result()
}
