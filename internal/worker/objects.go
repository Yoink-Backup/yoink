package worker

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// parts reads the payload parts the broker granted, each through its own presigned request.
func (j *Job) parts(answer broker.ReadAnswer) repository.Getter {
	return func(ctx context.Context, name string) ([]byte, error) {
		g, ok := answer.Parts[name]
		if !ok {
			return nil, fmt.Errorf("the broker granted no read of %s", name)
		}
		return j.read(ctx, g, nil)
	}
}

// ObjectClient is a worker's HTTP client for object storage, which it reaches through grants only. It keeps a
// connection of each read a restore's streams have in flight at once for the next read: the default transport kept
// two, and a store answering over HTTP/1.1 had nearly every read open a connection, with a TLS handshake, of its own.
func ObjectClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = RestoreServerParallel * repository.MaxReadAhead.Chunks
	t.MaxIdleConns = t.MaxIdleConnsPerHost
	return &http.Client{Timeout: 30 * time.Minute, Transport: t}
}

// readAhead is the window of each of streams downloads of this process (repository.ReadAheadFor), from the soft memory
// limit the program set from its container's (internal/memlimit).
func readAhead(streams int) repository.ReadAhead {
	limit := debug.SetMemoryLimit(-1)
	if limit == math.MaxInt64 {
		limit = 0
	}
	return repository.ReadAheadFor(limit, streams)
}

// read reads one stored part through its grant and, when m is set, measures the time from its answer to the end of
// its body, the protocol and the bytes.
func (j *Job) read(ctx context.Context, g store.Grant, m *partRead) ([]byte, error) {
	resp, err := store.Send(ctx, j.HTTP, g, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("object storage answered %d", resp.StatusCode)
	}
	answered := time.Now()
	data, err := store.ReadResponse(resp, repository.PartSize+1<<20)
	if m != nil && err == nil {
		m.body, m.proto, m.bytes = time.Since(answered), resp.Proto, int64(len(data))
	}
	return data, err
}
