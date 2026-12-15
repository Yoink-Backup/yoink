package repository

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func randomBytes(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

func chunks(t *testing.T, data, key []byte) [][]byte {
	t.Helper()
	c := NewChunker(bytes.NewReader(data), key)
	var out [][]byte
	for {
		chunk, err := c.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, bytes.Clone(chunk))
	}
}

func sums(cs [][]byte) map[[32]byte]bool {
	out := map[[32]byte]bool{}
	for _, c := range cs {
		out[sha256.Sum256(c)] = true
	}
	return out
}

func TestChunksStayWithinTheirBoundsAndAddUpToTheStream(t *testing.T) {
	data := randomBytes(1, 40<<20)
	cs := chunks(t, data, []byte("key"))
	if got := bytes.Join(cs, nil); !bytes.Equal(got, data) {
		t.Fatal("the chunks do not add up to the stream")
	}
	for i, c := range cs[:len(cs)-1] {
		if len(c) < MinChunk || len(c) > MaxChunk {
			t.Fatalf("chunk %d holds %d bytes", i, len(c))
		}
	}
	if avg := len(data) / len(cs); avg < AvgChunk/2 || avg > AvgChunk*2 {
		t.Fatalf("the chunks average %d bytes", avg)
	}
}

func TestAnInsertedByteMovesNoBoundaryBeyondTheNextChunks(t *testing.T) {
	data := randomBytes(2, 32<<20)
	changed := append(append(append([]byte(nil), data[:10<<20]...), 'x'), data[10<<20:]...)
	before, after := sums(chunks(t, data, []byte("key"))), chunks(t, changed, []byte("key"))
	fresh := 0
	for _, c := range after {
		if !before[sha256.Sum256(c)] {
			fresh++
		}
	}
	if fresh > 2 {
		t.Fatalf("one inserted byte changed %d of %d chunks", fresh, len(after))
	}
}

func TestTheChunkerKeyMovesTheBoundaries(t *testing.T) {
	data := randomBytes(3, 16<<20)
	a, b := sums(chunks(t, data, []byte("namespace-a"))), chunks(t, data, []byte("namespace-b"))
	for _, c := range b[:len(b)-1] {
		if a[sha256.Sum256(c)] {
			t.Fatal("two keys cut the same chunk")
		}
	}
}

func TestAChunkerKeyIsStablePerNamespace(t *testing.T) {
	master := bytes.Repeat([]byte{7}, MasterBytes)
	a, _ := ChunkerKey(master, "c", "payments")
	again, _ := ChunkerKey(master, "c", "payments")
	other, _ := ChunkerKey(master, "c", "shop")
	if !bytes.Equal(a, again) || bytes.Equal(a, other) || len(a) != 32 {
		t.Fatal("the chunker key is not one stable key per namespace")
	}
	id, _ := NamespaceIdentity(master, "c", "payments")
	if strings.Contains(strings.ToLower(id.String()), hex.EncodeToString(a[:8])) {
		t.Fatal("the chunker key repeats the namespace's age key")
	}
}

func TestACompressedChunkComesBackAndAnIncompressibleOneIsStoredAsItIs(t *testing.T) {
	text := bytes.Repeat([]byte("a row of a table, "), 50000)
	stored, alg, err := Compress(text, Compression{Algorithm: CompressionZstd, Level: 19})
	if err != nil || alg != CompressionZstd || len(stored) >= len(text)/10 {
		t.Fatalf("compress: %v %s %d", err, alg, len(stored))
	}
	got, err := Decompress(stored, chunkOf(text, alg))
	if err != nil || !bytes.Equal(got, text) {
		t.Fatalf("decompress: %v", err)
	}
	noise := randomBytes(4, 1<<20)
	if stored, alg, _ := Compress(noise, DefaultCompression); alg != CompressionNone || !bytes.Equal(stored, noise) {
		t.Fatal("an incompressible chunk was not stored as it is")
	}
	if _, alg, _ := Compress(text, Compression{Algorithm: CompressionNone}); alg != CompressionNone {
		t.Fatal("none compressed")
	}
	if _, err := Decompress(stored[:len(stored)-1], chunkOf(text, CompressionZstd)); err == nil {
		t.Fatal("a cut chunk decompressed")
	}
}

func TestACompressionOutsideItsRangeIsRefused(t *testing.T) {
	for _, c := range []Compression{{Algorithm: "zstd"}, {Algorithm: "zstd", Level: 23}, {Algorithm: "gzip", Level: 6}, {Algorithm: "none", Level: 3}} {
		if c.Validate() == nil {
			t.Fatalf("%s passed", c)
		}
	}
	for _, c := range []Compression{DefaultCompression, {Algorithm: "none"}, {Algorithm: "zstd", Level: 22}} {
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func chunkOf(data []byte, alg string) Chunk {
	sum := sha256.Sum256(data)
	return Chunk{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)), Compression: alg}
}

