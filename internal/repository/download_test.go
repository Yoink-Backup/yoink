package repository

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// indexOf reads the chunk index of a chunked point archive.
func indexOf(t *testing.T, archive []byte, checks map[string]string) *ChunkIndex {
	t.Helper()
	x, err := ReadChunkIndex(bytes.NewReader(archive), checks)
	if err != nil || x == nil {
		t.Fatalf("the point's chunk index: %v", err)
	}
	return x
}

func readRange(t *testing.T, target *Download, x *ChunkIndex, read ChunkReader, offset, length int64) []byte {
	t.Helper()
	var out bytes.Buffer
	n, err := target.WriteRange(context.Background(), &out, x, read, offset, length)
	if err != nil {
		t.Fatalf("range %d+%d: %v", offset, length, err)
	}
	if n != int64(out.Len()) {
		t.Fatalf("range %d+%d: counted %d of %d bytes", offset, length, n, out.Len())
	}
	return out.Bytes()
}

// A download of a file reads exactly the requested range, from the chunks that hold it only, and the whole file at
// once, which it checks against the file's SHA-256.
func TestADownloadReadsARangeOfAFileFromItsChunksOnly(t *testing.T) {
	dump := randomBytes(7, 9<<20)
	files := map[string][]byte{"dump": dump, "database.json": []byte(`{"format":2}`)}
	archive, checks, stored := chunkedPoint(t, files, []string{"database.json", "dump"})
	x := indexOf(t, archive, checks)
	var reads atomic.Int64
	read := func(ctx context.Context, x *ChunkIndex, i int) ([]byte, error) {
		reads.Add(1)
		return readStored(stored)(ctx, x, i)
	}
	target, err := FileDownload(x, "dump")
	if err != nil {
		t.Fatal(err)
	}
	if target.Size != int64(len(dump)) || target.Digest != x.Files[1].Digest {
		t.Fatalf("the file's download: %d bytes, %s", target.Size, target.Digest)
	}
	if got := readRange(t, target, x, read, 0, target.Size); !bytes.Equal(got, dump) {
		t.Fatal("the whole file did not come back")
	}
	whole := reads.Load()
	reads.Store(0)
	// a range in the middle that ends past the file's end reads to the end
	offset := int64(len(dump)) - 3<<19
	if got := readRange(t, target, x, read, offset, math.MaxInt64); !bytes.Equal(got, dump[offset:]) {
		t.Fatal("the file's tail did not come back")
	}
	if reads.Load() >= whole {
		t.Fatalf("the tail read %d of the file's %d chunks", reads.Load(), whole)
	}
	if got := readRange(t, target, x, read, int64(len(dump)), 10); len(got) != 0 {
		t.Fatal("a range at the end read bytes")
	}
	if _, err := FileDownload(x, "missing"); err == nil {
		t.Fatal("a file the point lacks was downloaded")
	}
	if _, err := target.WriteRange(context.Background(), io.Discard, x, read, -1, 10); err == nil {
		t.Fatal("a negative offset was read")
	}
}

// A changed chunk ends a download with an error, and a whole file that does not match its SHA-256 too.
func TestADownloadRefusesAChangedChunk(t *testing.T) {
	files := map[string][]byte{"dump": randomBytes(8, 3<<20)}
	archive, checks, stored := chunkedPoint(t, files, []string{"dump"})
	x := indexOf(t, archive, checks)
	bad := map[string][]byte{}
	for k, v := range stored {
		bad[k] = append(bytes.Clone(v[:len(v)-1]), v[len(v)-1]^1)
	}
	target, _ := FileDownload(x, "dump")
	if _, err := target.WriteRange(context.Background(), io.Discard, x, readStored(bad), 0, target.Size); err == nil {
		t.Fatal("a changed chunk was downloaded")
	}
	x.Files[0].Digest = "sha256:" + strings.Repeat("0", 64)
	target, _ = FileDownload(x, "dump")
	var out bytes.Buffer
	n, err := target.WriteRange(context.Background(), &out, x, readStored(stored), 0, target.Size)
	if err == nil || n >= target.Size || n != int64(out.Len()) {
		t.Fatalf("digest mismatch wrote %d bytes, reported %d of %d and error %v", out.Len(), n, target.Size, err)
	}
}

func TestAnEmptyFileMustMatchItsRecordedDigest(t *testing.T) {
	archive, checks, _ := chunkedPoint(t, map[string][]byte{"empty": {}}, []string{"empty"})
	x := indexOf(t, archive, checks)
	x.Files[0].Digest = Digest([]byte("other"))
	if err := x.Validate(); err == nil {
		t.Fatal("a validated index could serve an empty download with the wrong digest")
	}
}

