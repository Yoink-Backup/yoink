package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A seal cuts every file of the point into content-defined chunks (repository/chunker.go), compresses each chunk on its
// own and stores it, encrypted, in the objects repository, unless this point, the data set's newest point or the
// checkpoint of an unfinished run after it holds it already in a copy it may reuse (repository/chunks.go). The point's
// archive holds the chunk index instead of the files.

// chunked is what a seal stored of the point's files: the chunk index, each file's evidence and the counts its manifest
// records.
type chunked struct {
	index    repository.ChunkIndex
	evidence []procedure.Input
	stored   int
	// storedBytes are the stored chunks' plaintext bytes after compression; fileBytes are the files' own
	storedBytes, fileBytes int64
}

// storeChunks stores a seal's files: first the streamed artifacts the stream server stored already (adopted), then
// every file of root, in the order given, each checked against its step's report where a step made one, and the files
// below each of directories (directory artifacts a local capture wrote into root, by path below /point) together
// against the directory's report.
func (j *Job) storeChunks(ctx context.Context, begin broker.BeginAnswer, recipients []age.Recipient, root *os.Root, files []string,
	expected map[string]procedure.Input, directories map[string]procedure.Input, adopted []streamRecord, r reuse,
	compression repository.Compression) (chunked, error) {
	inDirectories := map[string][]dirtar.File{}
	s, err := j.newChunkStore(ctx, begin, recipients, r, compression)
	if err != nil {
		return chunked{}, err
	}
	defer s.close()
	for _, r := range adopted {
		s.adopt(r)
	}
	for _, rel := range files {
		f, err := root.Open(rel)
		if err != nil {
			return chunked{}, at("chunks", err)
		}
		stored, err := s.file(f, rel)
		f.Close()
		if err != nil {
			return chunked{}, err
		}
		if want, ok := expected[rel]; ok && (stored.Size != want.Bytes || stored.Digest != want.Digest) {
			return chunked{}, step{"evidence", fmt.Errorf("%s differs from what its step reported", want.Path)}
		}
		s.out.index.Files = append(s.out.index.Files, stored)
		if dir, ok := directoryOf(rel, directories); ok {
			// a file of a directory artifact a local capture wrote into the point: the directory's evidence names it
			inDirectories[dir] = append(inDirectories[dir], dirtar.File{Path: strings.TrimPrefix(rel, dir+"/"), Size: stored.Size, Digest: stored.Digest})
			continue
		}
		s.out.evidence = append(s.out.evidence, procedure.Input{Path: "/point/" + rel, Bytes: stored.Size, Digest: stored.Digest})
	}
	for _, dir := range slices.Sorted(maps.Keys(directories)) {
		want, files := directories[dir], inDirectories[dir]
		if dirtar.Size(files) != want.Bytes || dirtar.ListingDigest(files) != want.Digest {
			return chunked{}, step{"evidence", fmt.Errorf("%s differs from what its step reported", want.Path)}
		}
		s.out.index.Directories = append(s.out.index.Directories, dir)
		s.out.evidence = append(s.out.evidence, want)
	}
	if err := s.drain(); err != nil {
		return chunked{}, err
	}
	for _, c := range s.out.index.Chunks {
		s.out.fileBytes += c.Size
	}
	// what the run stored itself: the chunks its stream server uploaded, which each record counts, and those the seal
	// uploaded; a record of a server that counted nothing has the seal tell them by the earlier indexes (r)
	counted := true
	stored := s.uploadedSoFar()
	for _, a := range adopted {
		if a.Stored == nil {
			counted = false
			break
		}
		stored.Chunks += a.Stored.Chunks
		stored.Bytes += a.Stored.Bytes
	}
	if !counted {
		reused := map[string]bool{}
		for _, x := range []*repository.ChunkIndex{r.point, r.checkpoint} {
			if x != nil {
				for _, c := range x.Chunks {
					reused[c.ID] = true
				}
			}
		}
		stored = storedCount{}
		for _, c := range s.out.index.Chunks {
			if !reused[c.ID] {
				stored.Chunks++
				stored.Bytes += c.StoredSize
			}
		}
	}
	s.out.stored, s.out.storedBytes = stored.Chunks, stored.Bytes
	return *s.out, nil
}

