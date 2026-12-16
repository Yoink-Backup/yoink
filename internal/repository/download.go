package repository

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/dirtar"
)

// A download reads a chunked point's files without restoring the point: one file, or the tar of all of them exactly as
// Expand writes their entries, in ranges, so that a reader can fetch a large file in requests of bounded length. Only
// the chunks a range covers are read, each decompressed and checked against its size and SHA-256; a range that covers
// a whole file is checked against the file's SHA-256 as well.

// tarBlock is the size of a tar block, to which every entry is padded.
const tarBlock = 512

// FileHeader is the tar header of a chunked point's file, point/<path>, as Expand and a point's tar write it.
func FileHeader(f ChunkedFile) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeReg, Name: "point/" + f.Path, Size: f.Size, Mode: 0o644, ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatPAX}
}

// Download is what one download reads: a file of a point or the tar of its files, as a sequence of segments.
type Download struct {
	// Size is the download's length in bytes; Digest the file's SHA-256 (sha256:<hex>), empty for a tar.
	Size   int64
	Digest string
	// Decompressed, when set, is told how long each chunk read for the download took to decompress and check.
	Decompressed func(took time.Duration)
	// ReadAhead bounds how far the download reads ahead of the chunk it writes; the zero ReadAhead is the default. Within
	// it, the download keeps as many reads in flight as the store answers without its reads slowing down (readLimit).
	ReadAhead ReadAhead
	// Window, when set, is told the reads the download keeps in flight each time that changes.
	Window func(reads int)
	parts  []segment
}

// segment is one stretch of a download: literal bytes (a tar header or padding) or one of the index's files.
type segment struct {
	literal []byte
	file    int // the index's file when literal is nil
	size    int64
}

// FileDownload is the download of the point's file at path.
func FileDownload(x *ChunkIndex, path string) (*Download, error) {
	for i, f := range x.Files {
		if f.Path == path {
			return &Download{Size: f.Size, Digest: f.Digest, parts: []segment{{file: i, size: f.Size}}}, nil
		}
	}
	return nil, fmt.Errorf("the point holds no file %s", path)
}

// DirectoryFiles are the files of the point's directory artifact at dir, each with its path below dir, its size and
// its SHA-256 as the point's index records them, in path order: the listing whose digest is the directory's.
func DirectoryFiles(x *ChunkIndex, dir string) ([]dirtar.File, error) {
	files, _, err := directoryFiles(x, dir)
	return dirtar.Sorted(files), err
}

// directoryFiles are the files below dir and where the index holds each.
func directoryFiles(x *ChunkIndex, dir string) ([]dirtar.File, map[string]int, error) {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	at := map[string]int{}
	var files []dirtar.File
	for i, f := range x.Files {
		if rel, ok := strings.CutPrefix(f.Path, prefix); ok {
			at[rel] = i
			files = append(files, dirtar.File{Path: rel, Size: f.Size, Digest: f.Digest})
		}
	}
	if len(files) == 0 && !slices.ContainsFunc(x.Directories, func(d string) bool { return d == strings.TrimSuffix(dir, "/") }) {
		return nil, nil, fmt.Errorf("the point holds no directory %s", dir)
	}
	return files, at, nil
}

// DirectoryDownload is the download of the point's directory artifact at dir as its read-back (internal/dirtar): every
// file below dir in path order, as a tar. Its Digest is the directory's listing digest.
func DirectoryDownload(x *ChunkIndex, dir string) (*Download, error) {
	files, at, err := directoryFiles(x, dir)
	if err != nil {
		return nil, err
	}
	d := &Download{Digest: dirtar.ListingDigest(files)}
	add := func(s segment) {
		d.parts = append(d.parts, s)
		d.Size += s.size
	}
	for _, f := range dirtar.Sorted(files) {
		header := dirtar.HeaderBytes(f)
		add(segment{literal: header, size: int64(len(header))})
		add(segment{file: at[f.Path], size: f.Size})
		if pad := dirtar.Padding(f.Size); pad > 0 {
			add(segment{literal: make([]byte, pad), size: pad})
		}
	}
	add(segment{literal: make([]byte, dirtar.End), size: dirtar.End})
	return d, nil
}

