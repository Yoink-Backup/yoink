// Package dirtar is the stream form of a directory artifact (a procedure's artifact declared directory: true): the
// files below the artifact's path, carried between a step and the platform as one tar.
//
// A capture step writes a tar whose regular members become the directory's files, in any order. A member of size zero
// whose PAX records CarryDigest and CarrySize name a file of the data set's newest point carries that file into the new
// point without its bytes (Read reports it as carried). Directory members are ignored; any other member, a name that
// is not a plain relative path or a file named twice is refused.
//
// A step that reads the artifact gets its canonical tar (Write): every file in path order, a plain regular member named
// by its path, of mode 0644 and modification time zero, without PAX records, then the tar's end. Its length follows
// from the listing alone (Size), and the listing's digest (ListingDigest: the SHA-256 of each file's path, size and
// SHA-256) is what a point records of the artifact, since the platform never reads a carried file's bytes.
package dirtar

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The PAX records of a carried member: the carried file's SHA-256 (sha256:<hex>) and its size in bytes, decimal.
const (
	CarryDigest = "YOINK.carry.digest"
	CarrySize   = "YOINK.carry.size"
)

// File is one file of a directory artifact: its path relative to the directory, its size and its SHA-256
// (sha256:<hex>).
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

// Listing is the file a capture step reads (YOINK_CARRYABLE): the files of the newest point below the directory that
// the step may carry.
type Listing struct {
	Files []File `json:"files"`
}

const block = 512

var (
	segment = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
	digests = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// canonicalTime is the read-back's modification time of every file
	canonicalTime = time.Unix(0, 0).UTC()
)

// ValidPath tells whether p names a file below a directory artifact: '/'-separated segments of letters, digits, '.',
// '_' and '-', none starting with '.'.
func ValidPath(p string) bool {
	if p == "" || len(p) > 4096 {
		return false
	}
	for s := range strings.SplitSeq(p, "/") {
		if !segment.MatchString(s) {
			return false
		}
	}
	return true
}

// Header is the canonical tar header of a file of the read-back.
func Header(f File) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeReg, Name: f.Path, Size: f.Size, Mode: 0o644, ModTime: canonicalTime, Format: tar.FormatPAX}
}

// CarryHeader is the header of a member that carries f.
func CarryHeader(f File) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeReg, Name: f.Path, Size: 0, Mode: 0o644, ModTime: canonicalTime, Format: tar.FormatPAX,
		PAXRecords: map[string]string{CarryDigest: f.Digest, CarrySize: strconv.FormatInt(f.Size, 10)}}
}

// Sorted is a copy of files in path order.
func Sorted(files []File) []File {
	out := slices.Clone(files)
	slices.SortFunc(out, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// ListingDigest is the SHA-256 (sha256:<hex>) of the files' paths, sizes and SHA-256s in path order.
// It hashes the listing's JSON a file at a time, the bytes json.Marshal writes for the sorted files, without holding it.
func ListingDigest(files []File) string {
	sorted := Sorted(files)
	if sorted == nil {
		return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("null")))
	}
	h := sha256.New()
	h.Write([]byte{'['})
	for i, f := range sorted {
		raw, err := json.Marshal(f)
		if err != nil {
			panic(fmt.Sprintf("a listing: %v", err))
		}
		if i > 0 {
			h.Write([]byte{','})
		}
		h.Write(raw)
	}
	h.Write([]byte{']'})
	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}

// HeaderBytes are the bytes the read-back's header of f takes.
func HeaderBytes(f File) []byte {
	var b bytes.Buffer
	if err := tar.NewWriter(&b).WriteHeader(Header(f)); err != nil {
		panic(fmt.Sprintf("the header of a valid file: %v", err))
	}
	return b.Bytes()
}

// Padding is how many zero bytes follow a file of size n in a tar.
func Padding(n int64) int64 { return (block - n%block) % block }

// End is the length of a tar's end.
const End = 2 * block

// Size is the length of the read-back of files.
func Size(files []File) int64 {
	var n int64
	for _, f := range files {
		n += int64(len(HeaderBytes(f))) + f.Size + Padding(f.Size)
	}
	return n + End
}

// Write writes the read-back of files to w, each file's bytes through body, which must write exactly them.
func Write(w io.Writer, files []File, body func(File, io.Writer) error) error {
	for _, f := range Sorted(files) {
		if _, err := w.Write(HeaderBytes(f)); err != nil {
			return err
		}
		if err := body(f, w); err != nil {
			return err
		}
		if _, err := w.Write(make([]byte, Padding(f.Size))); err != nil {
			return err
		}
	}
	_, err := w.Write(make([]byte, End))
	return err
}

