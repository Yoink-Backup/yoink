package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// previousChunks reads the chunk index of the data set's newest point, which follows its catalog at the start of its
// archive; none when the data set has no point yet.
func (j *Job) previousChunks(ctx context.Context) (*repository.ChunkIndex, error) {
	var answer broker.ReadAnswer
	if err := j.Broker.Post(ctx, "/v1/read", broker.Read{DataSet: j.DataSet}, &answer, answerLimit); err != nil {
		if strings.Contains(err.Error(), " 404 ") {
			return nil, nil
		}
		return nil, err
	}
	m, err := repository.ReadManifest(answer.PointManifest)
	if err != nil {
		return nil, err
	}
	if m.Payload.Format != repository.PointArchive {
		return nil, fmt.Errorf("the newest point holds %s", m.Payload.Format)
	}
	id, err := repository.ReadIdentity(answer.Identity)
	if err != nil {
		return nil, err
	}
	reader, writer := io.Pipe()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, j.parts(answer), m, writer, id)
		_ = writer.CloseWithError(err)
		done <- err
	}()
	chunks, readErr := repository.ReadChunkIndex(reader, m.Checks)
	_ = reader.CloseWithError(errors.New("read"))
	cancel()
	fetchErr := <-done
	if readErr != nil {
		return nil, readErr
	}
	// reading stops after the index, so the fetch ends early by design; only a failure before them counts
	if chunks == nil && fetchErr != nil {
		return nil, fetchErr
	}
	return chunks, nil
}

// references are the IDs the chunks lie under, sorted, with each one's part count.
func references(chunks []repository.StoredObject) ([]string, []int, error) {
	counts := map[string]int{}
	for _, o := range chunks {
		if n, found := counts[o.ID]; found && n != len(o.Parts) {
			return nil, nil, errors.New("inconsistent part counts for a shared object")
		}
		counts[o.ID] = len(o.Parts)
	}
	if len(counts) == 0 {
		return nil, nil, nil
	}
	ids := make([]string, 0, len(counts))
	for id := range counts {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	parts := make([]int, len(ids))
	for i, id := range ids {
		parts[i] = counts[id]
	}
	return ids, parts, nil
}