// TarDownload is the download of all the point's files as one tar, each entry as Expand writes it and the tar's end.
func TarDownload(x *ChunkIndex) *Download {
	d := &Download{}
	add := func(s segment) {
		d.parts = append(d.parts, s)
		d.Size += s.size
	}
	for i, f := range x.Files {
		var header bytes.Buffer
		// a tar writer writes an entry's header blocks at once; the entry's body follows from the chunks
		if err := tar.NewWriter(&header).WriteHeader(FileHeader(f)); err != nil {
			panic(fmt.Sprintf("the tar header of a validated index's file: %v", err))
		}
		add(segment{literal: header.Bytes(), size: int64(header.Len())})
		add(segment{file: i, size: f.Size})
		if pad := (tarBlock - f.Size%tarBlock) % tarBlock; pad > 0 {
			add(segment{literal: make([]byte, pad), size: pad})
		}
	}
	add(segment{literal: make([]byte, 2*tarBlock), size: 2 * tarBlock})
	return d
}

// WriteRange writes length bytes of the download from offset to w: literal bytes as they are, a file's bytes from its
// chunks, which it reads ahead of the one it writes across the download's files, as many as its ReadAhead allows, and
// checks each file whose whole the range covers against its SHA-256. A download from a store of high latency so
// streams at what many reads in flight carry, not at one read's latency per few chunks. Each chunk is decrypted,
// decompressed and checked by its own read; a file's SHA-256 is taken in order beside the writes (wholeHasher), and
// its last bytes are written only once it matched.
func (d *Download) WriteRange(ctx context.Context, w io.Writer, x *ChunkIndex, read ChunkReader, offset, length int64) (int64, error) {
	if offset < 0 || length < 0 {
		return 0, errors.New("a download's range starts and lasts at least at 0")
	}
	if offset >= d.Size || length == 0 {
		return 0, nil
	}
	steps := d.steps(x, offset, offset+min(length, d.Size-offset))
	window := d.ReadAhead.window()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		data []byte
		err  error
	}
	// pending holds each started read's result, under mu; reading counts the reads that have not ended, held the
	// plaintext bytes of the chunks read or being read that the writer has not taken yet
	var mu sync.Mutex
	pending := make([]chan result, len(steps))
	next := 0 // the next step whose chunk no read started for
	var reading int
	var held int64
	ended := false // the writer returned: start no more reads
	limit := newReadLimit(window, d.Window)
	// fill starts reads, in order, while fewer than the window's reads have not ended and the chunks held stay within
	// its bytes; one chunk is always held, however large. It runs whenever a read ends and whenever the writer takes a
	// chunk, so the reads in flight stay at the window instead of waiting for the chunk the writer needs next.
	var fill func()
	fill = func() {
		mu.Lock()
		defer mu.Unlock()
		for ; next < len(steps) && !ended; next++ {
			if steps[next].literal != nil {
				continue
			}
			size := x.Chunks[steps[next].chunk].Size
			if reading >= limit.chunks() || (held > 0 && held+size > window.Bytes) {
				return
			}
			k := next
			ch := make(chan result, 1)
			pending[k] = ch
			reading++
			held += size
			go func() {
				c := x.Chunks[steps[k].chunk]
				stored, err := read(ctx, x, steps[k].chunk)
				if err == nil {
					limit.ended()
					began := time.Now()
					stored, err = Decompress(stored, c)
					if d.Decompressed != nil {
						d.Decompressed(time.Since(began))
					}
				}
				ch <- result{stored, err}
				mu.Lock()
				reading--
				mu.Unlock()
				fill()
			}()
		}
	}
	defer func() {
		mu.Lock()
		ended = true
		mu.Unlock()
	}()
	fill()
	whole := newWholeHasher()
	defer whole.stop()
	hashing := false // whether the file being written is checked against its SHA-256
	var written int64
	for k, st := range steps {
		part := st.literal
		if part == nil {
			mu.Lock()
			ch := pending[k] // started: every chunk before it was taken, so neither the window nor its bytes held it back
			mu.Unlock()
			if ch == nil {
				return written, errors.New("a download's next chunk was never read")
			}
			res := <-ch
			mu.Lock()
			pending[k] = nil
			held -= x.Chunks[st.chunk].Size
			mu.Unlock()
			if res.err != nil {
				return written, res.err
			}
			fill()
			part = res.data[st.from:st.to]
			f := x.Files[st.file]
			if st.first {
				hashing = st.whole
			}
			if hashing {
				// A reader with the advertised length can finish before it sees a later error: the file's last bytes
				// wait for its SHA-256, the bytes before them are written while it is taken.
				if !st.last {
					whole.add(part, st.first)
				} else if whole.sum(part, st.first) != f.Digest {
					return written, fmt.Errorf("file %s does not match its SHA-256 in the chunk index", f.Path)
				}
			}
		}
		n, err := w.Write(part)
		written += int64(n)
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// Chunks are the index's chunks that WriteRange reads for length bytes of the download from offset, in the order it
// reads them: a reader that fetches what it needs for a chunk ahead of the read, such as its grant, fetches it in this
// order. A chunk the range covers twice is in it twice.
func (d *Download) Chunks(x *ChunkIndex, offset, length int64) []int {
	if offset < 0 || length <= 0 || offset >= d.Size {
		return nil
	}
	var chunks []int
	for _, st := range d.steps(x, offset, offset+min(length, d.Size-offset)) {
		if st.literal == nil {
			chunks = append(chunks, st.chunk)
		}
	}
	return chunks
}

// step is one write of a download's range: literal bytes, or the stretch from to to of a chunk of one of the index's
// files; first and last mark a file's first and last stretch in the range, whole a file the range covers whole.
type step struct {
	literal            []byte
	file, chunk        int
	from, to           int64
	first, last, whole bool
}

// steps are the writes of the download's bytes from start to end, in order.
func (d *Download) steps(x *ChunkIndex, start, end int64) []step {
	var steps []step
	var at int64
	for _, s := range d.parts {
		if at >= end {
			break
		}
		from, to := max(start, at)-at, min(end, at+s.size)-at
		at += s.size
		if from >= to {
			continue
		}
		if s.literal != nil {
			steps = append(steps, step{literal: s.literal[from:to]})
			continue
		}
		f := x.Files[s.file]
		first := len(steps)
		var in int64
		for _, n := range f.Chunks {
			if in >= to {
				break
			}
			size := x.Chunks[n].Size
			if in+size > from {
				steps = append(steps, step{file: s.file, chunk: n, from: max(from, in) - in, to: min(to, in+size) - in})
			}
			in += size
		}
		if len(steps) > first {
			whole := from == 0 && to == f.Size
			steps[first].first, steps[first].whole = true, whole
			steps[len(steps)-1].last = true
		}
	}
	return steps
}

// wholeHasher takes a file's SHA-256 in a goroutine of its own, over the parts it is given in order, so that a
// download's writer, which writes every byte of the download one after the other, does not also hash them: the hash
// of one part runs while the writer writes it. It holds at most wholeQueue parts that it has not hashed yet.
type wholeHasher struct {
	parts chan wholePart
	done  chan struct{}
}

// wholePart is a part of a file for the hasher: first begins a file, and sum, when set, takes the file's digest
// (sha256:<hex>) once part is hashed.
type wholePart struct {
	part  []byte
	first bool
	sum   chan string
}

// wholeQueue is how many parts the writer may be ahead of the hasher.
const wholeQueue = 4

func newWholeHasher() *wholeHasher {
	w := &wholeHasher{parts: make(chan wholePart, wholeQueue), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		var h hash.Hash
		for p := range w.parts {
			if p.first || h == nil {
				h = sha256.New()
			}
			h.Write(p.part)
			if p.sum != nil {
				p.sum <- fmt.Sprintf("sha256:%x", h.Sum(nil))
			}
		}
	}()
	return w
}

// add hashes part, the first of a file when first, after the parts given before it.
func (w *wholeHasher) add(part []byte, first bool) { w.parts <- wholePart{part: part, first: first} }

// sum hashes part, a file's last, after the parts given before it and answers the file's digest.
func (w *wholeHasher) sum(part []byte, first bool) string {
	sum := make(chan string, 1)
	w.parts <- wholePart{part: part, first: first, sum: sum}
	return <-sum
}

// stop ends the hasher once it hashed what it holds.
func (w *wholeHasher) stop() {
	close(w.parts)
	<-w.done
}
