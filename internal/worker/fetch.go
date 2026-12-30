package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// FetchInput names the point a fetch restores, the empty directory its files go to (the run volume's point) and the
// directory that receives its catalog.json and evidence.json.
type FetchInput struct {
	Point string
	Dir   string
	Out   string
	// VerifyArtifacts reads every chunk of the point's artifacts once and checks it, discarding the bytes, before the
	// fetch ends: for a Restore that writes a store people use, which must not start writing a point found broken later.
	VerifyArtifacts bool
}

// Fetched is what a fetch restored: the point, its repository run and its number of files, each checked against the
// point's file list.
type Fetched struct {
	Point string `json:"point"`
	Run   string `json:"run"`
	// Files are the entries of the point's evidence: its files, a directory artifact once.
	Files int `json:"files"`
}

// Fetch prepares a sealed procedure point for its restore steps: the broker grants the point an open Restore of the
// namespace asks for, the manifest must be that point, and its chunk index must hold every file the capture steps
// reported, with its length and SHA-256, and no other. The files the capture steps wrote into /point themselves it
// writes into Dir, each chunk checked; the artifacts a capture step's standard output wrote it leaves to the restore's
// stream server (ServeRestore), which reads them from the repository while a step reads them, so that the run volume
// never holds one. Nothing of a point that fails a check is handed over as complete: the coordinator runs no step on a
// failed fetch.
func (j *Job) Fetch(ctx context.Context, in FetchInput) (Fetched, error) {
	m, contents, err := j.pointContents(ctx, in.Point)
	if err != nil {
		return Fetched{}, err
	}
	x := contents.Index
	streamed, err := procedure.StreamedPaths(contents.Catalog)
	if err != nil {
		return Fetched{}, failure.Classed(failure.VerifyMismatch, err)
	}
	listed, err := matchesEvidence(x, contents.Evidence)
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
	for name, body := range map[string][]byte{repository.CatalogName: contents.Catalog, repository.EvidenceName: contents.Evidence} {
		if err := out.WriteFile(name, body, 0o640); err != nil {
			return Fetched{}, err
		}
	}
	// the fetch reads the files it writes or checks one after the other, each file's chunks in its order
	var order []int
	for _, f := range x.Files {
		if !procedure.IsStreamed(streamed, "/point/"+f.Path) || in.VerifyArtifacts {
			order = append(order, f.Chunks...)
		}
	}
	read := (&chunkReader{job: j, point: in.Point}).reader(ctx, x, order)
	for _, f := range x.Files {
		if procedure.IsStreamed(streamed, "/point/"+f.Path) {
			if in.VerifyArtifacts {
				if err := verifyArtifact(ctx, x, f, read); err != nil {
					return Fetched{}, fmt.Errorf("%s: %w", f.Path, err)
				}
			}
			continue
		}
		if err := writePointFile(ctx, dir, x, f, read); err != nil {
			return Fetched{}, fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	j.Log.Info("point fetched", "dataSet", j.DataSet, "point", in.Point, "run", m.Run, "files", len(x.Files), "streamed", len(streamed))
	return Fetched{Point: in.Point, Run: m.Run, Files: listed}, nil
}

// pointContents reads the point a Restore of the namespace asks for: its manifest, which must be that point, and its
// archive's catalog, chunk index and evidence, checked against the manifest.
func (j *Job) pointContents(ctx context.Context, point string) (*repository.Manifest, *repository.PointContents, error) {
	var answer broker.ReadAnswer
	if err := j.Broker.Post(ctx, "/v1/read", broker.Read{DataSet: j.DataSet, Point: point, Site: j.Site}, &answer, answerLimit); err != nil {
		return nil, nil, err
	}
	if err := broker.AnswersFor(j.Site, answer.Site); err != nil {
		return nil, nil, err
	}
	if repository.PointID(answer.PointManifest) != point {
		return nil, nil, errors.New("the broker answered with another point's manifest")
	}
	m, err := repository.ReadManifest(answer.PointManifest)
	if err != nil {
		return nil, nil, err
	}
	if m.Payload.Format != repository.PointArchive {
		return nil, nil, fmt.Errorf("point %s holds %s, no procedure point", point, m.Payload.Format)
	}
	id, err := repository.ReadIdentity(answer.Identity)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	archive, archiveW := io.Pipe()
	fetched := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, j.parts(answer), m, archiveW, id)
		_ = archiveW.CloseWithError(err)
		fetched <- err
	}()
	contents, err := repository.ReadPointArchive(archive, m.Checks)
	_ = archive.CloseWithError(errors.New("read"))
	if err = errors.Join(err, <-fetched); err != nil {
		return nil, nil, failure.Classed(failure.VerifyMismatch, err)
	}
	return m, contents, nil
}