// chunkedPoint builds a chunked point archive of files and its chunks' stored bytes by ID.
func chunkedPoint(t *testing.T, files map[string][]byte, names []string) ([]byte, map[string]string, map[string][]byte) {
	t.Helper()
	x := ChunkIndex{Chunker: ChunkerName}
	stored := map[string][]byte{}
	bySum := map[string]int{}
	for _, name := range names {
		f := ChunkedFile{Path: name, Size: int64(len(files[name])), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(files[name]))}
		for _, c := range chunks(t, files[name], []byte("k")) {
			s, alg, err := Compress(c, DefaultCompression)
			if err != nil {
				t.Fatal(err)
			}
			ch := chunkOf(c, alg)
			if n, ok := bySum[ch.SHA256]; ok {
				f.Chunks = append(f.Chunks, n)
				continue
			}
			ch.ID = NewObjectID()
			ch.Parts = []ObjectPart{{Name: ObjectPartName(ch.ID, 0), VersionID: "v"}}
			ch.StoredSize = int64(len(s))
			stored[ch.ID] = s
			bySum[ch.SHA256] = len(x.Chunks)
			f.Chunks = append(f.Chunks, len(x.Chunks))
			x.Chunks = append(x.Chunks, ch)
		}
		x.Files = append(x.Files, f)
	}
	raw, _ := json.Marshal(x)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range []struct {
		name string
		body []byte
	}{{CatalogName, []byte("{}")}, {ChunkIndexEntry, raw}, {"evidence.json", []byte("[]")}} {
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: e.name, Size: int64(len(e.body)), Mode: 0o644, ModTime: time.Unix(0, 0)})
		_, _ = tw.Write(e.body)
	}
	_ = tw.Close()
	return buf.Bytes(), map[string]string{ChunksCheck: Digest(raw)}, stored
}

func readStored(stored map[string][]byte) ChunkReader {
	return func(_ context.Context, x *ChunkIndex, i int) ([]byte, error) {
		return stored[x.Chunks[i].ID], nil
	}
}

func untar(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	r := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := r.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name], _ = io.ReadAll(r)
	}
}

func TestExpandWritesAChunkedPointsFilesBetweenItsIndexesAndEvidence(t *testing.T) {
	big := randomBytes(5, 12<<20)
	files := map[string][]byte{"dump": big, "again": big, "database.json": []byte(`{"format":2}`)}
	names := []string{"again", "database.json", "dump"}
	archive, checks, stored := chunkedPoint(t, files, names)
	var out bytes.Buffer
	if err := Expand(context.Background(), bytes.NewReader(archive), &out, checks, readStored(stored)); err != nil {
		t.Fatal(err)
	}
	got := untar(t, out.Bytes())
	for _, name := range names {
		if !bytes.Equal(got["point/"+name], files[name]) {
			t.Fatalf("%s did not come back", name)
		}
	}
	if _, ok := got[ChunkIndexEntry]; ok || got[CatalogName] == nil || got["evidence.json"] == nil {
		t.Fatal("expand did not replace the index by the files and keep the rest")
	}
}

func TestExpandRefusesAChangedChunkOrIndex(t *testing.T) {
	files := map[string][]byte{"dump": randomBytes(6, 3<<20)}
	archive, checks, stored := chunkedPoint(t, files, []string{"dump"})
	for id := range stored {
		bad := map[string][]byte{}
		for k, v := range stored {
			bad[k] = v
		}
		bad[id] = append(bytes.Clone(stored[id][:len(stored[id])-1]), stored[id][len(stored[id])-1]^1)
		if err := Expand(context.Background(), bytes.NewReader(archive), io.Discard, checks, readStored(bad)); err == nil {
			t.Fatal("a changed chunk expanded")
		}
		break
	}
	if err := Expand(context.Background(), bytes.NewReader(archive), io.Discard, map[string]string{ChunksCheck: "sha256:00"}, readStored(stored)); err == nil {
		t.Fatal("an index that differs from its manifest expanded")
	}
}

func TestExpandPassesAPointSealedBeforeChunkingWhole(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: CatalogName, Size: 2, Mode: 0o644, Format: tar.FormatPAX, ModTime: time.Unix(0, 0)})
	_, _ = tw.Write([]byte("{}"))
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "point/dump", Size: 3, Mode: 0o644, Format: tar.FormatPAX, ModTime: time.Unix(0, 0)})
	_, _ = tw.Write([]byte("abc"))
	_ = tw.Close()
	var out bytes.Buffer
	if err := Expand(context.Background(), bytes.NewReader(buf.Bytes()), &out, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := untar(t, out.Bytes()); string(got["point/dump"]) != "abc" {
		t.Fatal("the earlier point's file did not pass")
	}
	if err := Expand(context.Background(), bytes.NewReader(buf.Bytes()), io.Discard, map[string]string{ChunksCheck: "sha256:00"}, nil); err == nil {
		t.Fatal("a point whose manifest names a chunk index expanded without one")
	}
}

// pipeReads reads r in reads of at most n bytes, as a pipe of an n-byte buffer answers.
type pipeReads struct {
	r io.Reader
	n int
}

func (p pipeReads) Read(b []byte) (int, error) { return p.r.Read(b[:min(len(b), p.n)]) }

// The boundaries depend on the bytes alone, not on how the reads of the stream fall: a capture's pipe answers reads of
// its buffer's size, a file's whole reads.
func TestTheChunksDoNotDependOnTheReadSizes(t *testing.T) {
	data := randomBytes(5, 40<<20)
	want := chunks(t, data, []byte("key"))
	for _, n := range []int{4 << 10, 64 << 10, 1 << 20, 3<<20 + 7} {
		c := NewChunker(pipeReads{bytes.NewReader(data), n}, []byte("key"))
		for i := 0; ; i++ {
			chunk, err := c.Next()
			if errors.Is(err, io.EOF) {
				if i != len(want) {
					t.Fatalf("reads of %d bytes: %d chunks, want %d", n, i, len(want))
				}
				break
			}
			if err != nil || i >= len(want) || !bytes.Equal(chunk, want[i]) {
				t.Fatalf("reads of %d bytes: chunk %d differs (%v)", n, i, err)
			}
		}
	}
}

// BenchmarkChunking cuts a stream read as a capture's pipe answers it, in reads of 1 MiB. Its MB/s are of the stream.
func BenchmarkChunking(b *testing.B) {
	data := randomBytes(6, 64<<20)
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		c := NewChunker(pipeReads{bytes.NewReader(data), 1 << 20}, []byte("key"))
		for {
			if _, err := c.Next(); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				b.Fatal(err)
			}
		}
	}
}