// directoryOf is the directory of directories that holds the point's file rel.
func directoryOf(rel string, directories map[string]procedure.Input) (string, bool) {
	for dir := range directories {
		if strings.HasPrefix(rel, dir+"/") {
			return dir, true
		}
	}
	return "", false
}

// newChunkStore starts the chunk store of a seal's run: it may reuse the chunks of the data set's newest point and of
// the checkpoint after it (r) whose stored copies stay locked beyond the run's retention, and a directory's capture
// may carry their files whose every chunk is such a copy (directory.go).
func (j *Job) newChunkStore(ctx context.Context, begin broker.BeginAnswer, recipients []age.Recipient, r reuse,
	compression repository.Compression) (*chunkStore, error) {
	if len(begin.ChunkKey) == 0 {
		return nil, at("chunks", errors.New("the broker named no chunker key"))
	}
	runStart, err := repository.RunTime(begin.Run)
	if err != nil {
		return nil, at("chunks", err)
	}
	out := &chunked{index: repository.ChunkIndex{Chunker: repository.ChunkerName, Chunks: []repository.Chunk{}, Files: []repository.ChunkedFile{}}}
	s := &chunkStore{job: j, begin: begin, recipients: recipients, compression: compression, runStart: runStart,
		held: map[string]*repository.Chunk{}, offer: map[string]offered{}, place: map[string]int{}, out: out}
	// the checkpoint's after the point's: of a file both hold, the checkpoint's is the newer
	for _, x := range []*repository.ChunkIndex{r.point, r.checkpoint} {
		if x == nil || x.Chunker != repository.ChunkerName {
			continue
		}
		for i := range x.Chunks {
			if c := &x.Chunks[i]; c.Object().Reusable(runStart) {
				s.held[c.SHA256] = c
			}
		}
		for _, f := range x.Files {
			if s.reusable(x, f) {
				s.offer[f.Path] = offered{x, f}
			}
		}
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.slots = make(chan struct{}, j.objectWorkers())
	return s, nil
}

// drain hands the gathered batch to a worker and waits until every chunk queued so far is stored; it answers the
// store's first failure, after which it stores nothing more.
func (s *chunkStore) drain() error {
	err := s.flush()
	s.wg.Wait()
	if err := errors.Join(err, s.failure()); err != nil {
		return err
	}
	for _, c := range s.out.index.Chunks {
		if c.ID == "" {
			return at("chunks", errors.New("a chunk was not stored"))
		}
	}
	return nil
}

// close ends the store's workers.
func (s *chunkStore) close() {
	s.cancel()
	s.wg.Wait()
}

// chunkStore stores a seal's chunks on the Job's object workers, each holding one chunk and its sealed copy.
type chunkStore struct {
	job         *Job
	begin       broker.BeginAnswer
	recipients  []age.Recipient
	compression repository.Compression
	runStart    time.Time
	// held are the stored chunks the run may reference, by SHA-256: each in the index that holds it, not a copy
	held map[string]*repository.Chunk
	// offer are the files a directory's capture may carry, by path: of the newest point or the checkpoint after it
	offer map[string]offered
	// checkpoints writes a capture's checkpoint (checkpoint.go); nil for a seal's store
	checkpoints *checkpointer
	// place is each chunk's index in out.index.Chunks, by its SHA-256
	place  map[string]int
	out    *chunked
	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	// batch and batchSize are the chunks gathered for the next worker (queue)
	batch     []pendingChunk
	batchSize int
	wg        sync.WaitGroup
	mu        sync.Mutex
	err       error
	// uploaded are the chunks this store uploaded itself, under mu
	uploaded storedCount
}

// storedCount counts chunks a run stored itself: how many, and their plaintext bytes after compression.
type storedCount struct {
	Chunks int   `json:"chunks"`
	Bytes  int64 `json:"bytes"`
}

// uploadedSoFar are the chunks the store uploaded until now.
func (s *chunkStore) uploadedSoFar() storedCount {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uploaded
}

func (s *chunkStore) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// file chunks one file read from r and starts storing the chunks this run does not hold yet.
func (s *chunkStore) file(r io.Reader, rel string) (repository.ChunkedFile, error) {
	whole := sha256.New()
	file := repository.ChunkedFile{Path: rel, Chunks: []int{}}
	c := repository.NewChunker(io.TeeReader(r, whole), s.begin.ChunkKey)
	for {
		data, err := c.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return repository.ChunkedFile{}, at("chunks", err)
		}
		if err := s.failure(); err != nil {
			return repository.ChunkedFile{}, err
		}
		sum := sha256.Sum256(data)
		key := hex.EncodeToString(sum[:])
		file.Size += int64(len(data))
		if n, ok := s.place[key]; ok {
			file.Chunks = append(file.Chunks, n)
			continue
		}
		h := repository.Chunk{SHA256: key, Size: int64(len(data))}
		stored, held := s.held[key]
		if held {
			h = *stored
		}
		n := s.add(h)
		s.place[key] = n
		file.Chunks = append(file.Chunks, n)
		if held {
			continue
		}
		if err := s.queue(n, data); err != nil {
			return repository.ChunkedFile{}, err
		}
	}
	file.Digest = fmt.Sprintf("sha256:%x", whole.Sum(nil))
	return file, nil
}