// matchesEvidence checks a point's chunk index against its evidence: each file the evidence lists is the index's with
// its length and SHA-256, each directory artifact its files' read-back length and listing digest, and the index holds
// no other file. It answers how many entries the evidence lists.
func matchesEvidence(x *repository.ChunkIndex, rawEvidence []byte) (int, error) {
	var evidence []procedure.Input
	if err := json.Unmarshal(rawEvidence, &evidence); err != nil {
		return 0, failure.Classed(failure.VerifyMismatch, fmt.Errorf("evidence.json: %w", err))
	}
	files := map[string]repository.ChunkedFile{}
	for _, f := range x.Files {
		files[f.Path] = f
	}
	listed := 0
	for _, e := range evidence {
		rel := strings.TrimPrefix(e.Path, "/point/")
		if e.Directory {
			// a directory artifact: its read-back's length and listing digest, of every file below it
			d, err := repository.DirectoryDownload(x, rel)
			if err != nil || d.Size != e.Bytes || d.Digest != e.Digest {
				return 0, failure.Classed(failure.VerifyMismatch, fmt.Errorf("%s is missing or differs from its evidence", e.Path))
			}
			for p := range files {
				if strings.HasPrefix(p, rel+"/") {
					listed++
				}
			}
			continue
		}
		f, ok := files[rel]
		if !ok || f.Size != e.Bytes || f.Digest != e.Digest {
			return 0, failure.Classed(failure.VerifyMismatch, fmt.Errorf("%s is missing or differs from its evidence", e.Path))
		}
		listed++
	}
	if listed != len(files) || len(files) != len(x.Files) {
		return 0, failure.Classed(failure.VerifyMismatch, errors.New("the point holds a file its evidence does not list"))
	}
	return len(evidence), nil
}

// verifyArtifact reads every chunk of an artifact and checks it against the point's index, and the whole file against
// its SHA-256, keeping none of it.
func verifyArtifact(ctx context.Context, x *repository.ChunkIndex, f repository.ChunkedFile, read repository.ChunkReader) error {
	d, err := repository.FileDownload(x, f.Path)
	if err == nil {
		d.ReadAhead = readAhead(1) // a fetch reads one file at a time
		_, err = d.WriteRange(ctx, io.Discard, x, read, 0, f.Size)
	}
	if err != nil && failure.ClassOf(err) == "" {
		err = failure.Classed(failure.VerifyMismatch, err)
	}
	return err
}

// writePointFile writes one file of a point into dir, each chunk checked and the file against its SHA-256.
func writePointFile(ctx context.Context, dir *os.Root, x *repository.ChunkIndex, f repository.ChunkedFile, read repository.ChunkReader) error {
	if d := path.Dir(f.Path); d != "." {
		if err := dir.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}
	file, err := dir.OpenFile(f.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	d, err := repository.FileDownload(x, f.Path)
	if err == nil {
		d.ReadAhead = readAhead(1) // a fetch reads one file at a time
		_, err = d.WriteRange(ctx, file, x, read, 0, f.Size)
	}
	return errors.Join(err, file.Close())
}
