package worker

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// SealInput is a captured procedure run: its point directory, the frozen catalog it ran from and what each step
// reported about the files it produced.
type SealInput struct {
	Backup   string
	Point    string
	Catalog  []byte
	Evidence []procedure.Input
	// ObjectSets are the point's versionedObjectSet artifacts, whose versions the seal stores (objectset.go).
	ObjectSets []ObjectSet
	// Chain bounds a delta point of a chained procedure, which the manifest records; nil for any other point.
	Chain *repository.Chain
}

// Sealed names the point a seal wrote: its ID (the manifest's SHA-256), its repository run and its payload's plaintext
// size.
type Sealed struct {
	Point string `json:"id"`
	Run   string `json:"run"`
	Bytes int64  `json:"bytes"`
}

// Seal writes a captured point to the repository: one encrypted tar of the frozen catalog, the steps' evidence and
// every file of the point, then the manifest. A file whose length or digest differs from its step's report, or a
// reported file that is missing, ends the seal before the manifest, so no point exists.
func (j *Job) Seal(ctx context.Context, in SealInput) (Sealed, error) {
	started := j.Now().UTC()
	var begin broker.BeginAnswer
	if err := j.Broker.call(ctx, "/v1/begin", broker.Begin{DataSet: j.DataSet, Kind: api.KindBackup, DataSetKind: repository.KindProcedure, Backup: in.Backup}, &begin); err != nil {
		return Sealed{}, err
	}
	return j.seal(ctx, begin, in, started)
}

func (j *Job) seal(ctx context.Context, begin broker.BeginAnswer, in SealInput, started time.Time) (Sealed, error) {
	if in.Chain != nil {
		if err := in.Chain.Validate(); err != nil {
			return Sealed{}, at("chain", err)
		}
	}
	recipients, err := repository.ParseRecipients(begin.Recipients)
	if err != nil {
		return Sealed{}, at("begin", err)
	}
	root, err := os.OpenRoot(in.Point)
	if err != nil {
		return Sealed{}, at("point", err)
	}
	defer root.Close()
	files, err := pointFiles(root)
	if err != nil {
		return Sealed{}, at("point", err)
	}
	expected := map[string]procedure.Input{}
	for _, e := range in.Evidence {
		rel, ok := strings.CutPrefix(e.Path, "/point/")
		if !ok || !slices.Contains(files, rel) {
			return Sealed{}, at("evidence", fmt.Errorf("reported file %s is not in the point", e.Path))
		}
		expected[rel] = e
	}
	sets, err := j.storeObjectSets(ctx, begin, recipients, root, in.ObjectSets)
	if err != nil {
		return Sealed{}, err
	}
	var evidence []procedure.Input
	produce := func(_ context.Context, w io.Writer) error {
		t := tar.NewWriter(w)
		if err := t.WriteHeader(header("catalog.json", int64(len(in.Catalog)))); err != nil {
			return err
		}
		if _, err := t.Write(in.Catalog); err != nil {
			return err
		}
		// the object sets' indexes right after the catalog, so the next seal reads them from the first parts
		for _, s := range sets {
			if err := t.WriteHeader(header(repository.ObjectSetEntry(s.artifact), int64(len(s.index)))); err != nil {
				return err
			}
			if _, err := t.Write(s.index); err != nil {
				return err
			}
		}
		// every file with its length and SHA-256, checked against its step's report where a step made one; the
		// evidence comes last, once each file has been hashed on its way into the archive
		evidence = make([]procedure.Input, 0, len(files))
		for _, rel := range files {
			e, err := archiveFile(t, root, rel, expected)
			if err != nil {
				return err
			}
			evidence = append(evidence, e)
		}
		raw, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		if err := t.WriteHeader(header("evidence.json", int64(len(raw)))); err != nil {
			return err
		}
		if _, err := t.Write(raw); err != nil {
			return err
		}
		return t.Close()
	}
	payload, err := j.writeProducedArchive(ctx, begin, recipients, repository.PointArchive, produce)
	if err != nil {
		return Sealed{}, err
	}
	m := &repository.Manifest{
		Kind: repository.KindProcedure, DataSet: repository.DataSet{Cluster: begin.Cluster, Namespace: begin.Namespace, Name: j.DataSet},
		Run: begin.Run, Tier: j.Tier, IntervalSeconds: int64(j.Interval / time.Second), Started: started, Finished: j.Now().UTC(),
		Program: j.Version, Recipients: begin.Recipients, Payload: payload,
		Checks: map[string]string{"catalog": fmt.Sprintf("sha256:%x", sha256.Sum256(in.Catalog)), "files": fmt.Sprint(len(files)), "backup": in.Backup},
	}
	objectSetChecks(sets, m.Checks)
	if in.Chain != nil {
		m.Checks[repository.ChainFromCheck], m.Checks[repository.ChainToCheck] = in.Chain.From, in.Chain.To
	}
	if m.References, m.ReferencePartCounts, err = references(sets); err != nil {
		return Sealed{}, at("commit", err)
	}
	upload := j.uploader(begin)
	rawEvidence, err := json.Marshal(evidence)
	if err != nil {
		return Sealed{}, err
	}
	// the catalog and the file list before the manifest: a published point always has what its restore steps need
	// before anything is decrypted
	if err := upload(ctx, repository.CatalogName, in.Catalog); err != nil {
		return Sealed{}, at("catalog", err)
	}
	if err := upload(ctx, repository.EvidenceName, rawEvidence); err != nil {
		return Sealed{}, at("evidence", err)
	}
	m.Checks["evidence"] = fmt.Sprintf("sha256:%x", sha256.Sum256(rawEvidence))
	var point string
	commit := func(ctx context.Context, name string, body []byte) error {
		if name == repository.ManifestName {
			point = repository.PointID(body)
		}
		return upload(ctx, name, body)
	}
	if err := repository.Commit(ctx, m, commit); err != nil {
		return Sealed{}, at("commit", err)
	}
	j.Log.Info("point sealed", "dataSet", j.DataSet, "backup", in.Backup, "run", begin.Run, "point", point, "files", len(files), "bytes", payload.Size)
	return Sealed{Point: point, Run: begin.Run, Bytes: payload.Size}, nil
}

// pointFiles lists the point's regular files in a stable order. Anything else (a link, a device) is refused: a point
// holds only what the steps wrote.
func pointFiles(root *os.Root) ([]string, error) {
	var files []string
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("%s is no regular file", p)
		}
		files = append(files, p)
		return nil
	})
	slices.Sort(files)
	if err == nil && len(files) == 0 {
		err = errors.New("the point holds no file")
	}
	return files, err
}

func header(name string, size int64) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size, Mode: 0o644, ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatPAX}
}

func archiveFile(t *tar.Writer, root *os.Root, rel string, expected map[string]procedure.Input) (procedure.Input, error) {
	f, err := root.Open(rel)
	if err != nil {
		return procedure.Input{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return procedure.Input{}, err
	}
	if err := t.WriteHeader(header("point/"+rel, info.Size())); err != nil {
		return procedure.Input{}, err
	}
	var h hash.Hash = sha256.New()
	n, err := io.Copy(io.MultiWriter(t, h), f)
	if err != nil {
		return procedure.Input{}, err
	}
	got := procedure.Input{Path: "/point/" + rel, Bytes: n, Digest: fmt.Sprintf("sha256:%x", h.Sum(nil))}
	if e, ok := expected[rel]; ok && (got.Bytes != e.Bytes || got.Digest != e.Digest) {
		return procedure.Input{}, step{"evidence", fmt.Errorf("%s differs from what its step reported", e.Path)}
	}
	return got, nil
}
