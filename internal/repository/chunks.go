package repository

import (
	"archive/tar"
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// A procedure point's files lie in the objects repository as chunks (chunker.go), each compressed on its own and then
// encrypted like every part, under objects/<id>/00000.age of the data set's place, where id is random and of no
// meaning. The point's archive holds no file's bytes: its entry chunks.json, right after the object sets' indexes, is
// the ChunkIndex that names every chunk and each file's chunks in order, and the manifest vouches for it (check
// "chunks") and lists the chunks' IDs among its References, which the copier copies to every other site before the
// manifest and the reader counts.
//
// A seal reuses a chunk of its data set's newest point instead of storing it again while the stored copy is Reusable
// at the run's start, exactly as an object set reuses an object: the objects repository's lock then outlasts the run's
// own retention, and no key needs a right to extend a lock. Chunks are never shared between data sets: another data
// set may lie in another namespace, whose key could not open them, and the broker grants a fetch only the objects of
// its own data set's points.

// ChunkIndexEntry is the archive entry of a point's chunk index.
const ChunkIndexEntry = "chunks.json"

// ChunksCheck is the manifest check that holds the SHA-256 of the point's chunk index.
const ChunksCheck = "chunks"

// MaxChunkIndex bounds a chunk index: about a million chunks, a terabyte of files.
const MaxChunkIndex = 512 << 20

// ChunkIndex is a point's files as chunks: every chunk the point needs once, and each file's chunks in order.
type ChunkIndex struct {
	Chunker string        `json:"chunker"`
	Chunks  []Chunk       `json:"chunks"`
	Files   []ChunkedFile `json:"files"`
}

// Chunk is one chunk of a point's files and the stored copy that holds it.
type Chunk struct {
	// SHA256 (hex) and Size are of the chunk's bytes as the steps wrote them.
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// Compression is how the stored copy is compressed: CompressionNone or CompressionZstd.
	Compression string `json:"compression"`
	// StoredSize and StoredSHA256 (hex) are of the stored copy's plaintext, the compressed bytes that were encrypted.
	StoredSize   int64        `json:"storedSize"`
	StoredSHA256 string       `json:"storedSha256"`
	ID           string       `json:"id"`
	Parts        []ObjectPart `json:"parts"`
	// StoredAt is when the copy was written, taken before its upload, so its lock began no earlier.
	StoredAt time.Time `json:"storedAt"`
}

// Object is the chunk's stored copy as an object of the objects repository, whose plaintext is the compressed bytes.
func (c Chunk) Object() BucketObject {
	return BucketObject{Key: c.SHA256, Size: c.StoredSize, SHA256: c.StoredSHA256, ID: c.ID, Parts: c.Parts, StoredAt: c.StoredAt}
}

// ChunkedFile is one file of the point, its path below /point, size, digest (sha256:<hex>, as the evidence writes
// it) and its chunks, as indexes into the index's Chunks.
type ChunkedFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
	Chunks []int  `json:"chunks"`
}

// Validate refuses an index whose files name no chunk of it, whose chunks do not add up to their file, or whose paths
// leave the point.
func (x *ChunkIndex) Validate() error {
	for i, c := range x.Chunks {
		if !IsObjectPartName(ObjectPartName(c.ID, 0)) || len(c.Parts) != 1 || c.Parts[0].Name != ObjectPartName(c.ID, 0) ||
			(c.Compression != CompressionNone && c.Compression != CompressionZstd) || c.Size < 0 || c.Size > MaxChunk {
			return fmt.Errorf("chunk %d of the index is invalid", i)
		}
	}
	for i, f := range x.Files {
		if f.Path == "" || path.Clean(f.Path) != f.Path || strings.HasPrefix(f.Path, "/") || strings.HasPrefix(f.Path, "../") || f.Path == ".." {
			return fmt.Errorf("file %d of the index has no relative path", i)
		}
		var size int64
		for _, n := range f.Chunks {
			if n < 0 || n >= len(x.Chunks) {
				return fmt.Errorf("file %d of the index names no chunk of it", i)
			}
			size += x.Chunks[n].Size
		}
		if size != f.Size {
			return fmt.Errorf("the chunks of file %d of the index do not add up to its size", i)
		}
	}
	return nil
}

