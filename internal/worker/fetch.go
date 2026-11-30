package worker

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// FetchInput names the point a fetch restores, the empty directory its files go to (the run volume's point) and the
// directory that receives its catalog.json and evidence.json.
type FetchInput struct {
	Point string
	Dir   string
	Out   string
}

// Fetched is what a fetch restored: the point, its repository run and its number of files, each checked against the
// point's file list.
type Fetched struct {
	Point string `json:"point"`
	Run   string `json:"run"`
	Files int    `json:"files"`
}

// Fetch restores a sealed procedure point for its restore steps: the broker grants the point an open Restore of the
// namespace asks for, the manifest must be that point, and every file the capture steps reported must come back with
// its length and SHA-256. Nothing of a point that fails a check is handed over as complete: the coordinator runs no step
// on a failed fetch.
func (j *Job) Fetch(ctx context.Context, in FetchInput) (Fetched, error) {
	var answer broker.ReadAnswer
	if err := j.Broker.Post(ctx, "/v1/read", broker.Read{DataSet: j.DataSet, Point: in.Point}, &answer, answerLimit); err != nil {
		return Fetched{}, err
	}
	if repository.PointID(answer.PointManifest) != in.Point {
		return Fetched{}, errors.New("the broker answered with another point's manifest")
	}
	m, err := repository.ReadManifest(answer.PointManifest)
	if err != nil {
		return Fetched{}, err
	}
	if m.Payload.Format != repository.PointArchive {
		return Fetched{}, fmt.Errorf("point %s holds %s, no procedure point", in.Point, m.Payload.Format)
	}
	id, err := repository.ReadIdentity(answer.Identity)
	if err != nil {
		return Fetched{}, err
	}
	dir, err := os.OpenRoot(in.Dir)
	if err != nil {
		return Fetched{}, err
	}
	defer dir.Close()
	out, err := os.OpenRoot(in.Out)
	if err != nil {
		return Fetched{}, err
	}
	defer out.Close()
	// the archive, decrypted, then its chunk index expanded into the point's files, then unpacked
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	archive, archiveW := io.Pipe()
	expanded, expandedW := io.Pipe()
	fetched, expandDone := make(chan error, 1), make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, j.parts(answer), m, archiveW, id)
		_ = archiveW.CloseWithError(err)
		fetched <- err
	}()
	chunks := &chunkReader{job: j, point: in.Point}
	go func() {
		err := repository.Expand(ctx, archive, expandedW, m.Checks, chunks.read)
		_ = archive.CloseWithError(errors.New("expanded"))
		_ = expandedW.CloseWithError(err)
		expandDone <- err
	}()
	files, unpackErr := unpackPoint(expanded, dir, out, m.Checks)
	_ = expanded.CloseWithError(errors.New("unpacked"))
	cancel()
	expandErr, fetchErr := <-expandDone, <-fetched
	if unpackErr == nil {
		unpackErr = errors.Join(fetchErr, expandErr)
	}
	if unpackErr != nil {
		return Fetched{}, unpackErr
	}
	j.Log.Info("point fetched", "dataSet", j.DataSet, "point", in.Point, "run", m.Run, "files", files)
	return Fetched{Point: in.Point, Run: m.Run, Files: files}, nil
}

// unpackPoint writes an expanded point archive's files (repository.Expand): catalog.json (checked against the manifest's digest) and evidence.json into
// out, every point/ file into dir. A name outside these, a second copy of a file, a link or a special file ends the
// fetch, and so does a file that is missing from the evidence, missing from the point or differs from its evidence.
func unpackPoint(r io.Reader, dir, out *os.Root, checks map[string]string) (int, error) {
	t := tar.NewReader(r)
	digests := map[string]string{}
	sizes := map[string]int64{}
	var evidence []procedure.Input
	files := 0
	for {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
		if h.Typeflag != tar.TypeReg || path.Clean(h.Name) != h.Name || strings.HasPrefix(h.Name, "/") {
			return 0, fmt.Errorf("point archive entry %q is no plain file", h.Name)
		}
		var root *os.Root
		name := h.Name
		switch {
		case name == "catalog.json" || name == "evidence.json":
			root = out
		case repository.IsObjectSetEntry(name):
			// an object set's index (objectset.go), checked against its manifest check below
			root = out
		case strings.HasPrefix(name, "point/") && len(name) > len("point/"):
			root, name = dir, strings.TrimPrefix(name, "point/")
			files++
		default:
			return 0, fmt.Errorf("point archive entry %q is neither the catalog, the evidence, an object index nor a point file", h.Name)
		}
		if d := path.Dir(name); d != "." {
			if err := root.MkdirAll(d, 0o750); err != nil {
				return 0, err
			}
		}
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
		if err != nil {
			return 0, err
		}
		hash := sha256.New()
		var body strings.Builder
		sinks := []io.Writer{f, hash}
		if h.Name == "evidence.json" {
			sinks = append(sinks, &body)
		}
		n, err := io.Copy(io.MultiWriter(sinks...), t)
		if err = errors.Join(err, f.Close()); err != nil {
			return 0, err
		}
		digests[h.Name], sizes[h.Name] = fmt.Sprintf("sha256:%x", hash.Sum(nil)), n
		if h.Name == "evidence.json" {
			if err := json.Unmarshal([]byte(body.String()), &evidence); err != nil {
				return 0, fmt.Errorf("evidence.json: %w", err)
			}
		}
	}
	for name, digest := range digests {
		if artifact, ok := repository.ObjectSetArtifact(name); ok && checks[repository.ObjectSetCheck(artifact)] != digest {
			return 0, fmt.Errorf("the object index of %s differs from its manifest", artifact)
		}
	}
	for check := range checks {
		if artifact, ok := strings.CutPrefix(check, "objectset/"); ok && digests[repository.ObjectSetEntry(artifact)] == "" {
			return 0, fmt.Errorf("the point lacks the object index of %s", artifact)
		}
	}
	if catalogDigest := checks["catalog"]; catalogDigest == "" || digests["catalog.json"] != catalogDigest {
		return 0, errors.New("the point's catalog differs from its manifest")
	}
	if _, ok := digests["evidence.json"]; !ok {
		return 0, errors.New("the point has no evidence")
	}
	listed := 0
	for _, e := range evidence {
		key := "point/" + strings.TrimPrefix(e.Path, "/point/")
		if digests[key] != e.Digest || sizes[key] != e.Bytes {
			return 0, fmt.Errorf("%s is missing or differs from its evidence", e.Path)
		}
		listed++
	}
	if listed != files {
		return 0, errors.New("the point holds a file its evidence does not list")
	}
	return files, nil
}
