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
// meaning. The point's archive holds no file's bytes: its entry chunks.json, right after its catalog, is
// the ChunkIndex that names every chunk and each file's chunks in order, and the manifest vouches for it (check
// "chunks") and lists the chunks' IDs among its References, which the copier copies to every other site before the
// manifest and the reader counts.
//
// A seal reuses a chunk of its data set's newest point instead of storing it again while the stored copy is Reusable
// at the run's start: the objects repository's lock then outlasts the run's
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
	// Directories are the point's directory artifacts, by path below /point: their files are the Files below them,
	// none for an empty one.
	Directories []string `json:"directories,omitempty"`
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
func (c Chunk) Object() StoredObject {
	return StoredObject{Size: c.StoredSize, SHA256: c.StoredSHA256, ID: c.ID, Parts: c.Parts, StoredAt: c.StoredAt}
}

// ChunkedFile is one file of the point, its path below /point, size, digest (sha256:<hex>, as the evidence writes
// it) and its chunks, as indexes into the index's Chunks.
type ChunkedFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
	Chunks []int  `json:"chunks"`
}

var emptyFileDigest = Digest(nil)

// Validate refuses an index whose files name no chunk of it, whose chunks do not add up to their file, or whose paths
// leave the point.
func (x *ChunkIndex) Validate() error {
	for i, c := range x.Chunks {
		if !IsObjectID(c.ID) || len(c.Parts) != 1 || c.Parts[0].Name != ObjectPartName(c.ID, 0) ||
			(c.Compression != CompressionNone && c.Compression != CompressionZstd) || c.Size < 0 || c.Size > MaxChunk {
			return fmt.Errorf("chunk %d of the index is invalid", i)
		}
	}
	for i, f := range x.Files {
		if f.Path == "" || path.Clean(f.Path) != f.Path || strings.HasPrefix(f.Path, "/") || strings.HasPrefix(f.Path, "../") || f.Path == ".." {
			return fmt.Errorf("file %d of the index has no relative path", i)
		}
		if f.Size == 0 && f.Digest != emptyFileDigest {
			return fmt.Errorf("empty file %d of the index does not match its SHA-256", i)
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
	for i, d := range x.Directories {
		if d == "" || path.Clean(d) != d || strings.HasPrefix(d, "/") || strings.HasPrefix(d, "../") || d == ".." {
			return fmt.Errorf("directory %d of the index has no relative path", i)
		}
	}
	return nil
}

// Objects are the stored copies of the index's chunks.
func (x *ChunkIndex) Objects() []StoredObject {
	out := make([]StoredObject, len(x.Chunks))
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
			decoder, decoderErr = zstd.NewReader(nil, zstd.WithDecoderConcurrency(DecodeWorkers), zstd.WithDecoderMaxMemory(MaxChunk+1), zstd.WithDecoderMaxWindow(MaxChunk+1))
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

// DecodeWorkers is how many chunks the shared zstd decoder decompresses at once.
const DecodeWorkers = 4

// A download reads its chunks ahead of the one it writes while fewer than ReadAheadChunks are in flight and their
// plaintext stays within ReadAheadBytes: an object store that answers a read after a quarter of a second needs a few
// dozen reads in flight to stream tens of MB/s, and the bytes bound keeps a 512Mi worker safe with the largest chunks
// (each held about three times: sealed, compressed, restored).
const (
	ReadAheadChunks = 32
	ReadAheadBytes  = 64 << 20
)

// ReadAhead is how far a download reads ahead of the chunk it writes: at most Chunks reads in flight, whose plaintext
// stays within Bytes. The zero ReadAhead is the default, ReadAheadChunks and ReadAheadBytes.
type ReadAhead struct {
	Chunks int
	Bytes  int64
}

// MaxReadAhead bounds the window ReadAheadFor gives: a store that answers a read after a quarter of a second streams
// about 1 GB/s of 1 MiB chunks with 256 reads in flight.
var MaxReadAhead = ReadAhead{Chunks: 256, Bytes: 512 << 20}

// ReadAheadFor is the window of each of streams downloads of a process whose heap may hold limit bytes (its soft
// memory limit, 0 for none): a tenth of the limit for each of two streams, a fifth for one, of plaintext in flight.
// Each chunk read is held about three times at most while it is read (sealed, compressed, restored), so the windows
// stay within half the limit; a window holds a read per MiB, a chunk's average size, within MaxReadAhead. A limit
// that gives less than the default gives the default, which a 512Mi worker holds.
func ReadAheadFor(limit int64, streams int) ReadAhead {
	bytes := min(limit/int64(5*max(streams, 1)), MaxReadAhead.Bytes)
	if bytes <= ReadAheadBytes {
		return ReadAhead{Chunks: ReadAheadChunks, Bytes: ReadAheadBytes}
	}
	return ReadAhead{Chunks: int(min(max(bytes>>20, ReadAheadChunks), int64(MaxReadAhead.Chunks))), Bytes: bytes}
}

// window is r, or the default for the zero ReadAhead.
func (r ReadAhead) window() ReadAhead {
	if r.Chunks <= 0 || r.Bytes <= 0 {
		return ReadAhead{Chunks: ReadAheadChunks, Bytes: ReadAheadBytes}
	}
	return r
}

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
		for i := range x.Files {
			if err := expandFile(ctx, out, x, i, read); err != nil {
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

// expandFile writes file i of a chunked point, its chunks read ahead (ReadAheadChunks, ReadAheadBytes) and written in
// order.
func expandFile(ctx context.Context, out *tar.Writer, x *ChunkIndex, i int, read ChunkReader) error {
	f := x.Files[i]
	if err := out.WriteHeader(FileHeader(f)); err != nil {
		return err
	}
	_, err := (&Download{Size: f.Size, Digest: f.Digest, parts: []segment{{file: i, size: f.Size}}}).WriteRange(ctx, out, x, read, 0, f.Size)
	return err
}
