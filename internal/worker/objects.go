package worker

import (
	"context"
	"fmt"
	"net/http"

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
		return j.read(ctx, g)
	}
}

// read reads one stored part through its grant.
func (j *Job) read(ctx context.Context, g store.Grant) ([]byte, error) {
	resp, err := store.Send(ctx, j.HTTP, g, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("object storage answered %d", resp.StatusCode)
	}
	return store.ReadLimited(resp.Body, repository.PartSize+1<<20)
}