// The tar of a point's files is the files' part of what a restore expands, byte for byte, and any range of it reads
// the same bytes as the whole.
func TestThePointsTarIsItsExpandedFilesAndReadsInRanges(t *testing.T) {
	big := randomBytes(9, 5<<20)
	long := strings.Repeat("deep/", 30) + "name.json" // a path beyond the 100 bytes of a plain tar header
	files := map[string][]byte{"dump": big, "small": []byte("abc"), long: []byte(`{}`), "empty": {}}
	names := []string{"dump", "empty", long, "small"}
	archive, checks, stored := chunkedPoint(t, files, names)
	x := indexOf(t, archive, checks)
	target := TarDownload(x)
	whole := readRange(t, target, x, readStored(stored), 0, target.Size)
	if int64(len(whole)) != target.Size {
		t.Fatalf("the tar holds %d bytes, its download says %d", len(whole), target.Size)
	}
	got := untar(t, whole)
	if len(got) != len(names) {
		t.Fatalf("the tar holds %d files", len(got))
	}
	for _, name := range names {
		if !bytes.Equal(got["point/"+name], files[name]) {
			t.Fatalf("%s did not come back", name)
		}
	}
	var expanded bytes.Buffer
	if err := Expand(context.Background(), bytes.NewReader(archive), &expanded, checks, readStored(stored)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(expanded.Bytes(), whole[:target.Size-1024]) {
		t.Fatal("the tar's files differ from what a restore expands")
	}
	for _, cut := range [][2]int64{{0, 100}, {511, 2}, {1000, 3 << 20}, {target.Size - 1500, 1500}, {target.Size - 10, 100}} {
		if got := readRange(t, target, x, readStored(stored), cut[0], cut[1]); !bytes.Equal(got, whole[cut[0]:min(cut[0]+cut[1], target.Size)]) {
			t.Fatalf("range %d+%d differs from the whole tar's", cut[0], cut[1])
		}
	}
}

func BenchmarkReadFirstTarBlock(b *testing.B) {
	x := &ChunkIndex{Files: make([]ChunkedFile, 10000)}
	for i := range x.Files {
		x.Files[i] = ChunkedFile{Path: strconv.Itoa(i), Digest: emptyFileDigest}
	}
	d := TarDownload(x)
	for b.Loop() {
		if n, err := d.WriteRange(b.Context(), io.Discard, x, nil, 0, tarBlock); n != tarBlock || err != nil {
			b.Fatalf("read %d bytes: %v", n, err)
		}
	}
}

// A chunk index whose archive cannot be read names the read's failure, not the archive's layout.
func TestReadingAChunkIndexNamesTheReadsFailure(t *testing.T) {
	r, w := io.Pipe()
	_ = w.CloseWithError(errors.New("decrypt data/00000.age: no identity matched any of the recipients"))
	_, err := ReadChunkIndex(r, nil)
	if err == nil || !strings.Contains(err.Error(), "no identity matched") || strings.Contains(err.Error(), "does not start with its catalog") {
		t.Fatalf("the error does not name the read's failure: %v", err)
	}
}

// A directory of small files, one chunk each, downloads with ExpandWorkers chunk reads at once across its files, as a
// file of many chunks does within itself: a restore of a snapshot repository's many small files waits on one read's
// latency per ExpandWorkers files, not per file.
func TestADownloadReadsAheadAcrossItsFiles(t *testing.T) {
	files := map[string][]byte{}
	var names []string
	for i := range 40 {
		name := "repository/indices/" + strconv.Itoa(i)
		files[name] = randomBytes(uint64(i+1), 4096)
		names = append(names, name)
	}
	archive, checks, stored := chunkedPoint(t, files, names)
	x := indexOf(t, archive, checks)
	target, err := DirectoryDownload(x, "repository")
	if err != nil {
		t.Fatal(err)
	}
	var running, most atomic.Int32
	read := func(ctx context.Context, x *ChunkIndex, i int) ([]byte, error) {
		now := running.Add(1)
		defer running.Add(-1)
		for {
			seen := most.Load()
			if now <= seen || most.CompareAndSwap(seen, now) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond) // an object storage read's latency
		return readStored(stored)(ctx, x, i)
	}
	whole := readRange(t, target, x, read, 0, target.Size)
	if int64(len(whole)) != target.Size {
		t.Fatalf("the directory's tar holds %d bytes, its download says %d", len(whole), target.Size)
	}
	if got := most.Load(); got != ExpandWorkers {
		t.Fatalf("at most %d chunk reads ran at once across the directory's files, want %d", got, ExpandWorkers)
	}
}
