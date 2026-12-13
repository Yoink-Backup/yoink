package replay

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/stream"
)

// A replay reads the point the offline restore wrote, a tar of its catalog, its files and its evidence, as a Restore's
// fetch and stream server read it from the repository: the files a capture step wrote into /point itself go to the
// replay's point directory, and every artifact a step reads stays in the tar, from where the step's container reads it
// on its standard input. So the workstation holds no second copy of an artifact.

// pointEntry is where a file of the point lies in its tar.
type pointEntry struct {
	offset, size int64
}

// loadedPoint is a point a replay read: its catalog, its evidence and where each file of the tar lies.
type loadedPoint struct {
	catalog, evidence []byte
	entries           map[string]pointEntry
	files             int
}

// loadPoint reads the point's tar at name: its catalog, checked against the manifest's digest, and evidence go to
// meta, the files a capture step wrote into /point itself to dir, and every file is checked against the evidence,
// which must list each one, without a second copy of a streamed artifact. A name outside these, a second copy of a
// file, a link or a special file ends the replay.
func loadPoint(name string, dir, meta *os.Root, checks map[string]string) (*loadedPoint, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p := &loadedPoint{entries: map[string]pointEntry{}}
	sums := map[string]stream.Result{}
	var streamed map[string]bool
	t := tar.NewReader(f)
	for {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg || path.Clean(h.Name) != h.Name || strings.HasPrefix(h.Name, "/") {
			return nil, fmt.Errorf("point archive entry %q is no plain file", h.Name)
		}
		// the tar reader reads no further than the entry's header: the file's offset is where its data begins
		offset, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		rel, isFile := strings.CutPrefix(h.Name, "point/")
		switch {
		case h.Name == repository.CatalogName && p.catalog == nil:
			if p.catalog, err = io.ReadAll(io.LimitReader(t, 64<<20)); err != nil {
				return nil, err
			}
			if streamed, err = procedure.StreamedPaths(p.catalog); err != nil {
				return nil, err
			}
		case h.Name == repository.EvidenceName && p.evidence == nil:
			if p.evidence, err = io.ReadAll(io.LimitReader(t, 64<<20)); err != nil {
				return nil, err
			}
		case isFile && rel != "" && streamed != nil:
			if _, seen := p.entries[rel]; seen {
				return nil, fmt.Errorf("the point holds %s twice", h.Name)
			}
			sum := stream.NewCounter()
			out := io.Writer(sum)
			var file *os.File
			if !procedure.IsStreamed(streamed, "/point/"+rel) {
				if d := path.Dir(rel); d != "." {
					if err := dir.MkdirAll(d, 0o750); err != nil {
						return nil, err
					}
				}
				if file, err = dir.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640); err != nil {
					return nil, err
				}
				out = io.MultiWriter(file, sum)
			}
			_, err := io.Copy(out, t)
			if file != nil {
				err = errors.Join(err, file.Close())
			}
			if err != nil {
				return nil, err
			}
			p.entries[rel], sums[rel] = pointEntry{offset: offset, size: h.Size}, sum.Result()
		default:
			return nil, fmt.Errorf("point archive entry %q is neither the catalog, the evidence nor a point file after the catalog", h.Name)
		}
	}
	if p.catalog == nil || checks["catalog"] == "" || repository.Digest(p.catalog) != checks["catalog"] {
		return nil, errors.New("the point's catalog differs from its manifest")
	}
	if p.evidence == nil {
		return nil, errors.New("the point has no evidence")
	}
	var evidence []procedure.Input
	if err := json.Unmarshal(p.evidence, &evidence); err != nil {
		return nil, fmt.Errorf("evidence.json: %w", err)
	}
	listed := 0
	for _, e := range evidence {
		rel := strings.TrimPrefix(e.Path, "/point/")
		if e.Directory {
			files := p.directory(rel, sums)
			if dirtar.Size(files) != e.Bytes || dirtar.ListingDigest(files) != e.Digest {
				return nil, fmt.Errorf("%s is missing or differs from its evidence", e.Path)
			}
			listed += len(files)
			continue
		}
		got, ok := sums[rel]
		if !ok || got.Bytes != e.Bytes || got.Digest != e.Digest {
			return nil, fmt.Errorf("%s is missing or differs from its evidence", e.Path)
		}
		listed++
	}
	if listed != len(p.entries) {
		return nil, errors.New("the point holds a file its evidence does not list")
	}
	for _, kept := range []struct {
		name string
		body []byte
	}{{repository.CatalogName, p.catalog}, {repository.EvidenceName, p.evidence}} {
		if err := meta.WriteFile(kept.name, kept.body, 0o600); err != nil {
			return nil, err
		}
	}
	p.files = len(p.entries)
	return p, nil
}

// directory is the listing of the files below dir, by the sums of the point's files.
func (p *loadedPoint) directory(dir string, sums map[string]stream.Result) []dirtar.File {
	var files []dirtar.File
	for rel := range p.entries {
		if inner, ok := strings.CutPrefix(rel, dir+"/"); ok {
			files = append(files, dirtar.File{Path: inner, Size: sums[rel].Bytes, Digest: sums[rel].Digest})
		}
	}
	return dirtar.Sorted(files)
}

// artifact is a reader of one file of the point's tar at name, as a step reads it on its standard input, or of a
// directory artifact's read-back (internal/dirtar), assembled from the tar's entries below it.
func (p *loadedPoint) artifact(name, file string) (io.ReadCloser, error) {
	rel := strings.TrimPrefix(file, "/point/")
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	if e, ok := p.entries[rel]; ok {
		return struct {
			io.Reader
			io.Closer
		}{io.NewSectionReader(f, e.offset, e.size), f}, nil
	}
	var parts []io.Reader
	for _, d := range p.directory(rel, nil) {
		e := p.entries[rel+"/"+d.Path]
		d.Size = e.size
		parts = append(parts, bytes.NewReader(dirtar.HeaderBytes(d)), io.NewSectionReader(f, e.offset, e.size), bytes.NewReader(make([]byte, dirtar.Padding(e.size))))
	}
	if len(parts) == 0 {
		_ = f.Close()
		return nil, fmt.Errorf("the point holds no %s", file)
	}
	parts = append(parts, bytes.NewReader(make([]byte, dirtar.End)))
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(parts...), f}, nil
}
