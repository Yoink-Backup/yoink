// Package stream carries an artifact between a procedure step and the platform's program that seals or fetches it,
// without the run volume holding the artifact: a capture step's standard output goes to the seal while the step writes
// it, and a restore, verify or into step reads the fetched point's artifact while the fetch reads it from the
// repository.
//
// In a cluster the step and the platform's program run in Pods of their own, on the node of the run volume, and meet in
// a directory of that volume (Dir): the step asks for a stream with a request file and a named pipe beside it, and the
// server (Serve) answers through that pipe and a result file. The pipe holds no more than the kernel's pipe buffer, so
// whichever side is slower holds the other back, and neither side needs room for the artifact. A replay on a
// workstation runs the step program's container with its standard input and output as the one stream (Stdio).
package stream

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"regexp"
	"strings"
	"time"
)

// The directions of a stream.
const (
	// Capture carries a capture step's standard output to the seal.
	Capture = "capture"
	// Restore carries an artifact of the fetched point to a step's standard input.
	Restore = "restore"
	// Carryable carries the listing of a directory artifact's files that the data set's newest point holds and the
	// capture may carry (dirtar.Listing) from the seal to a capture step, before its Capture stream.
	Carryable = "carryable"
	// Listing carries the listing of a directory artifact's files (dirtar.Listing: each file's path, size and SHA-256)
	// from the fetch's server to a step that reads the artifact, before its Restore stream.
	Listing = "listing"
)

// ErrNoListing is what an endpoint answers for a Listing stream it has no listing for: a replay's standard input.
var ErrNoListing = errors.New("the stream gives no listing of its files")

// PipeBuffer is the buffer each pipe of a stream asks for, the stream server's and the step program's, and the size of
// the copies between them: a chunk of the repository is about 1 MiB, and the kernel's default of 64 KiB had the two
// sides take turns at every 64 KiB, a write and a wakeup each.
const PipeBuffer = 1 << 20

// MaxListing bounds a Carryable stream's listing.
const MaxListing = 256 << 20

// Request is what a step asks of a stream server: the direction and the artifact's path below /point, and whether the
// artifact is a directory, which the stream carries as a tar (internal/dirtar).
type Request struct {
	Direction string `json:"direction"`
	Path      string `json:"path"`
	Directory bool   `json:"directory,omitempty"`
}

var pointPath = regexp.MustCompile(`^/point/([A-Za-z0-9_-][A-Za-z0-9._-]*/)*[A-Za-z0-9_-][A-Za-z0-9._-]*$`)

// Validate refuses an unknown direction or a path that is no file of the point.
func (r Request) Validate() error {
	if r.Direction != Capture && r.Direction != Restore && r.Direction != Carryable && r.Direction != Listing {
		return fmt.Errorf("a stream is %s, %s, %s or %s, not %q", Capture, Restore, Carryable, Listing, r.Direction)
	}
	if r.Direction == Carryable && !r.Directory {
		return errors.New("only a directory artifact has files to carry")
	}
	if r.Direction == Listing && !r.Directory {
		return errors.New("only a directory artifact has files to list")
	}
	if !pointPath.MatchString(r.Path) {
		return fmt.Errorf("a stream carries a file of /point, not %q", r.Path)
	}
	return nil
}

// Result is what a stream server did with a stream: the bytes it took or gave and their SHA-256 (sha256:<hex>), or why
// it failed, with the failure's class when it has one.
type Result struct {
	Bytes  int64  `json:"bytes"`
	Digest string `json:"digest,omitempty"`
	Error  string `json:"error,omitempty"`
	Class  string `json:"class,omitempty"`
}

// Err is the result's failure, nil when the server succeeded.
func (r Result) Err() error {
	if r.Error == "" {
		return nil
	}
	return &Failed{Message: r.Error, Class: r.Class}
}

// Failed is a stream server's failure as its result reports it.
type Failed struct {
	Message, Class string
}

func (f *Failed) Error() string { return "the stream server: " + f.Message }

// Endpoint opens a step's streams.
type Endpoint interface {
	// Open asks for one stream: the step writes a Capture stream and reads a Restore stream.
	Open(ctx context.Context, req Request) (Stream, error)
}

// Stream is one open stream of a step.
type Stream interface {
	io.Reader
	io.Writer
	// Close ends the step's side: a Capture stream ends there, and a Restore stream the step stops reading.
	Close() error
	// Result waits for the server's account of the stream after Close: ok is false when the endpoint has no server
	// that gives one (Stdio).
	Result(ctx context.Context) (r Result, ok bool, err error)
}

// Counter counts and hashes what passes through it.
type Counter struct {
	n int64
	h hash.Hash
}

// NewCounter is an empty Counter.
func NewCounter() *Counter { return &Counter{h: sha256.New()} }

// Write implements io.Writer.
func (c *Counter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return c.h.Write(p)
}

// Bytes is how many bytes passed.
func (c *Counter) Bytes() int64 { return c.n }

// Result is what passed: its length and SHA-256.
func (c *Counter) Result() Result {
	return Result{Bytes: c.n, Digest: fmt.Sprintf("sha256:%x", c.h.Sum(nil))}
}

// Stdio is the endpoint of a step program whose container's standard input and output are its one stream, as a replay
// runs it: the step's command reads In or writes Out, and whoever runs the container checks what passed.
type Stdio struct {
	In  io.Reader
	Out io.Writer
	// used tells whether the one stream is taken
	used bool
}

// Open implements Endpoint: the first stream alone.
func (s *Stdio) Open(_ context.Context, req Request) (Stream, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if s.used {
		return nil, errors.New("a step program on standard input and output has one stream")
	}
	if req.Direction == Carryable {
		// a replay's capture has no newest point to carry from
		return &stdioStream{r: strings.NewReader(`{"files":[]}`)}, nil
	}
	if req.Direction == Listing {
		// a replay's standard input brings the artifact alone
		return nil, ErrNoListing
	}
	s.used = true
	if req.Direction == Capture {
		return &stdioStream{w: s.Out}, nil
	}
	return &stdioStream{r: s.In}, nil
}

type stdioStream struct {
	r io.Reader
	w io.Writer
}

func (s *stdioStream) Read(p []byte) (int, error) {
	if s.r == nil {
		return 0, errors.New("a capture stream is written")
	}
	return s.r.Read(p)
}

func (s *stdioStream) Write(p []byte) (int, error) {
	if s.w == nil {
		return 0, errors.New("a restore stream is read")
	}
	return s.w.Write(p)
}

func (s *stdioStream) Close() error { return nil }

func (s *stdioStream) Result(context.Context) (Result, bool, error) { return Result{}, false, nil }

// The waits of the named-pipe streams (dir.go).
var (
	// Pickup bounds how long a step waits for the server to take its request: the server runs from before the step's
	// Pod starts, so a request it leaves untaken means it is gone.
	Pickup = 10 * time.Minute
	// Meet bounds how long a server that took a request waits for the step to open its end of the pipe, which the step
	// does right after it asked.
	Meet = time.Minute
	// poll is how often a side looks for the other's files.
	poll = 100 * time.Millisecond
)
