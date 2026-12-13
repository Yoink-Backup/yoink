package worker

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A directory artifact's capture step writes a tar of the directory's files (internal/dirtar), which the stream server
// stores file by file. The step may carry a file of the data set's newest point into the new point instead of writing
// its bytes: the server lists for it the files below the directory whose stored chunks the run may still reference
// (repository.StoredObject.Reusable, the same rule by which a seal reuses any chunk), and a carried file's entry in the
// new point's index names those same chunks. So the new point is as complete as one whose step wrote every file, and
// no chunk it references expires before the point does.

// carryable are the files of the newest point below dir (a path below /point) that a capture may carry: every chunk
// of each is one the run may reference.
func (s *chunkStore) carryable(dir string) []dirtar.File {
	files := []dirtar.File{}
	if s.previous == nil {
		return files
	}
	prefix := dir + "/"
	for _, f := range s.previous.Files {
		rel, ok := strings.CutPrefix(f.Path, prefix)
		if !ok || !dirtar.ValidPath(rel) || !s.reusable(f) {
			continue
		}
		files = append(files, dirtar.File{Path: rel, Size: f.Size, Digest: f.Digest})
	}
	return dirtar.Sorted(files)
}

// reusable tells whether the run may reference every chunk of f, a file of the newest point.
func (s *chunkStore) reusable(f repository.ChunkedFile) bool {
	for _, n := range f.Chunks {
		c := s.previous.Chunks[n]
		if held, ok := s.held[c.SHA256]; !ok || held.ID != c.ID {
			return false
		}
	}
	return true
}

// directory stores a capture step's tar of the directory dir: each file it writes as chunks, each file it carries by
// the newest point's chunks. It answers the files as the index holds them and the directory's listing.
func (s *chunkStore) directory(r io.Reader, dir string) ([]repository.ChunkedFile, []dirtar.File, error) {
	var files []repository.ChunkedFile
	listing, err := dirtar.Read(r, func(f dirtar.File, carried bool, body io.Reader) error {
		p := dir + "/" + f.Path
		if carried {
			cf, err := s.carry(p, f)
			if err != nil {
				return err
			}
			files = append(files, cf)
			return nil
		}
		cf, err := s.file(body, p)
		if err != nil {
			return err
		}
		files = append(files, cf)
		return nil
	})
	if err != nil {
		return nil, nil, at("directory", err)
	}
	return files, listing, nil
}

// carry is the file p of the new point as the newest point holds it, which the step declared as f: the same size and
// SHA-256, every chunk one the run may reference.
func (s *chunkStore) carry(p string, f dirtar.File) (repository.ChunkedFile, error) {
	if s.previous == nil {
		return repository.ChunkedFile{}, errors.New("the data set has no point to carry a file from")
	}
	for _, prev := range s.previous.Files {
		if prev.Path != p {
			continue
		}
		if prev.Size != f.Size || prev.Digest != f.Digest {
			return repository.ChunkedFile{}, fmt.Errorf("%s carries another file than the newest point holds", f.Path)
		}
		if !s.reusable(prev) {
			return repository.ChunkedFile{}, fmt.Errorf("%s was not listed to carry: its stored chunks expire too early", f.Path)
		}
		return s.reference(*s.previous, prev), nil
	}
	return repository.ChunkedFile{}, fmt.Errorf("%s carries a file the newest point does not hold", f.Path)
}