// add appends a chunk to the index, beside the workers that fill in the chunks they stored, and returns its place.
func (s *chunkStore) add(c repository.Chunk) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.index.Chunks = append(s.out.index.Chunks, c)
	return len(s.out.index.Chunks) - 1
}

// A batch is the chunks one worker stores together: compressed and encrypted one after the other, granted by the broker
// in one request, and uploaded. It holds at most batchChunks chunks or batchBytes of them, so a worker holds a batch and
// its sealed copy at most, and a seal of a 1 GB dump asks the broker about a hundred times instead of a thousand.
const (
	batchChunks = 16
	batchBytes  = 8 << 20
)

type pendingChunk struct {
	n    int
	data []byte
}

// queue adds chunk n to the batch being gathered, and hands the batch to a free worker once it is full.
func (s *chunkStore) queue(n int, data []byte) error {
	s.batch = append(s.batch, pendingChunk{n, append([]byte(nil), data...)}) // the chunker reuses its buffer
	s.batchSize += len(data)
	if len(s.batch) < batchChunks && s.batchSize < batchBytes {
		return nil
	}
	return s.flush()
}

// flush hands the gathered batch to a free worker.
func (s *chunkStore) flush() error {
	if len(s.batch) == 0 {
		return nil
	}
	batch := s.batch
	s.batch, s.batchSize = nil, 0
	select {
	case s.slots <- struct{}{}:
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { <-s.slots }()
		stored, err := s.storeBatch(batch)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			if s.err == nil {
				s.err = at("chunks", err)
				s.cancel()
			}
			return
		}
		for k, c := range stored {
			n := batch[k].n
			c.SHA256, c.Size = s.out.index.Chunks[n].SHA256, s.out.index.Chunks[n].Size
			s.out.index.Chunks[n] = c
			s.uploaded.Chunks++
			s.uploaded.Bytes += c.StoredSize
		}
	}()
	return nil
}

