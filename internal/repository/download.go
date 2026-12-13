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

// DirectoryDownload is the download of the point's directory artifact at dir as its read-back (internal/dirtar): every
// file below dir in path order, as a tar. Its Digest is the directory's listing digest.
func DirectoryDownload(x *ChunkIndex, dir string) (*Download, error) {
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
		return nil, fmt.Errorf("the point holds no directory %s", dir)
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

// WriteRange writes length bytes of the download from offset to w, fewer where the download ends first, and answers how
// many it wrote. It reads only the chunks of the range, through read.
func (d *Download) WriteRange(ctx context.Context, w io.Writer, x *ChunkIndex, read ChunkReader, offset, length int64) (int64, error) {
	if offset < 0 || length < 0 {
		return 0, errors.New("a download's range starts and lasts at least at 0")
	}
	if offset >= d.Size || length == 0 {
		return 0, nil
	}
	end := offset + min(length, d.Size-offset)
	var written, at int64
	for _, s := range d.parts {
		if at >= end {
			break
		}
		from, to := max(offset, at)-at, min(end, at+s.size)-at
		at += s.size
		if from >= to {
			continue
		}
		var n int64
		var err error
		if s.literal != nil {
			var k int
			k, err = w.Write(s.literal[from:to])
			n = int64(k)
		} else {
			n, err = writeFileRange(ctx, w, x, x.Files[s.file], from, to, read)
		}
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// writeFileRange writes bytes from to to of a chunked file, its chunks read ExpandWorkers ahead and written in order,
// and checks the file's SHA-256 when the range is the whole file.
func writeFileRange(ctx context.Context, w io.Writer, x *ChunkIndex, f ChunkedFile, from, to int64, read ChunkReader) (int64, error) {
	// the chunks the range covers, and where in the first one it starts
	type piece struct {
		chunk    int
		from, to int64
	}
	var pieces []piece
	var at int64
	for _, n := range f.Chunks {
		if at >= to {
			break
		}
		size := x.Chunks[n].Size
		if at+size > from {
			pieces = append(pieces, piece{n, max(from, at) - at, min(to, at+size) - at})
		}
		at += size
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		data []byte
		err  error
	}
	pending := make([]chan result, len(pieces))
	start := func(k int) {
		ch := make(chan result, 1)
		pending[k] = ch
		go func() {
			c := x.Chunks[pieces[k].chunk]
			stored, err := read(ctx, x, pieces[k].chunk)
			if err == nil {
				stored, err = Decompress(stored, c)
			}
			ch <- result{stored, err}
		}()
	}
	for k := range min(ExpandWorkers, len(pieces)) {
		start(k)
	}
	var whole hash.Hash
	if from == 0 && to == f.Size {
		whole = sha256.New()
	}
	var written int64
	for k, p := range pieces {
		res := <-pending[k]
		pending[k] = nil
		if res.err != nil {
			return written, res.err
		}
		if next := k + ExpandWorkers; next < len(pieces) {
			start(next)
		}
		part := res.data[p.from:p.to]
		if whole != nil {
			whole.Write(part)
			// A reader with the advertised length can finish before it sees a later error.
			if k == len(pieces)-1 && fmt.Sprintf("sha256:%x", whole.Sum(nil)) != f.Digest {
				return written, fmt.Errorf("file %s does not match its SHA-256 in the chunk index", f.Path)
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
