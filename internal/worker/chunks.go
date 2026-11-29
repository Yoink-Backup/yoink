package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A seal cuts every file of the point into content-defined chunks (repository/chunker.go), compresses each chunk on its
// own and stores it, encrypted, in the objects repository, unless this point or the data set's newest point holds it
// already in a copy it may reuse (repository/chunks.go). The point's archive holds the chunk index instead of the files.

// chunked is what a seal stored of the point's files: the chunk index, each file's evidence and the counts its manifest
// records.
type chunked struct {
	index    repository.ChunkIndex
	evidence []procedure.Input
	stored   int
	// storedBytes are the stored chunks' plaintext bytes after compression; fileBytes are the files' own
	storedBytes, fileBytes int64
}

// storeChunks chunks every file, in the order given, checking each against its step's report where a step made one.
func (j *Job) storeChunks(ctx context.Context, begin broker.BeginAnswer, recipients []age.Recipient, root *os.Root, files []string,
	expected map[string]procedure.Input, previous *repository.ChunkIndex, compression repository.Compression) (chunked, error) {
	if len(begin.ChunkKey) == 0 {
		return chunked{}, at("chunks", errors.New("the broker named no chunker key"))
	}
	runStart, err := repository.RunTime(begin.Run)
	if err != nil {
		return chunked{}, at("chunks", err)
	}
	held := map[string]repository.Chunk{}
	if previous != nil && previous.Chunker == repository.ChunkerName {
		for _, c := range previous.Chunks {
			if c.Object().Reusable(runStart) {
				held[c.SHA256] = c
			}
		}
	}
	out := chunked{index: repository.ChunkIndex{Chunker: repository.ChunkerName, Chunks: []repository.Chunk{}, Files: make([]repository.ChunkedFile, 0, len(files))}}
	s := chunkStore{job: j, begin: begin, recipients: recipients, compression: compression, held: held, place: map[string]int{}, out: &out}
	s.ctx, s.cancel = context.WithCancel(ctx)
	defer s.cancel()
	s.slots = make(chan struct{}, j.objectWorkers())
	for _, rel := range files {
		f, err := s.file(root, rel, expected)
		if err != nil {
			s.wg.Wait()
			return chunked{}, errors.Join(err, s.failure())
		}
		out.index.Files = append(out.index.Files, f)
	}
	s.wg.Wait()
	if err := s.failure(); err != nil {
		return chunked{}, err
	}
	for _, c := range out.index.Chunks {
		if c.ID == "" {
			return chunked{}, at("chunks", errors.New("a chunk was not stored"))
		}
	}
	return out, nil
}

// chunkStore stores a seal's chunks on the Job's object workers, each holding one chunk and its sealed copy.
type chunkStore struct {
	job         *Job
	begin       broker.BeginAnswer
	recipients  []age.Recipient
	compression repository.Compression
	held        map[string]repository.Chunk
	// place is each chunk's index in out.index.Chunks, by its SHA-256
	place  map[string]int
	out    *chunked
	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	wg     sync.WaitGroup
	mu     sync.Mutex
	err    error
}

func (s *chunkStore) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// file chunks one file and starts storing the chunks this run does not hold yet.
func (s *chunkStore) file(root *os.Root, rel string, expected map[string]procedure.Input) (repository.ChunkedFile, error) {
	f, err := root.Open(rel)
	if err != nil {
		return repository.ChunkedFile{}, at("chunks", err)
	}
	defer f.Close()
	whole := sha256.New()
	file := repository.ChunkedFile{Path: rel, Chunks: []int{}}
	c := repository.NewChunker(io.TeeReader(f, whole), s.begin.ChunkKey)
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
		h, held := s.held[key]
		if !held {
			h = repository.Chunk{SHA256: key, Size: int64(len(data))}
		}
		n := s.add(h)
		s.place[key] = n
		file.Chunks = append(file.Chunks, n)
		s.out.fileBytes += int64(len(data))
		if held {
			continue
		}
		if err := s.store(n, data); err != nil {
			return repository.ChunkedFile{}, err
		}
	}
	file.Digest = fmt.Sprintf("sha256:%x", whole.Sum(nil))
	e := procedure.Input{Path: "/point/" + rel, Bytes: file.Size, Digest: file.Digest}
	if want, ok := expected[rel]; ok && (e.Bytes != want.Bytes || e.Digest != want.Digest) {
		return repository.ChunkedFile{}, step{"evidence", fmt.Errorf("%s differs from what its step reported", want.Path)}
	}
	s.out.evidence = append(s.out.evidence, e)
	return file, nil
}