// storeBatch stores each chunk's compressed bytes as one part under a new ID, with one request for their grants.
func (s *chunkStore) storeBatch(batch []pendingChunk) ([]repository.Chunk, error) {
	chunks := make([]repository.Chunk, len(batch))
	sealed := make([][]byte, len(batch))
	req := broker.Uploads{DataSet: s.job.DataSet, Run: s.begin.Run, Objects: make([]broker.UploadObject, len(batch))}
	for k, p := range batch {
		stored, algorithm, err := repository.Compress(p.data, s.compression)
		if err != nil {
			return nil, err
		}
		if sealed[k], err = repository.Seal(stored, s.recipients); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(stored)
		id := repository.NewObjectID()
		name := repository.ObjectPartName(id, 0)
		sums := store.SumsFor(sealed[k], s.begin.Checksums)
		chunks[k] = repository.Chunk{
			Compression: algorithm, StoredSize: int64(len(stored)), StoredSHA256: hex.EncodeToString(sum[:]), ID: id,
			Parts: []repository.ObjectPart{{Name: name, Size: int64(len(sealed[k])), SHA256: sums.SHA256}},
		}
		req.Objects[k] = broker.UploadObject{Name: name, SHA256: sums.SHA256, MD5: sums.MD5}
	}
	// each part's lock runs from its write: the time before the grants bounds them all
	written := s.job.Now().UTC().Truncate(time.Second)
	var answer broker.UploadsAnswer
	if err := s.job.Broker.Post(s.ctx, "/v1/uploads", req, &answer, answerLimit); err != nil {
		return nil, err
	}
	for k := range chunks {
		part := &chunks[k].Parts[0]
		g, ok := answer.Grants[part.Name]
		if !ok {
			return nil, errors.New("the broker granted no upload of a chunk")
		}
		// the batch's grant first; one that expired before this chunk's turn, or during its attempts, is asked for again
		version, err := s.job.upload(s.ctx, s.job.grantOnce(g, s.begin, req.Objects[k]), s.begin.Run, part.Name, sealed[k])
		if err != nil {
			return nil, err
		}
		part.VersionID, chunks[k].StoredAt = version, written
	}
	return chunks, nil
}

// chunkReader reads a fetched point's chunks with read grants the broker issues for the point, a batch at a time in the
// order each download reads them (partGrants), renewed before they expire.
type chunkReader struct {
	job   *Job
	point string
	// stats, when set, counts each read (readstats.go)
	stats *readStats
	// grantWaits counts the reads that waited for a broker call for their grant
	grantWaits atomic.Int64
}

// write writes download d of the point's index x to w, each chunk checked, with the grants of its chunks asked for in
// the order it reads them.
func (r *chunkReader) write(ctx context.Context, w io.Writer, x *repository.ChunkIndex, d *repository.Download) (int64, error) {
	return d.WriteRange(ctx, w, x, r.reader(ctx, x, d.Chunks(x, 0, d.Size)), 0, d.Size)
}

// reader reads the index x's chunks with grants asked for in order, the order in which it reads them, until ctx ends.
func (r *chunkReader) reader(ctx context.Context, x *repository.ChunkIndex, order []int) repository.ChunkReader {
	objects := make([]repository.StoredObject, len(order))
	for k, i := range order {
		objects[k] = x.Chunks[i].Object()
	}
	grants := r.job.newPartGrants(ctx, r.point, objects)
	grants.waits = &r.grantWaits
	return func(ctx context.Context, x *repository.ChunkIndex, i int) ([]byte, error) {
		return r.read(ctx, grants, x, i)
	}
}

// read reads chunk i of the index x with its grant from grants.
func (r *chunkReader) read(ctx context.Context, grants *partGrants, x *repository.ChunkIndex, i int) ([]byte, error) {
	c := x.Chunks[i]
	var m *partRead
	if r.stats != nil {
		m = &partRead{}
	}
	began := time.Now()
	g, id, err := grants.grant(ctx, c.Object(), 0)
	if err != nil {
		return nil, err
	}
	if m != nil {
		m.grantWait = time.Since(began)
		ctx = httptrace.WithClientTrace(ctx, r.stats.trace(m, time.Now()))
		r.stats.begin()
	}
	sealed, err := r.job.read(ctx, g, m)
	if m != nil {
		r.stats.end()
	}
	if err != nil {
		return nil, err
	}
	p := c.Parts[0]
	if int64(len(sealed)) != p.Size || store.Checksum(sealed) != p.SHA256 {
		return nil, failure.Classed(failure.VerifyMismatch, errors.New("a stored chunk is not as indexed"))
	}
	began = time.Now()
	plain, err := repository.OpenStored(sealed, c, id)
	if err != nil {
		return nil, failure.Classed(failure.VerifyMismatch, err)
	}
	if m != nil {
		m.decrypt = time.Since(began)
		r.stats.read(*m)
	}
	return plain, nil
}
