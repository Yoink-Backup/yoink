package worker

import (
	"context"
	"fmt"
	"net/http"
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

// ObjectClient is a worker's HTTP client for object storage, which it reaches through grants only.
func ObjectClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Minute}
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
	data, err := store.ReadLimited(resp.Body, repository.PartSize+1<<20)
	if m != nil && err == nil {
		m.body, m.proto, m.bytes = time.Since(answered), resp.Proto, int64(len(data))
	}
	return data, err
}
