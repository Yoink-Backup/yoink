package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// reuse is what a run may reference of its data set's earlier runs instead of storing it again: the chunk index of the
// newest point and the checkpoint of the newest unfinished run after it (checkpoint.go), either nil. A run references
// a chunk of either only while its stored copy is Reusable at the run's start.
type reuse struct {
	point, checkpoint *repository.ChunkIndex
}

// reuseFor reads what the run may reuse. An index that cannot be read is left out with a warning: the run then reads
// and stores more, and fails for none of it.
func (j *Job) reuseFor(ctx context.Context, run string) reuse {
	var r reuse
	var err error
	if r.point, err = j.previousChunks(ctx); err != nil {
		j.Log.Warn("the newest point's chunk index is unreadable: every chunk is stored again", "dataSet", j.DataSet, "error", err)
	}
	if r.checkpoint, err = j.checkpointChunks(ctx, run); err != nil {
		j.Log.Warn("an unfinished run's checkpoint is unreadable: its files are read again", "dataSet", j.DataSet, "error", err)
		r.checkpoint = nil
	}
	return r
}

// checkpointChunks reads the newest checkpoint of an unfinished run of the data set before run and after its newest
// point (repository.NewestCheckpoint): its segments merged into one index; none when there is none.
func (j *Job) checkpointChunks(ctx context.Context, run string) (*repository.ChunkIndex, error) {
	var answer broker.ReadAnswer
	if err := j.Broker.Post(ctx, "/v1/read", broker.Read{DataSet: j.DataSet, Checkpoint: true, Run: run}, &answer, answerLimit); err != nil {
		if strings.Contains(err.Error(), " 404 ") {
			return nil, nil
		}
		return nil, err
	}
	id, err := repository.ReadIdentity(answer.Identity)
	if err != nil {
		return nil, err
	}
	// each segment is added as it is read: the reader holds the merge and one segment, not every segment
	merge := repository.NewCheckpointMerge()
	for _, name := range slices.Sorted(maps.Keys(answer.Parts)) {
		sealed, err := j.read(ctx, answer.Parts[name], nil)
		if err != nil {
			return nil, fmt.Errorf("%s of run %s: %w", name, answer.Run, err)
		}
		plain, err := repository.Open(sealed, id)
		if err != nil {
			return nil, fmt.Errorf("%s of run %s: %w", name, answer.Run, err)
		}
		x, err := repository.ReadCheckpointSegment(plain)
		if err != nil {
			return nil, fmt.Errorf("%s of run %s: %w", name, answer.Run, err)
		}
		merge.Add(x)
	}
	j.Log.Info("an unfinished run's checkpoint read", "dataSet", j.DataSet, "run", answer.Run, "segments", len(answer.Parts))
	return merge.Index(), nil
}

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

// chunkReferences are the sorted IDs of the stored copies of chunks, each once, with each one's part count.
func chunkReferences(chunks []repository.Chunk) ([]string, []int, error) {
	counts := map[string]int{}
	for _, c := range chunks {
		if n, found := counts[c.ID]; found && n != len(c.Parts) {
			return nil, nil, errors.New("inconsistent part counts for a shared object")
		}
		counts[c.ID] = len(c.Parts)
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
