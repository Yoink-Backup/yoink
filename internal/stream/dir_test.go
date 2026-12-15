//go:build linux

package stream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// serve runs a server on a new directory with h until the test ends.
func serve(t *testing.T, parallel int, h Handler) Dir {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, dir, parallel, h) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return Dir(dir)
}

// data is n bytes that no two places of repeat.
func data(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

func counted(b []byte) Result {
	c := NewCounter()
	c.Write(b)
	return c.Result()
}

// A capture stream carries what the step writes to the server, which accounts for it after the step closed its end.
func TestACaptureStreamCarriesTheStepsOutputToTheServer(t *testing.T) {
	var got bytes.Buffer
	d := serve(t, 1, func(_ context.Context, req Request, pipe io.ReadWriter) Result {
		if req.Direction != Capture || req.Path != "/point/dump" {
			return Result{Error: "unexpected request"}
		}
		c := NewCounter()
		if _, err := io.Copy(io.MultiWriter(&got, c), pipe); err != nil {
			return Result{Error: err.Error()}
		}
		return c.Result()
	})
	want := data(8 << 20)
	s, err := d.Open(t.Context(), Request{Direction: Capture, Path: "/point/dump"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(want); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	r, ok, err := s.Result(t.Context())
	if err != nil || !ok || r != counted(want) || !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("%+v %v %v, %d bytes", r, ok, err, got.Len())
	}
	if entries, _ := os.ReadDir(string(d)); len(entries) != 0 {
		t.Fatalf("the stream left %v", entries)
	}
}

// A restore stream carries what the server writes to the step, and the server's result is there at its end.
func TestARestoreStreamCarriesTheServersArtifactToTheStep(t *testing.T) {
	want := data(5<<20 + 3)
	d := serve(t, 2, func(_ context.Context, req Request, pipe io.ReadWriter) Result {
		c := NewCounter()
		if _, err := io.Copy(io.MultiWriter(pipe, c), bytes.NewReader(want)); err != nil {
			return Result{Error: err.Error()}
		}
		return c.Result()
	})
	s, err := d.Open(t.Context(), Request{Direction: Restore, Path: "/point/objects.tar"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
	_ = s.Close()
	if r, ok, err := s.Result(t.Context()); err != nil || !ok || r != counted(want) {
		t.Fatalf("%+v %v %v", r, ok, err)
	}
}

// A server that fails in the middle of a capture stream stops the step's writes, and its result says why.
func TestAServerThatFailsStopsTheStepsWrites(t *testing.T) {
	d := serve(t, 1, func(_ context.Context, _ Request, pipe io.ReadWriter) Result {
		_, _ = io.CopyN(io.Discard, pipe, 1<<20)
		return Result{Error: "the repository refused a chunk", Class: "StorageUnavailable"}
	})
	s, err := d.Open(t.Context(), Request{Direction: Capture, Path: "/point/dump"})
	if err != nil {
		t.Fatal(err)
	}
	_, werr := io.Copy(s, bytes.NewReader(data(64<<20)))
	if werr == nil {
		t.Fatal("the step wrote its whole output to a server that stopped reading")
	}
	_ = s.Close()
	r, ok, err := s.Result(t.Context())
	var failed *Failed
	if err != nil || !ok || !errors.As(r.Err(), &failed) || failed.Class != "StorageUnavailable" {
		t.Fatalf("%+v %v %v", r, ok, err)
	}
}

// A step that stops reading a restore stream ends the server's writes; the server serves the next stream.
func TestAStepThatStopsReadingEndsTheServersWrites(t *testing.T) {
	var failures atomic.Int32
	d := serve(t, 1, func(_ context.Context, _ Request, pipe io.ReadWriter) Result {
		if _, err := io.Copy(pipe, bytes.NewReader(data(64<<20))); err != nil {
			failures.Add(1)
			return Result{Error: err.Error()}
		}
		return Result{Bytes: 64 << 20}
	})
	s, err := d.Open(t.Context(), Request{Direction: Restore, Path: "/point/dump"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(io.Discard, s, 1<<20); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if r, _, err := s.Result(t.Context()); err != nil || r.Error == "" {
		t.Fatalf("%+v %v", r, err)
	}
	if failures.Load() != 1 {
		t.Fatal("the server's writes went on")
	}
	again, err := d.Open(t.Context(), Request{Direction: Restore, Path: "/point/dump"})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, again); n != 64<<20 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
}

// A step whose request no server takes gives up when its context ends and leaves nothing behind.
func TestARequestNoServerTakesEnds(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	for _, direction := range []string{Capture, Restore} {
		if _, err := Dir(dir).Open(ctx, Request{Direction: direction, Path: "/point/dump"}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: %v", direction, err)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("the requests left %v", entries)
	}
}

// A server serves no more streams at once than it may, and refuses a request it cannot serve with a result.
func TestAServerServesBoundedStreamsAndAnswersBadRequests(t *testing.T) {
	var now, most atomic.Int32
	d := serve(t, 2, func(_ context.Context, _ Request, pipe io.ReadWriter) Result {
		n := now.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(200 * time.Millisecond)
		now.Add(-1)
		_, _ = pipe.Write([]byte("x"))
		return Result{Bytes: 1}
	})
	done := make(chan error, 5)
	for range 5 {
		go func() {
			s, err := d.Open(t.Context(), Request{Direction: Restore, Path: "/point/dump"})
			if err == nil {
				_, err = io.ReadAll(s)
				_ = s.Close()
			}
			done <- err
		}()
	}
	for range 5 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if most.Load() != 2 {
		t.Fatalf("%d streams at once", most.Load())
	}
	if _, err := d.Open(t.Context(), Request{Direction: "sideways", Path: "/point/dump"}); err == nil || !strings.Contains(err.Error(), "sideways") {
		t.Fatalf("an invalid request: %v", err)
	}
}

// The standard input and output of a step program are its one stream, which has no server's result.
func TestStdioIsOneStream(t *testing.T) {
	var out bytes.Buffer
	e := &Stdio{In: strings.NewReader("in"), Out: &out}
	s, err := e.Open(t.Context(), Request{Direction: Capture, Path: "/point/dump"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write([]byte("out")); err != nil || out.String() != "out" {
		t.Fatal(err)
	}
	if _, ok, err := s.Result(t.Context()); ok || err != nil {
		t.Fatal("a stdio stream has a result")
	}
	if _, err := e.Open(t.Context(), Request{Direction: Restore, Path: "/point/dump"}); err == nil {
		t.Fatal("a second stream opened")
	}
}

// A replay's standard input brings an artifact without the listing of its files, which a step then does without.
func TestStdioHasNoListing(t *testing.T) {
	e := &Stdio{In: strings.NewReader("in")}
	if _, err := e.Open(t.Context(), Request{Direction: Listing, Path: "/point/repository", Directory: true}); !errors.Is(err, ErrNoListing) {
		t.Fatal(err)
	}
	if err := (Request{Direction: Listing, Path: "/point/dump"}).Validate(); err == nil {
		t.Fatal("a file has a listing")
	}
}

// pipeSize is the buffer of the pipe f is an end of (fcntl F_GETPIPE_SZ).
func pipeSize(t *testing.T, f *os.File) int {
	t.Helper()
	c, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var size uintptr
	var errno syscall.Errno
	if err := c.Control(func(fd uintptr) { size, _, errno = syscall.Syscall(syscall.SYS_FCNTL, fd, 1032, 0) }); err != nil || errno != 0 {
		t.Fatal(err, errno)
	}
	return int(size)
}

// The server asks for a pipe buffer of PipeBuffer bytes in either direction: with the kernel's 64 KiB, the server and
// the step took turns at every 64 KiB of a stream that a restore writes and a capture reads a chunk of about 1 MiB at a
// time.
func TestAStreamsPipeHoldsAChunk(t *testing.T) {
	raw, err := os.ReadFile("/proc/sys/fs/pipe-max-size")
	if most, perr := strconv.Atoi(strings.TrimSpace(string(raw))); err != nil || perr != nil || most < PipeBuffer {
		t.Skipf("the kernel allows no pipe buffer of %d bytes: %q %v", PipeBuffer, raw, err)
	}
	for _, direction := range []string{Capture, Restore} {
		sizes := make(chan int, 1)
		d := serve(t, 1, func(_ context.Context, _ Request, pipe io.ReadWriter) Result {
			sizes <- pipeSize(t, pipe.(*os.File))
			return Result{}
		})
		s, err := d.Open(t.Context(), Request{Direction: direction, Path: "/point/dump"})
		if err != nil {
			t.Fatal(err)
		}
		if size := <-sizes; size < PipeBuffer {
			t.Fatalf("a %s stream's pipe holds %d bytes", direction, size)
		}
		_ = s.Close()
	}
}