// add appends a chunk to the index, beside the workers that fill in the chunks they stored, and returns its place.
func (s *chunkStore) add(c repository.Chunk) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.index.Chunks = append(s.out.index.Chunks, c)
	return len(s.out.index.Chunks) - 1
}

// store compresses, encrypts and uploads chunk n on a free worker.
func (s *chunkStore) store(n int, data []byte) error {
	select {
	case s.slots <- struct{}{}:
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
	data = append([]byte(nil), data...) // the chunker reuses its buffer
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { <-s.slots }()
		c, err := s.chunk(data)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			if s.err == nil {
				s.err = at("chunks", err)
				s.cancel()
			}
			return
		}
		c.SHA256, c.Size = s.out.index.Chunks[n].SHA256, s.out.index.Chunks[n].Size
		s.out.index.Chunks[n] = c
		s.out.stored++
		s.out.storedBytes += c.StoredSize
	}()
	return nil
}

// chunk stores one chunk's compressed bytes as one part under a new ID.
func (s *chunkStore) chunk(data []byte) (repository.Chunk, error) {
	stored, algorithm, err := repository.Compress(data, s.compression)
	if err != nil {
		return repository.Chunk{}, err
	}
	sum := sha256.Sum256(stored)
	id := repository.NewObjectID()
	// the part's lock runs from its write: the time before it bounds it
	written := s.job.Now()
	sealed, err := repository.Seal(stored, s.recipients)
	if err != nil {
		return repository.Chunk{}, err
	}
	version, err := s.job.uploadObjectPart(s.ctx, s.begin, repository.ObjectPartName(id, 0), sealed)
	if err != nil {
		return repository.Chunk{}, err
	}
	return repository.Chunk{
		Compression: algorithm, StoredSize: int64(len(stored)), StoredSHA256: hex.EncodeToString(sum[:]), ID: id,
		Parts:    []repository.ObjectPart{{Name: repository.ObjectPartName(id, 0), VersionID: version, Size: int64(len(sealed)), SHA256: store.Checksum(sealed)}},
		StoredAt: written.UTC().Truncate(time.Second),
	}, nil
}

// chunkReader reads a fetched point's chunks with grants the broker issues for the point, a batch at a time, and
// renews a batch that is about to expire.
type chunkReader struct {
	job   *Job
	point string
	mu    sync.Mutex
	// grants hold each part's grant and the namespace's identity that opens the parts
	grants map[string]store.Grant
	id     *age.X25519Identity
}

// read is a repository.ChunkReader.
func (r *chunkReader) read(ctx context.Context, x *repository.ChunkIndex, i int) ([]byte, error) {
	c := x.Chunks[i]
	g, id, err := r.grant(ctx, x, i)
	if err != nil {
		return nil, err
	}
	sealed, err := r.job.read(ctx, g)
	if err != nil {
		return nil, err
	}
	p := c.Parts[0]
	if int64(len(sealed)) != p.Size || store.Checksum(sealed) != p.SHA256 {
		return nil, failure.Classed(failure.VerifyMismatch, errors.New("a stored chunk is not as indexed"))
	}
	plain, err := repository.Open(sealed, id)
	if err != nil {
		return nil, failure.Classed(failure.VerifyMismatch, err)
	}
	sum := sha256.Sum256(plain)
	if int64(len(plain)) != c.StoredSize || hex.EncodeToString(sum[:]) != c.StoredSHA256 {
		return nil, failure.Classed(failure.VerifyMismatch, errors.New("a stored chunk does not match its size and SHA-256"))
	}
	return plain, nil
}

// grant is chunk i's grant, from a batch the broker issues for chunks i onward when it holds none still valid.
func (r *chunkReader) grant(ctx context.Context, x *repository.ChunkIndex, i int) (store.Grant, *age.X25519Identity, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := x.Chunks[i].Parts[0].Name
	if g, ok := r.grants[name]; ok && g.Expires.After(r.job.Now().Add(time.Minute)) {
		return g, r.id, nil
	}
	batch := x.Objects()[i:min(i+broker.MaxObjects, len(x.Chunks))]
	grants, id, err := r.job.objectGrants(ctx, r.point, batch)
	if err != nil {
		return store.Grant{}, nil, err
	}
	if r.grants == nil {
		r.grants = map[string]store.Grant{}
	}
	for k, g := range grants {
		r.grants[k] = g
	}
	r.id = id
	g, ok := r.grants[name]
	if !ok {
		return store.Grant{}, nil, errors.New("the broker granted no read of a chunk")
	}
	return g, r.id, nil
}
