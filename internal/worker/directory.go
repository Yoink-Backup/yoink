package worker

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A directory artifact's capture step writes a tar of the directory's files (internal/dirtar), which the stream server
// stores file by file. The step may carry a file of the data set's newest point, or of the checkpoint an unfinished
// run after it left (checkpoint.go), into the new point instead of writing its bytes: the server lists for it the files
// below the directory whose stored chunks the run may still reference (repository.StoredObject.Reusable, the same rule
// by which a seal reuses any chunk), and a carried file's entry in the new point's index names those same chunks. So
// the new point is as complete as one whose step wrote every file, and no chunk it references expires before the point
// does.

// offered is a file a capture may carry and the index that holds it.
type offered struct {
	index *repository.ChunkIndex
	file  repository.ChunkedFile
}

// writeCarryable writes the listing of the files below dir that a capture may carry (dirtar.Listing) to w, one file
// at a time in path order: the store holds their paths, not the listing.
func (s *chunkStore) writeCarryable(w io.Writer, dir string) error {
	prefix := dir + "/"
	var rels []string
	for p := range s.offer {
		if rel, ok := strings.CutPrefix(p, prefix); ok && dirtar.ValidPath(rel) {
			rels = append(rels, rel)
		}
	}
	slices.Sort(rels)
	bw := bufio.NewWriter(w)
	_, _ = bw.WriteString(`{"files":[`)
	for i, rel := range rels {
		o := s.offer[prefix+rel]
		raw, err := json.Marshal(dirtar.File{Path: rel, Size: o.file.Size, Digest: o.file.Digest})
		if err != nil {
			return err
		}
		if i > 0 {
			_ = bw.WriteByte(',')
		}
		_, _ = bw.Write(raw)
	}
	_, _ = bw.WriteString(`]}`)
	return bw.Flush()
}

// countingWriter counts the bytes written through it.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// reusable tells whether the run may reference every chunk of f, a file of the index x.
func (s *chunkStore) reusable(x *repository.ChunkIndex, f repository.ChunkedFile) bool {
	for _, n := range f.Chunks {
		if !x.Chunks[n].Object().Reusable(s.runStart) {
			return false
		}
	}
	return true
}

// directory stores a capture step's tar of the directory dir: each file it writes as chunks, each file it carries by
// the chunks of the index that offered it. It answers the files as the index holds them and the directory's listing.
// Each file it holds whole goes into the capture's checkpoint, also when a later one fails.
func (s *chunkStore) directory(r io.Reader, dir string) ([]repository.ChunkedFile, []dirtar.File, error) {
	var files []repository.ChunkedFile
	// the SHA-256 the store computes of each file for the index is the listing's too: the bytes are hashed once
	listing, err := dirtar.ReadDigested(r, func(f dirtar.File, carried bool, body io.Reader) (string, error) {
		p := dir + "/" + f.Path
		var cf repository.ChunkedFile
		var err error
		if carried {
			cf, err = s.carry(p, f)
		} else {
			cf, err = s.file(body, p)
		}
		if err != nil {
			return "", err
		}
		files = append(files, cf)
		s.toCheckpoint(cf)
		return cf.Digest, nil
	})
	if err != nil {
		return nil, nil, at("directory", err)
	}
	return files, listing, nil
}

// carry is the file p of the new point as the index that offered it holds it, which the step declared as f: the same
// size and SHA-256, every chunk one the run may reference.
func (s *chunkStore) carry(p string, f dirtar.File) (repository.ChunkedFile, error) {
	o, ok := s.offer[p]
	switch {
	case !ok:
		return repository.ChunkedFile{}, fmt.Errorf("%s was not listed to carry: neither the newest point nor a checkpoint holds it in stored chunks the run may reference", f.Path)
	case o.file.Size != f.Size || o.file.Digest != f.Digest:
		return repository.ChunkedFile{}, fmt.Errorf("%s carries another file than was listed to carry", f.Path)
	}
	return s.reference(*o.index, o.file), nil
}