// Objects are the stored copies of the index's chunks.
func (x *ChunkIndex) Objects() []BucketObject {
	out := make([]BucketObject, len(x.Chunks))
	for i, c := range x.Chunks {
		out[i] = c.Object()
	}
	return out
}

// ChunkerKey is the key of a namespace's chunker in a cluster (chunker.go): derived from the cluster's restore master
// with HKDF-SHA-256 like the namespace's age key, under a salt of its own, stored nowhere. A restore needs no such key.
func ChunkerKey(master []byte, cluster, namespace string) ([]byte, error) {
	if len(master) < MasterBytes {
		return nil, fmt.Errorf("the restore master holds %d bytes, fewer than %d", len(master), MasterBytes)
	}
	return hkdf.Key(sha256.New, master, []byte("yoink-backup.org chunker v1"), cluster+"/"+namespace, 32)
}

// Compression algorithms of a chunk's stored copy.
const (
	CompressionNone = "none"
	CompressionZstd = "zstd"
)

// Compression is how a seal compresses chunks: an algorithm and, for zstd, its level (1 to 22, zstd's own scale).
type Compression struct {
	Algorithm string `json:"algorithm"`
	Level     int    `json:"level,omitempty"`
}

// DefaultCompression is the compression a seal uses when nothing chooses one: zstd's own default level.
var DefaultCompression = Compression{Algorithm: CompressionZstd, Level: 3}

// String names the compression, e.g. zstd:3 or none.
func (c Compression) String() string {
	if c.Algorithm == CompressionZstd {
		return c.Algorithm + ":" + strconv.Itoa(c.Level)
	}
	return c.Algorithm
}

// Validate refuses an unknown algorithm or a level outside its range.
func (c Compression) Validate() error {
	switch {
	case c.Algorithm == CompressionNone && c.Level == 0:
		return nil
	case c.Algorithm == CompressionZstd && c.Level >= 1 && c.Level <= 22:
		return nil
	}
	return fmt.Errorf("compression %s is neither none nor zstd at a level from 1 to 22", c)
}

var (
	encoders   sync.Map // zstd.EncoderLevel → *zstd.Encoder
	decoder    *zstd.Decoder
	decoderErr error
	decoderSet sync.Once
)

// encoder is the shared encoder of a zstd level: the Go encoder offers four strengths, and each of zstd's levels maps
// to the nearest (zstd.EncoderLevelFromZstd). EncodeAll is safe for concurrent use.
func encoder(level int) (*zstd.Encoder, error) {
	l := zstd.EncoderLevelFromZstd(level)
	if e, ok := encoders.Load(l); ok {
		return e.(*zstd.Encoder), nil
	}
	e, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(l), zstd.WithEncoderConcurrency(1), zstd.WithEncoderCRC(false))
	if err != nil {
		return nil, err
	}
	actual, _ := encoders.LoadOrStore(l, e)
	return actual.(*zstd.Encoder), nil
}

// Compress is a chunk's stored form: compressed when that makes it smaller, else its bytes as they are, and the
// algorithm it took.
func Compress(chunk []byte, c Compression) ([]byte, string, error) {
	if c.Algorithm != CompressionZstd {
		return chunk, CompressionNone, nil
	}
	e, err := encoder(c.Level)
	if err != nil {
		return nil, "", err
	}
	out := e.EncodeAll(chunk, make([]byte, 0, len(chunk)))
	if len(out) >= len(chunk) {
		return chunk, CompressionNone, nil
	}
	return out, CompressionZstd, nil
}

// Decompress restores a chunk from its stored form and checks it against its size and SHA-256.
func Decompress(stored []byte, c Chunk) ([]byte, error) {
	out := stored
	switch c.Compression {
	case CompressionNone:
	case CompressionZstd:
		decoderSet.Do(func() {
			decoder, decoderErr = zstd.NewReader(nil, zstd.WithDecoderConcurrency(ExpandWorkers), zstd.WithDecoderMaxMemory(MaxChunk+1), zstd.WithDecoderMaxWindow(MaxChunk+1))
		})
		if decoderErr != nil {
			return nil, decoderErr
		}
		var err error
		if out, err = decoder.DecodeAll(stored, make([]byte, 0, c.Size)); err != nil {
			return nil, fmt.Errorf("a chunk does not decompress: %w", err)
		}
	default:
		return nil, fmt.Errorf("a chunk is compressed with %q", c.Compression)
	}
	sum := sha256.Sum256(out)
	if int64(len(out)) != c.Size || hex.EncodeToString(sum[:]) != c.SHA256 {
		return nil, errors.New("a chunk does not match its size and SHA-256")
	}
	return out, nil
}

