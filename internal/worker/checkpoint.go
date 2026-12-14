package worker

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A capture's stream server checkpoints a directory artifact while it stores it (repository/checkpoint.go): when a file
// ends CheckpointEvery or CheckpointFiles of the directory's files after the last segment, and once more when a stream
// ends or fails, it waits until every chunk it queued is stored and writes a segment of the files whose every chunk is
// stored and acknowledged into its run's directory, through the broker like the seal's catalog. The first segment also
// holds the files of the checkpoint the capture resumed from that the run may still reference, so a run that ends
// early again keeps what the run before it stored. A run whose deadline ends its capture so leaves the files it stored,
// and the next capture's server offers them to carry (directory.go). A segment that cannot be written is logged: the
// files go into the next one.

const (
	// DefaultCheckpointEvery is how long after its last checkpoint segment a capture's stream server writes the next
	// one, once a directory artifact's file ends.
	DefaultCheckpointEvery = 5 * time.Minute
	// DefaultCheckpointFiles is after how many of a directory artifact's files it writes the next one at the latest.
	DefaultCheckpointFiles = 10000
	// checkpointWrite bounds a segment's write, also once the server's context ended: a server whose capture ends
	// writes its last segment before it is removed.
	checkpointWrite = 20 * time.Second
)

// checkpointer is a capture's checkpoint: what its stream server wrote of it and what it holds for the next segment.
type checkpointer struct {
	upload repository.Uploader
	every  time.Duration
	files  int
	// next is the next segment's number; last when the server last wrote one, or started
	next int
	last time.Time
	// pending are the directory files the store holds whole since the last segment, numbered as its index
	pending []repository.ChunkedFile
	// resumed is the checkpoint the capture resumed from and resumedFiles its files the run may reference, until
	// segments hold them; nil then. The store's offer holds the same index, so this holds no copy of it.
	resumed      *repository.ChunkIndex
	resumedFiles []repository.ChunkedFile
}

// segmentChunks bounds the chunks of one segment written at once: well below a segment's size (MaxCheckpointSegment)
// for chunks of a few hundred bytes of JSON each, so a checkpoint of any size is written, and held, a segment at a time.
const segmentChunks = 16384

// startCheckpoints makes the store write its capture's checkpoint, starting with the files of resumed, the checkpoint
// it resumed from, that the run may reference.
func (s *chunkStore) startCheckpoints(resumed *repository.ChunkIndex) {
	cp := &checkpointer{upload: s.job.uploader(s.begin), every: s.job.CheckpointEvery, files: s.job.CheckpointFiles, last: s.job.Now()}
	if cp.every <= 0 {
		cp.every = DefaultCheckpointEvery
	}
	if cp.files <= 0 {
		cp.files = DefaultCheckpointFiles
	}
	if resumed != nil && resumed.Chunker == repository.ChunkerName {
		var files []repository.ChunkedFile
		for _, f := range resumed.Files {
			if s.reusable(resumed, f) {
				files = append(files, f)
			}
		}
		if len(files) > 0 {
			cp.resumed, cp.resumedFiles = resumed, files
		}
	}
	s.checkpoints = cp
}

// toCheckpoint notes a directory file the store holds, whose chunks it may still be storing, and writes a segment when
// one is due.
func (s *chunkStore) toCheckpoint(f repository.ChunkedFile) {
	cp := s.checkpoints
	if cp == nil {
		return
	}
	cp.pending = append(cp.pending, f)
	if len(cp.pending) >= cp.files || s.job.Now().Sub(cp.last) >= cp.every {
		s.checkpoint(s.ctx)
	}
}

// checkpoint waits until every chunk queued so far is stored, or failed, and writes a segment of the resumed files not
// written yet and the pending files whose every chunk is stored. A file with a chunk that is not stays pending.
func (s *chunkStore) checkpoint(ctx context.Context) {
	cp := s.checkpoints
	if cp == nil {
		return
	}
	cp.last = s.job.Now()
	if len(cp.pending) == 0 && cp.resumed == nil {
		return
	}
	// a failure of the store fails the stream; the segment takes what was stored before it
	_ = s.drain()
	var whole, open []repository.ChunkedFile
	s.mu.Lock()
	for _, f := range cp.pending {
		stored := true
		for _, n := range f.Chunks {
			stored = stored && s.out.index.Chunks[n].ID != ""
		}
		if stored {
			whole = append(whole, f)
		} else {
			open = append(open, f)
		}
	}
	held := repository.SubIndex(&s.out.index, whole)
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkpointWrite)
	defer cancel()
	if cp.resumed != nil {
		if err := s.writeSegments(ctx, cp.resumed, cp.resumedFiles); err != nil {
			s.job.Log.Warn("a checkpoint segment was not written", "dataSet", s.job.DataSet, "run", s.begin.Run, "error", err)
			return
		}
		cp.resumed, cp.resumedFiles = nil, nil
	}
	if err := s.writeSegments(ctx, &held, held.Files); err != nil {
		s.job.Log.Warn("a checkpoint segment was not written", "dataSet", s.job.DataSet, "run", s.begin.Run, "error", err)
		return
	}
	cp.pending = open
}

// writeSegments writes files of x as the checkpoint's next segments, as many as they take, each built and held alone:
// at most segmentChunks chunks and DefaultCheckpointFiles files at once.
func (s *chunkStore) writeSegments(ctx context.Context, x *repository.ChunkIndex, files []repository.ChunkedFile) error {
	for len(files) > 0 {
		n, chunks := 0, 0
		for n < len(files) && n < DefaultCheckpointFiles && (n == 0 || chunks+len(files[n].Chunks) <= segmentChunks) {
			chunks += len(files[n].Chunks)
			n++
		}
		if err := s.writeSegment(ctx, x, files[:n]); err != nil {
			return err
		}
		files = files[n:]
	}
	return nil
}

// writeSegment writes files of x as the checkpoint's next segments: one, or halves of them while one is larger than a
// segment. A file whose own index is larger than a segment is left out.
func (s *chunkStore) writeSegment(ctx context.Context, x *repository.ChunkIndex, files []repository.ChunkedFile) error {
	if len(files) == 0 {
		return nil
	}
	cp := s.checkpoints
	segment := repository.SubIndex(x, files)
	raw, err := json.Marshal(segment)
	if err != nil {
		return err
	}
	if len(raw) > repository.MaxCheckpointSegment {
		if len(files) == 1 {
			s.job.Log.Warn("a file's chunks exceed a checkpoint segment: the checkpoint leaves it out", "dataSet", s.job.DataSet, "path", files[0].Path)
			return nil
		}
		if err := s.writeSegment(ctx, x, files[:len(files)/2]); err != nil {
			return err
		}
		return s.writeSegment(ctx, x, files[len(files)/2:])
	}
	if cp.next >= repository.MaxCheckpointSegments {
		s.job.Log.Warn("the checkpoint holds its most segments: it takes no more files", "dataSet", s.job.DataSet, "run", s.begin.Run)
		return nil
	}
	sealed, err := repository.Seal(raw, s.recipients)
	if err != nil {
		return err
	}
	name := repository.CheckpointName(cp.next)
	// a write that failed may have stored its object all the same: the next takes another name
	cp.next++
	if err := cp.upload(ctx, name, sealed); err != nil {
		return err
	}
	s.job.Log.Info("a checkpoint segment written", "dataSet", s.job.DataSet, "run", s.begin.Run, "segment", name, "files", len(files))
	return nil
}
