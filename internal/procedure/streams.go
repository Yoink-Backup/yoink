package procedure

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync/atomic"

	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/stream"
)

// A step's artifacts never lie on the run volume: a capture step's standard output streams to the seal while the
// program writes it, and a later step's standard input streams from the fetch while the program reads it
// (internal/stream). A stream that fails kills the program at once, so it never acts on the rest of what it read or
// believes it wrote all of it, and the stream's failure is the step's.

// inputStream is a step's standard input: an artifact a stream brings, counted and hashed as the program reads it,
// against the point's record of it.
type inputStream struct {
	s    stream.Stream
	want Input
	seen tally
	kill func()
	// err is the stream's failure, which killed the program
	err   error
	ended bool
	// stopped tells that the program ended, so a read the stream's closing breaks is no failure
	stopped atomic.Bool
}

// Read implements io.Reader for the program's standard input: more bytes than the record, fewer, other bytes or a
// broken stream end the program before it sees the end of its input.
func (in *inputStream) Read(p []byte) (int, error) {
	if in.err != nil {
		return 0, in.err
	}
	n, err := in.s.Read(p)
	if in.stopped.Load() {
		return n, io.EOF
	}
	if over := in.seen.Bytes() + int64(n) - in.want.Bytes; over > 0 {
		// the program gets no byte beyond the record
		n -= int(over)
		_, _ = in.seen.Write(p[:n])
		in.fail(failure.Classed(failure.VerifyMismatch, fmt.Errorf("%s holds more than the %d bytes of its record", in.want.Path, in.want.Bytes)))
		return n, in.err
	}
	_, _ = in.seen.Write(p[:n])
	switch got := in.seen.Bytes(); {
	case errors.Is(err, io.EOF) && got < in.want.Bytes:
		in.fail(in.serverFailure(failure.Classed(failure.VerifyMismatch, fmt.Errorf("%s ended after %d of its %d bytes", in.want.Path, got, in.want.Bytes))))
	case errors.Is(err, io.EOF) && in.seen.Result().Digest != in.want.Digest:
		in.fail(failure.Classed(failure.VerifyMismatch, fmt.Errorf("%s does not match its record's SHA-256", in.want.Path)))
	case err != nil && !errors.Is(err, io.EOF):
		in.fail(in.serverFailure(fmt.Errorf("the stream of %s: %w", in.want.Path, err)))
	}
	if in.err != nil {
		return n, in.err
	}
	return n, err
}

// fail ends the program with the stream's failure.
func (in *inputStream) fail(err error) {
	in.err = err
	in.kill()
}

// serverFailure is the stream server's own failure, which says why the stream broke, else err.
func (in *inputStream) serverFailure(err error) error {
	if r, ok := in.result(); ok && r.Err() != nil {
		return classed(r)
	}
	return err
}

// result closes the stream and waits a while for its server's result.
func (in *inputStream) result() (stream.Result, bool) {
	if in.ended {
		return stream.Result{}, false
	}
	in.ended = true
	_ = in.s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), stream.Meet)
	defer cancel()
	r, ok, err := in.s.Result(ctx)
	return r, ok && err == nil
}

// failure is the stream's failure, nil for no stream.
func (in *inputStream) failure() error {
	if in == nil {
		return nil
	}
	return in.err
}

// finish checks the input once the program succeeded: a program that leaves its input unread failed itself, unless it
// reads it partly. The server's failure fails the step, unless it is only that the program stopped reading.
func (in *inputStream) finish(partial bool) error {
	r, ok := in.result()
	if in.err != nil {
		return in.err
	}
	got := in.seen.Result()
	switch {
	case got.Bytes < in.want.Bytes && partial:
		// a partial reader read what it needed; every chunk it read was checked against the point's index
		return nil
	case got.Bytes != in.want.Bytes:
		return failure.Classed(failure.ToolFailed, fmt.Errorf("the native command read %d of its input's %d bytes", got.Bytes, in.want.Bytes))
	case got.Digest != in.want.Digest:
		return failure.Classed(failure.VerifyMismatch, errors.New("the native command's input does not match its record"))
	case ok && r.Err() != nil:
		return classed(r)
	}
	return nil
}

// end closes the stream of a step that did not finish it.
func (in *inputStream) end() {
	if in != nil {
		in.result()
	}
}

// outputStream is a capture step's standard output: the artifact a stream takes to the seal, counted and hashed as the
// program writes it.
type outputStream struct {
	s    stream.Stream
	seen tally
	kill func()
	// err is the stream's failure, which killed the program
	err   error
	ended bool
}

// Write implements io.Writer for the program's standard output: a stream the seal stopped taking ends the program.
func (o *outputStream) Write(p []byte) (int, error) {
	if o.err != nil {
		return 0, o.err
	}
	n, err := o.s.Write(p)
	_, _ = o.seen.Write(p[:n])
	if err != nil {
		o.err = fmt.Errorf("the seal stopped taking the artifact after %d bytes: %w", o.seen.Bytes(), err)
		o.kill()
		return n, o.err
	}
	return n, nil
}