// ChunkReader reads the plaintext of a chunk's stored copy (its compressed bytes), checked against its stored size and
// SHA-256; i is the chunk's place in the index.
type ChunkReader func(ctx context.Context, x *ChunkIndex, i int) ([]byte, error)

// ExpandWorkers is how many chunks Expand reads at once, ahead of the one it writes: each holds at most a largest
// chunk three times (sealed, compressed, restored), so four stay within a fetch Job's memory while they keep its link
// busy between requests.
const ExpandWorkers = 4

// Expand copies a point archive from r to w as a tar of the point's files: a chunked point's chunk index (checked
// against the manifest) becomes the files it names, each as point/<path>, read through read, decompressed and checked
// chunk by chunk and as a whole; every other entry passes unchanged. A point sealed before chunking, whose archive
// holds its files, passes whole. Nothing is written of a chunk that fails a check.
func Expand(ctx context.Context, r io.Reader, w io.Writer, checks map[string]string, read ChunkReader) error {
	in, out := tar.NewReader(r), tar.NewWriter(w)
	seen := false
	for {
		h, err := in.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if h.Name != ChunkIndexEntry {
			if err := out.WriteHeader(h); err != nil {
				return err
			}
			if _, err := io.Copy(out, in); err != nil {
				return err
			}
			continue
		}
		if seen {
			return errors.New("the point holds two chunk indexes")
		}
		seen = true
		x, err := readChunkIndex(in, checks)
		if err != nil {
			return err
		}
		for _, f := range x.Files {
			if err := expandFile(ctx, out, x, f, read); err != nil {
				return err
			}
		}
	}
	if !seen && checks[ChunksCheck] != "" {
		return errors.New("the point lacks its chunk index")
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	return out.Close()
}

// readChunkIndex reads and checks a chunk index against the manifest's check.
func readChunkIndex(r io.Reader, checks map[string]string) (*ChunkIndex, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxChunkIndex+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxChunkIndex || checks[ChunksCheck] == "" || Digest(raw) != checks[ChunksCheck] {
		return nil, errors.New("the chunk index differs from its manifest")
	}
	var x ChunkIndex
	if err := json.Unmarshal(raw, &x); err != nil {
		return nil, fmt.Errorf("the chunk index: %w", err)
	}
	if err := x.Validate(); err != nil {
		return nil, err
	}
	return &x, nil
}

// expandFile writes one file of a chunked point, its chunks read ExpandWorkers ahead and written in order.
func expandFile(ctx context.Context, out *tar.Writer, x *ChunkIndex, f ChunkedFile, read ChunkReader) error {
	if err := out.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "point/" + f.Path, Size: f.Size, Mode: 0o644, ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatPAX}); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		data []byte
		err  error
	}
	pending := make([]chan result, len(f.Chunks))
	start := func(k int) {
		ch := make(chan result, 1)
		pending[k] = ch
		go func() {
			c := x.Chunks[f.Chunks[k]]
			stored, err := read(ctx, x, f.Chunks[k])
			if err == nil {
				stored, err = Decompress(stored, c)
			}
			ch <- result{stored, err}
		}()
	}
	for k := range min(ExpandWorkers, len(f.Chunks)) {
		start(k)
	}
	whole := sha256.New()
	for k := range f.Chunks {
		res := <-pending[k]
		pending[k] = nil
		if res.err != nil {
			return res.err
		}
		if next := k + ExpandWorkers; next < len(f.Chunks) {
			start(next)
		}
		whole.Write(res.data)
		if _, err := out.Write(res.data); err != nil {
			return err
		}
	}
	if fmt.Sprintf("sha256:%x", whole.Sum(nil)) != f.Digest {
		return fmt.Errorf("file %s does not match its SHA-256 in the chunk index", f.Path)
	}
	return nil
}
