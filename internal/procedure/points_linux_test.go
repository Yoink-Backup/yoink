package procedure

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/stream"
)

// points is a stream server for a test's steps that keeps the point's files in dir, as a seal and a fetch keep them in
// the repository: a capture stream becomes a new file, a restore stream reads one.
func points(t *testing.T, dir string) stream.Endpoint {
	t.Helper()
	return serveStreams(t, func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		name := filepath.Join(dir, strings.TrimPrefix(req.Path, "/point/"))
		c := stream.NewCounter()
		if req.Direction == stream.Restore {
			f, err := os.Open(name)
			if err != nil {
				return stream.Result{Error: err.Error()}
			}
			defer f.Close()
			if _, err := io.Copy(io.MultiWriter(pipe, c), f); err != nil {
				return stream.Result{Error: err.Error()}
			}
			return c.Result()
		}
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return stream.Result{Error: err.Error()}
		}
		defer f.Close()
		if _, err := io.Copy(io.MultiWriter(f, c), pipe); err != nil {
			return stream.Result{Error: err.Error()}
		}
		return c.Result()
	})
}

// serveStreams serves h on a new stream directory until the test ends.
func serveStreams(t *testing.T, h stream.Handler) stream.Endpoint {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- stream.Serve(ctx, dir, 2, h) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return stream.Dir(dir)
}