// result closes the stream and waits for its server's result: within ctx, which may take the seal's last uploads.
func (o *outputStream) result(ctx context.Context) (stream.Result, bool, error) {
	if o.ended {
		return stream.Result{}, false, nil
	}
	o.ended = true
	_ = o.s.Close()
	return o.s.Result(ctx)
}

// failure is the stream's failure, with the seal's own reason where it gave one; nil for no stream.
func (o *outputStream) failure() error {
	if o == nil || o.err == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), stream.Meet)
	defer cancel()
	if r, ok, err := o.result(ctx); err == nil && ok && r.Err() != nil {
		return classed(r)
	}
	return o.err
}

// finish ends the stream once the program succeeded and returns what it wrote, which the seal must have taken whole.
func (o *outputStream) finish(ctx context.Context) (stream.Result, error) {
	r, ok, err := o.result(ctx)
	if err != nil {
		return stream.Result{}, err
	}
	wrote := o.seen.Result()
	switch {
	case wrote.Err() != nil:
		return stream.Result{}, failure.Classed(failure.ToolFailed, fmt.Errorf("the native command wrote no directory's tar: %w", wrote.Err()))
	case !ok:
		// a replay's own stream, which its runner checks
	case r.Err() != nil:
		return stream.Result{}, classed(r)
	case r.Bytes != wrote.Bytes || r.Digest != wrote.Digest:
		return stream.Result{}, failure.Classed(failure.VerifyMismatch, fmt.Errorf("the seal took %d bytes other than the %d the native command wrote", r.Bytes, wrote.Bytes))
	}
	return wrote, nil
}

// end closes the stream of a step that did not finish it.
func (o *outputStream) end() {
	if o == nil || o.ended {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stream.Meet)
	defer cancel()
	_, _, _ = o.result(ctx)
}

// programStreams joins a program's standard input and output to its step's streams through pipes of their own, which the
// runner copies itself: a stream server that is slow to take the program's last bytes holds back nothing of the
// program's end (exec's WaitDelay would close the program's pipes then and lose them), and the program's end stops
// its input's stream at once.
type programStreams struct {
	in  *inputStream
	out *outputStream
	// the program's ends of the pipes, which the runner closes once it started, and the runner's own
	inChild, inOwn, outChild, outOwn *os.File
	fed, drained                     chan error
}

// attach gives the program the pipes of its streams, each grown to hold a chunk of the repository as a stream's pipe
// does (stream.PipeBuffer).
func (p *programStreams) attach(cmd *exec.Cmd) error {
	if p.in != nil {
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		stream.GrowPipe(w)
		p.inChild, p.inOwn, cmd.Stdin = r, w, r
	}
	if p.out != nil {
		r, w, err := os.Pipe()
		if err != nil {
			p.close()
			return err
		}
		stream.GrowPipe(w)
		p.outChild, p.outOwn, cmd.Stdout = w, r, w
	}
	return nil
}

// started copies the streams once the program runs: its input into its pipe, its output's pipe into the stream.
func (p *programStreams) started() {
	p.closeChild()
	if p.in != nil {
		p.fed = make(chan error, 1)
		go func() {
			_, err := copyChunks(p.inOwn, p.in)
			_ = p.inOwn.Close()
			p.fed <- err
		}()
	}
	if p.out != nil {
		p.drained = make(chan error, 1)
		go func() {
			_, err := copyChunks(p.out, p.outOwn)
			p.drained <- err
		}()
	}
}

// ended waits, once the program ended, for its output's last bytes to reach the stream (within ctx: a process the
// program left behind may hold the pipe), and stops its input.
func (p *programStreams) ended(ctx context.Context) {
	p.closeChild()
	if p.drained != nil {
		select {
		case <-p.drained:
		case <-ctx.Done():
			_ = p.outOwn.Close()
			<-p.drained
		}
	}
	if p.fed != nil {
		p.in.stopped.Store(true)
		_ = p.inOwn.Close()
		_ = p.in.s.Close()
		<-p.fed
	}
	p.close()
}

// copyChunks copies src to dst in pieces of up to stream.PipeBuffer bytes, so that the runner, its tally and the
// program each wake once per chunk of the repository, not once per 32 KiB of io.Copy's buffer. It hides the pipes'
// ReadFrom and WriteTo, which would copy through a buffer of their own.
func copyChunks(dst io.Writer, src io.Reader) (int64, error) {
	return io.CopyBuffer(struct{ io.Writer }{dst}, struct{ io.Reader }{src}, make([]byte, stream.PipeBuffer))
}

func (p *programStreams) closeChild() {
	for _, f := range []*os.File{p.inChild, p.outChild} {
		if f != nil {
			_ = f.Close()
		}
	}
}

func (p *programStreams) close() {
	p.closeChild()
	for _, f := range []*os.File{p.inOwn, p.outOwn} {
		if f != nil {
			_ = f.Close()
		}
	}
}

// classed is a stream server's failure in the class it named, else the platform's.
func classed(r stream.Result) error {
	class := failure.PlatformError
	if failure.Known(r.Class) {
		class = failure.Class(r.Class)
	}
	return failure.Classed(class, r.Err())
}