// Read reads a step's tar of a directory artifact from r and hands each file to each, in the stream's order: a
// carried file with its declared size and SHA-256 and no body, any other with its body, which each must read whole.
// It answers the listing in path order, the read files' SHA-256 as their bytes had it.
func Read(r io.Reader, each func(f File, carried bool, body io.Reader) error) ([]File, error) {
	return ReadDigested(r, func(f File, carried bool, body io.Reader) (string, error) {
		if carried {
			return f.Digest, each(f, true, nil)
		}
		sum := sha256.New()
		if err := each(f, false, io.TeeReader(body, sum)); err != nil {
			return "", err
		}
		return fmt.Sprintf("sha256:%x", sum.Sum(nil)), nil
	})
}

// ReadDigested reads a step's tar of a directory artifact as Read does, for a reader that hashes each file's bytes
// itself, such as the seal for its index: each answers the SHA-256 (sha256:<hex>) of the body it read whole, or of a
// carried file the declared one, and the listing holds that digest instead of Read hashing every byte again.
func ReadDigested(r io.Reader, each func(f File, carried bool, body io.Reader) (string, error)) ([]File, error) {
	t := tar.NewReader(r)
	seen := map[string]bool{}
	var files []File
	for {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the directory's tar: %w", err)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		name := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag != tar.TypeReg || !ValidPath(name) {
			return nil, fmt.Errorf("the directory's tar holds %q, which is no plain file below the directory", h.Name)
		}
		if seen[name] {
			return nil, fmt.Errorf("the directory's tar holds %s twice", name)
		}
		seen[name] = true
		d, carriedDigest := h.PAXRecords[CarryDigest]
		s, carriedSize := h.PAXRecords[CarrySize]
		f := File{Path: name, Size: h.Size}
		var body *countingReader
		if carriedDigest || carriedSize {
			size, err := strconv.ParseInt(s, 10, 64)
			if !carriedDigest || !carriedSize || err != nil || size < 0 || !digests.MatchString(d) || h.Size != 0 {
				return nil, fmt.Errorf("%s carries no file: a carried member holds no bytes and names the file's size and SHA-256", name)
			}
			f = File{Path: name, Size: size, Digest: d}
		} else {
			body = &countingReader{r: t}
		}
		var in io.Reader
		if body != nil {
			in = body
		}
		got, err := each(f, body == nil, in)
		if err != nil {
			return nil, err
		}
		if body != nil && body.n != h.Size {
			return nil, fmt.Errorf("%s was not read whole", name)
		}
		if !digests.MatchString(got) || (body == nil && got != f.Digest) {
			return nil, fmt.Errorf("%s has no SHA-256 of its bytes", name)
		}
		f.Digest = got
		files = append(files, f)
	}
	return Sorted(files), nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// Result is what a Counter found: the read-back's length and the listing's digest.
type Result struct {
	Bytes  int64
	Digest string
	Files  []File
}

// countBuffer is the piece in which a Counter reads a file's bytes: a chunk of the repository.
const countBuffer = 1 << 20

// Counter reads a directory artifact's tar as it passes, a step's capture or a read-back, and finds its listing.
type Counter struct {
	w     *io.PipeWriter
	n     int64
	done  chan struct{}
	files []File
	err   error
}

// NewCounter starts a Counter.
func NewCounter() *Counter {
	r, w := io.Pipe()
	c := &Counter{w: w, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		buf := make([]byte, countBuffer)
		files, err := Read(r, func(_ File, _ bool, body io.Reader) error {
			if body != nil {
				// in pieces as large as the writer's, which io.Discard's own 8 KiB would split into many reads of the pipe
				_, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, body, buf)
				return err
			}
			return nil
		})
		if err == nil {
			// what follows the tar's end, which a writer pads with
			_, err = io.Copy(io.Discard, r)
		}
		c.files, c.err = files, err
		_ = r.CloseWithError(err)
	}()
	return c
}

// Write implements io.Writer; a stream that is no directory's tar fails the write.
func (c *Counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if err != nil {
		<-c.done
		if c.err != nil {
			return n, c.err
		}
	}
	return n, err
}

// Bytes is how many bytes passed.
func (c *Counter) Bytes() int64 { return c.n }

// Result ends the counter and answers the listing: the read-back's length and the listing's digest.
func (c *Counter) Result() (Result, error) {
	_ = c.w.Close()
	<-c.done
	if c.err != nil {
		return Result{}, c.err
	}
	return Result{Bytes: Size(c.files), Digest: ListingDigest(c.files), Files: c.files}, nil
}
