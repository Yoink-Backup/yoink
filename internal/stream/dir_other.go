//go:build !linux

package stream

import (
	"context"
	"errors"
	"io"
	"os"
)

// Dir is the endpoint of a directory a stream server serves, which only a Linux program, a step's or a Job's, serves
// or opens.
type Dir string

var errLinux = errors.New("streams through a directory need Linux")

// Open implements Endpoint.
func (Dir) Open(context.Context, Request) (Stream, error) { return nil, errLinux }

// Handler serves one stream: it reads a Capture stream from pipe, or writes a Restore stream to it, and returns what it
// did.
type Handler func(ctx context.Context, req Request, pipe io.ReadWriter) Result

// Serve serves the requests of dir: on Linux only.
func Serve(context.Context, string, int, Handler) error { return errLinux }

// GrowPipe grows a pipe's buffer on Linux only.
func GrowPipe(*os.File) {}
