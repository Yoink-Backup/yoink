//go:build linux

package stream

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A stream of a Dir is three files of one ID: <id>.pipe, the named pipe the step makes; <id>.request, which the step
// writes once the pipe exists and the server renames to <id>.taken when it takes it; and <id>.result, which the server
// writes when it is done: for a Capture stream after the step closed the pipe, for a Restore stream before it closes
// it. The step removes the three when it is done. Every file of the directory is the step group's (mode 0660), so a step
// of any runtime user and the server meet there.

// Dir is the endpoint of a directory a stream server serves.
type Dir string

const fileMode = 0o660

// Open implements Endpoint: it makes the pipe, writes the request and opens its end of the pipe once the server opened
// its own, within Pickup.
func (d Dir) Open(ctx context.Context, req Request) (Stream, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	id := rand.Text()
	s := &dirStream{dir: string(d), id: id}
	if err := syscall.Mkfifo(s.file("pipe"), fileMode); err != nil {
		return nil, fmt.Errorf("the stream's pipe: %w", err)
	}
	// the mode a umask narrowed
	if err := os.Chmod(s.file("pipe"), fileMode); err != nil {
		s.remove()
		return nil, err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		s.remove()
		return nil, err
	}
	if err := writeFile(string(d), id+".request", raw); err != nil {
		s.remove()
		return nil, fmt.Errorf("the stream's request: %w", err)
	}
	flag := os.O_RDONLY
	if req.Direction == Capture {
		flag = os.O_WRONLY
	}
	opened, cancel := context.WithTimeout(ctx, Pickup)
	defer cancel()
	f, err := openPipe(opened, s.file("pipe"), flag)
	if err != nil {
		s.remove()
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("no stream server took the request for %s within %s", req.Path, Pickup)
		}
		return nil, err
	}
	s.f = f
	return s, nil
}

type dirStream struct {
	dir, id string
	f       *os.File
	closed  bool
}

func (s *dirStream) file(kind string) string { return filepath.Join(s.dir, s.id+"."+kind) }

func (s *dirStream) Read(p []byte) (int, error)  { return s.f.Read(p) }
func (s *dirStream) Write(p []byte) (int, error) { return s.f.Write(p) }

func (s *dirStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	return s.f.Close()
}

// Result implements Stream: it waits for the server's result file, then removes the stream's files.
func (s *dirStream) Result(ctx context.Context) (Result, bool, error) {
	defer s.remove()
	for {
		raw, err := os.ReadFile(s.file("result"))
		if err == nil {
			var r Result
			if err := json.Unmarshal(raw, &r); err != nil {
				return Result{}, false, fmt.Errorf("the stream's result: %w", err)
			}
			return r, true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return Result{}, false, err
		}
		select {
		case <-ctx.Done():
			return Result{}, false, fmt.Errorf("the stream server gave no result: %w", ctx.Err())
		case <-time.After(poll):
		}
	}
}

func (s *dirStream) remove() {
	for _, kind := range []string{"pipe", "request", "taken", "result"} {
		_ = os.Remove(s.file(kind))
	}
}

// Handler serves one stream: it reads a Capture stream from pipe, or writes a Restore stream to it, and returns what it
// did. A Handler that fails returns a Result with its Error.
type Handler func(ctx context.Context, req Request, pipe io.ReadWriter) Result

// Serve serves the requests of dir until ctx ends, at most parallel at once, and answers nil then. A request it cannot
// read or refuses gets a result with the reason.
func Serve(ctx context.Context, dir string, parallel int, h Handler) error {
	if parallel < 1 {
		return errors.New("a stream server serves at least one stream at once")
	}
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			id, ok := strings.CutSuffix(e.Name(), ".request")
			if !ok || !e.Type().IsRegular() {
				continue
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
			// the rename takes the request once, whichever server or pass sees it
			if err := os.Rename(filepath.Join(dir, id+".request"), filepath.Join(dir, id+".taken")); err != nil {
				<-slots
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				serveOne(ctx, dir, id, h)
			}()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(poll):
		}
	}
}

// serveOne answers one taken request.
func serveOne(ctx context.Context, dir, id string, h Handler) {
	var req Request
	raw, err := os.ReadFile(filepath.Join(dir, id+".taken"))
	if err == nil {
		err = json.Unmarshal(raw, &req)
	}
	if err == nil {
		err = req.Validate()
	}
	flag := os.O_WRONLY
	if req.Direction == Capture {
		flag = os.O_RDONLY
	}
	var f *os.File
	if err == nil {
		met, cancel := context.WithTimeout(ctx, Meet)
		f, err = openPipe(met, filepath.Join(dir, id+".pipe"), flag)
		cancel()
	}
	if err == nil {
		growPipe(f)
	}
	if err != nil {
		// the step that asked may be gone; a result tells one that is not
		_ = writeResult(dir, id, Result{Error: err.Error()})
		return
	}
	r := h(ctx, req, f)
	if req.Direction == Capture {
		// a Capture stream's step closed its end before the server read the end of it
		_ = f.Close()
		_ = writeResult(dir, id, r)
		return
	}
	// a Restore stream's result is there when the step reads the end of the stream
	_ = writeResult(dir, id, r)
	_ = f.Close()
}

func writeResult(dir, id string, r Result) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return writeFile(dir, id+".result", raw)
}

// writeFile writes a file of the directory whole: under a temporary name first, then renamed.
func writeFile(dir, name string, body []byte) error {
	tmp := filepath.Join(dir, "."+name+"."+rand.Text())
	if err := os.WriteFile(tmp, body, fileMode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, fileMode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// openPipe opens one end of a named pipe, which waits for the other end, until ctx ends: then it opens the other end
// itself, without waiting, to release the open, and closes both.
func openPipe(ctx context.Context, name string, flag int) (*os.File, error) {
	type opened struct {
		f   *os.File
		err error
	}
	done := make(chan opened, 1)
	go func() {
		f, err := os.OpenFile(name, flag, 0)
		done <- opened{f, err}
	}()
	select {
	case o := <-done:
		return o.f, o.err
	case <-ctx.Done():
	}
	other := os.O_WRONLY | syscall.O_NONBLOCK
	if flag == os.O_WRONLY {
		other = os.O_RDONLY | syscall.O_NONBLOCK
	}
	for {
		// a writer opens without waiting only once a reader waits, which the open above may not do yet
		if f, err := os.OpenFile(name, other, 0); err == nil {
			o := <-done
			_ = f.Close()
			if o.f != nil {
				_ = o.f.Close()
			}
			return nil, ctx.Err()
		}
		select {
		case o := <-done:
			if o.f != nil {
				_ = o.f.Close()
			}
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

var _ Endpoint = Dir("")

// PipeBuffer is the buffer a stream server asks of each stream's pipe: a chunk of the repository is about 1 MiB, and
// the kernel's default of 64 KiB had the server and the step take turns at every 64 KiB, a write and a wakeup each.
const PipeBuffer = 1 << 20

// fSetPipeSize is Linux's fcntl F_SETPIPE_SZ, which package syscall does not name.
const fSetPipeSize = 1031

// growPipe asks the kernel for a pipe buffer of PipeBuffer bytes; a pipe keeps its buffer where the kernel refuses,
// e.g. over /proc/sys/fs/pipe-max-size, which only slows the stream.
func growPipe(f *os.File) {
	if c, err := f.SyscallConn(); err == nil {
		_ = c.Control(func(fd uintptr) {
			_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, fd, fSetPipeSize, PipeBuffer)
		})
	}
}
