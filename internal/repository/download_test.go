package repository

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// A directory of small files, one chunk each, downloads with ReadAheadChunks chunk reads at once across its files, as
// a file of many chunks does within itself: a restore of a snapshot repository's many small files waits on one read's
// latency per ReadAheadChunks files, not per file.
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
	if got := most.Load(); got != ReadAheadChunks {
		t.Fatalf("at most %d chunk reads ran at once across the directory's files, want %d", got, ReadAheadChunks)
	}
}

// latencyReader reads chunks as an object store does that answers each read after latency, counting the reads and
// the plaintext bytes in flight at once.
type latencyReader struct {
	read                ChunkReader
	latency             time.Duration
	running, most       atomic.Int32
	inFlight, mostBytes atomic.Int64
}

func (l *latencyReader) chunk(ctx context.Context, x *ChunkIndex, i int) ([]byte, error) {
	size := x.Chunks[i].Size
	now, bytes := l.running.Add(1), l.inFlight.Add(size)
	defer func() { l.running.Add(-1); l.inFlight.Add(-size) }()
	for seen := l.most.Load(); now > seen && !l.most.CompareAndSwap(seen, now); seen = l.most.Load() {
	}
	for seen := l.mostBytes.Load(); bytes > seen && !l.mostBytes.CompareAndSwap(seen, bytes); seen = l.mostBytes.Load() {
	}
	time.Sleep(l.latency)
	return l.read(ctx, x, i)
}

// A download from a store that answers each read after 250 ms keeps ReadAheadChunks reads in flight and streams tens
// of MB/s: with four, which carry at most 16 MB/s of 1 MiB chunks, a restore of a 333 GB point outlasted its step's
// deadline.
func TestADownloadStreamsFastFromAStoreOfHighLatency(t *testing.T) {
	if testing.Short() {
		t.Skip("reads 128 MiB with 250 ms a read")
	}
	if raceDetector {
		t.Skip("the race detector slows the chunks' decryption tenfold: a throughput measured under it says nothing")
	}
	files := map[string][]byte{}
	var names []string
	for i := range 128 {
		name := "repository/" + strconv.Itoa(i)
		files[name] = randomBytes(uint64(i+1), 1<<20)
		names = append(names, name)
	}
	archive, checks, stored := chunkedPoint(t, files, names)
	x := indexOf(t, archive, checks)
	target, err := DirectoryDownload(x, "repository")
	if err != nil {
		t.Fatal(err)
	}
	l := &latencyReader{read: readStored(stored), latency: 250 * time.Millisecond}
	start := time.Now()
	whole := readRange(t, target, x, l.chunk, 0, target.Size)
	took := time.Since(start)
	rate := float64(len(whole)) / took.Seconds() / 1e6
	t.Logf("%d MB in %s: %.0f MB/s with %d reads in flight at most", len(whole)/1e6, took.Round(time.Millisecond), rate, l.most.Load())
	if l.most.Load() != ReadAheadChunks || rate < 40 {
		t.Fatalf("a download from a store of 250 ms a read streamed %.0f MB/s with %d reads in flight", rate, l.most.Load())
	}
}

// Its reads in flight hold at most ReadAheadBytes of chunks, however large they are, so a fetch stays within a 512Mi
// worker: eight of the largest chunks, not thirty-two.
func TestADownloadsReadsInFlightStayWithinItsBytes(t *testing.T) {
	files := map[string][]byte{}
	var names []string
	for i := range 12 {
		name := "repository/" + strconv.Itoa(i)
		files[name] = bytes.Repeat([]byte{byte(i)}, MaxChunk-i) // one largest chunk each, compressed to little
		names = append(names, name)
	}
	archive, checks, stored := chunkedPoint(t, files, names)
	x := indexOf(t, archive, checks)
	target, err := DirectoryDownload(x, "repository")
	if err != nil {
		t.Fatal(err)
	}
	l := &latencyReader{read: readStored(stored), latency: 20 * time.Millisecond}
	readRange(t, target, x, l.chunk, 0, target.Size)
	if got := l.mostBytes.Load(); got > ReadAheadBytes {
		t.Fatalf("%d MiB of chunks were in flight at once, more than %d MiB", got>>20, ReadAheadBytes>>20)
	}
	if l.most.Load() < 2 {
		t.Fatalf("only %d read ran at once", l.most.Load())
	}
}

// A download tells its Decompressed hook how long each chunk it read took to decompress and check, once a chunk.
func TestADownloadTimesEachChunksDecompression(t *testing.T) {
	files := map[string][]byte{"dump": randomBytes(9, 6<<20)}
	archive, checks, stored := chunkedPoint(t, files, []string{"dump"})
	x := indexOf(t, archive, checks)
	target, err := FileDownload(x, "dump")
	if err != nil {
		t.Fatal(err)
	}
	var timed atomic.Int64
	target.Decompressed = func(took time.Duration) {
		if took < 0 {
			t.Errorf("a decompression took %v", took)
		}
		timed.Add(1)
	}
	if got := readRange(t, target, x, readStored(stored), 0, target.Size); !bytes.Equal(got, files["dump"]) {
		t.Fatal("the whole file did not come back")
	}
	if n := timed.Load(); n != int64(len(x.Files[0].Chunks)) {
		t.Fatalf("timed %d decompressions of %d chunks", n, len(x.Files[0].Chunks))
	}
}

