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
	parts        []segment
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
// chunks, which it reads ahead of the one it writes across the download's files, as many as ReadAheadChunks and
// ReadAheadBytes allow, and checks each file whose whole the range covers against its SHA-256. A download from a store
// of high latency so streams at what many reads in flight carry, not at one read's latency per few chunks.
func (d *Download) WriteRange(ctx context.Context, w io.Writer, x *ChunkIndex, read ChunkReader, offset, length int64) (int64, error) {
	if offset < 0 || length < 0 {
		return 0, errors.New("a download's range starts and lasts at least at 0")
	}
	if offset >= d.Size || length == 0 {
		return 0, nil
	}
	steps := d.steps(x, offset, offset+min(length, d.Size-offset))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		data []byte
		err  error
	}
	pending := make([]chan result, len(steps))
	next := 0 // the next step whose chunk no read started for
	var inFlight int
	var inBytes int64
	// fill starts reads ahead while fewer than ReadAheadChunks are in flight and their plaintext stays within
	// ReadAheadBytes; one read always runs, however large its chunk
	fill := func() {
		for ; next < len(steps); next++ {
			if steps[next].literal != nil {
				continue
			}
			size := x.Chunks[steps[next].chunk].Size
			if inFlight >= ReadAheadChunks || (inFlight > 0 && inBytes+size > ReadAheadBytes) {
				return
			}
			k := next
			ch := make(chan result, 1)
			pending[k] = ch
			inFlight++
			inBytes += size
			go func() {
				c := x.Chunks[steps[k].chunk]
				stored, err := read(ctx, x, steps[k].chunk)
				if err == nil {
					began := time.Now()
					stored, err = Decompress(stored, c)
					if d.Decompressed != nil {
						d.Decompressed(time.Since(began))
					}
				}
				ch <- result{stored, err}
			}()
		}
	}
	fill()
	var whole hash.Hash
	var written int64
	for k, st := range steps {
		part := st.literal
		if part == nil {
			res := <-pending[k]
			pending[k] = nil
			inFlight--
			inBytes -= x.Chunks[st.chunk].Size
			if res.err != nil {
				return written, res.err
			}
			fill()
			part = res.data[st.from:st.to]
			f := x.Files[st.file]
			if st.first {
				whole = nil
				if st.whole {
					whole = sha256.New()
				}
			}
			if whole != nil {
				whole.Write(part)
				// A reader with the advertised length can finish before it sees a later error.
				if st.last && fmt.Sprintf("sha256:%x", whole.Sum(nil)) != f.Digest {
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