// A download names the chunks it reads in the order it reads them: a directory's in its files' path order, whatever
// the index's order, and a range's those that hold its bytes only.
func TestADownloadNamesItsChunksInTheOrderItReadsThem(t *testing.T) {
	files := map[string][]byte{}
	var names []string
	for i := range 12 {
		name := "repository/" + strconv.Itoa(100+i)
		files[name] = randomBytes(uint64(i+1), 4096)
		names = append([]string{name}, names...) // chunked in the reverse of the path order
	}
	archive, checks, stored := chunkedPoint(t, files, names)
	x := indexOf(t, archive, checks)
	target, err := DirectoryDownload(x, "repository")
	if err != nil {
		t.Fatal(err)
	}
	var want []int
	for _, name := range slices.Sorted(maps.Keys(files)) {
		for _, f := range x.Files {
			if f.Path == name {
				want = append(want, f.Chunks...)
			}
		}
	}
	if got := target.Chunks(x, 0, target.Size); !slices.Equal(got, want) || slices.IsSorted(got) {
		t.Fatalf("the directory's download reads chunks %v, want %v in its files' path order", got, want)
	}
	var mu sync.Mutex
	read := map[int]int{}
	counted := func(ctx context.Context, x *ChunkIndex, i int) ([]byte, error) {
		mu.Lock()
		read[i]++
		mu.Unlock()
		return readStored(stored)(ctx, x, i)
	}
	offset, length := target.Size/3, target.Size/4
	readRange(t, target, x, counted, offset, length)
	named := map[int]int{}
	for _, i := range target.Chunks(x, offset, length) {
		named[i]++
	}
	if !maps.Equal(named, read) || len(named) == 0 || len(named) == len(want) {
		t.Fatalf("a range read chunks %v, its download names %v", read, named)
	}
	if got := target.Chunks(x, target.Size, 10); got != nil {
		t.Fatalf("a range past the end names chunks %v", got)
	}
}

// A download keeps as many reads in flight as its window allows: a restore's stream server, whose memory allows a
// larger window than the default, hides a store's latency behind more reads at once.
func TestADownloadReadsAheadAsFarAsItsWindow(t *testing.T) {
	files := map[string][]byte{}
	var names []string
	for i := range 160 {
		name := "repository/" + strconv.Itoa(i)
		files[name] = randomBytes(uint64(i+1), 4096)
		names = append(names, name)
	}
	archive, checks, stored := chunkedPoint(t, files, names)
	x := indexOf(t, archive, checks)
	target, err := DirectoryDownload(x, "repository")
	if err != nil {
		t.Fatal(err)
	}
	target.ReadAhead = ReadAhead{Chunks: 128, Bytes: 256 << 20}
	l := &latencyReader{read: readStored(stored), latency: 50 * time.Millisecond}
	readRange(t, target, x, l.chunk, 0, target.Size)
	if got := l.most.Load(); got != 128 {
		t.Fatalf("at most %d chunk reads ran at once, want the window's 128", got)
	}
	target.ReadAhead = ReadAhead{Chunks: 128, Bytes: 40 << 10}
	l = &latencyReader{read: readStored(stored), latency: 5 * time.Millisecond}
	readRange(t, target, x, l.chunk, 0, target.Size)
	if got := l.mostBytes.Load(); got > 40<<10 {
		t.Fatalf("%d KiB of chunks were in flight at once, more than the window's 40 KiB", got>>10)
	}
}

// The window of a process grows with its memory limit, from the default that a 512Mi worker holds to at most
// MaxReadAhead, a tenth of the limit per stream.
func TestTheReadAheadWindowFollowsTheMemoryLimit(t *testing.T) {
	def := ReadAhead{Chunks: ReadAheadChunks, Bytes: ReadAheadBytes}
	for _, c := range []struct {
		limit   int64
		streams int
		want    ReadAhead
	}{
		{0, 2, def},                  // no limit known: the default
		{512 << 20 * 9 / 10, 2, def}, // a 512Mi container
		{2 << 30 * 9 / 10, 2, ReadAhead{Chunks: 184, Bytes: 2 << 30 * 9 / 10 / 10}},
		{2 << 30 * 9 / 10, 1, ReadAhead{Chunks: MaxReadAhead.Chunks, Bytes: 2 << 30 * 9 / 10 / 5}},
		{64 << 30, 2, MaxReadAhead},
	} {
		if got := ReadAheadFor(c.limit, c.streams); got != c.want {
			t.Errorf("a limit of %d MiB for %d streams: %+v, want %+v", c.limit>>20, c.streams, got, c.want)
		}
	}
}
