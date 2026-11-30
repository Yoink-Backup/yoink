package worker

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
	// Outputs are the capture steps' string outputs, which the manifest records for the point's restores
	// (repository.OutputCheckPrefix); short words only.
	Outputs map[string]string
	// Compression is how the seal compresses the point's chunks (chunks.go); the zero value is the default.
	Compression repository.Compression
}

// Sealed names the point a seal wrote: its ID (the manifest's SHA-256), its repository run and its files' size.
type Sealed struct {
	Point string `json:"id"`
	Run   string `json:"run"`
	Bytes int64  `json:"bytes"`
}

// Seal writes a captured point to the repository: every file of the point as chunks in the objects repository
// (chunks.go), one encrypted tar of the frozen catalog, the object sets' and the chunks' indexes and the steps'
// evidence, then the manifest. A file whose length or digest differs from its step's report, or a
// reported file that is missing, ends the seal before the manifest, so no point exists.
func (j *Job) Seal(ctx context.Context, in SealInput) (Sealed, error) {
	started := j.Now().UTC()
	var begin broker.BeginAnswer
	if err := j.Broker.Post(ctx, "/v1/begin", broker.Begin{DataSet: j.DataSet, Kind: api.KindBackup, DataSetKind: repository.KindProcedure, Backup: in.Backup}, &begin, answerLimit); err != nil {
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
	if err := repository.ValidateOutputs(in.Outputs); err != nil {
		return Sealed{}, at("outputs", err)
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
	compression := in.Compression
	if compression.Algorithm == "" {
		compression = repository.DefaultCompression
	}
	if err := compression.Validate(); err != nil {
		return Sealed{}, at("chunks", err)
	}
	// the newest point's indexes name what this point may reference instead of storing it again; an object set needs
	// them, while the chunks are only stored again without them
	previousSets, previousChunks, err := j.previousIndexes(ctx)
	if err != nil && len(in.ObjectSets) > 0 {
		return Sealed{}, at("objects", fmt.Errorf("the previous point's indexes: %w", err))
	}
	if err != nil {
		j.Log.Warn("the newest point's indexes are unreadable: every chunk is stored again", "dataSet", j.DataSet, "error", err)
	}
	sets, err := j.storeObjectSets(ctx, begin, recipients, root, in.ObjectSets, previousSets)
	if err != nil {
		return Sealed{}, err
	}
	stored, err := j.storeChunks(ctx, begin, recipients, root, files, expected, previousChunks, compression)
	if err != nil {
		return Sealed{}, err
	}
	chunkIndex, err := json.Marshal(stored.index)
	if err != nil {
		return Sealed{}, err
	}
	if len(chunkIndex) > repository.MaxChunkIndex {
		return Sealed{}, at("chunks", fmt.Errorf("the chunk index exceeds %d bytes", repository.MaxChunkIndex))
	}
	evidence := stored.evidence
	rawEvidence, err := json.Marshal(evidence)
	if err != nil {
		return Sealed{}, err
	}
	produce := func(_ context.Context, w io.Writer) error {
		t := tar.NewWriter(w)
		// the object sets' and the chunks' indexes right after the catalog, so the next seal reads them from the first
		// parts
		entries := []archiveEntry{{repository.CatalogName, in.Catalog}}
		for _, s := range sets {
			entries = append(entries, archiveEntry{repository.ObjectSetEntry(s.artifact), s.index})
		}
		entries = append(entries, archiveEntry{repository.ChunkIndexEntry, chunkIndex}, archiveEntry{"evidence.json", rawEvidence})
		for _, e := range entries {
			if err := t.WriteHeader(header(e.name, int64(len(e.body)))); err != nil {
				return err
			}
			if _, err := t.Write(e.body); err != nil {
				return err
			}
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
	for name, value := range in.Outputs {
		m.Checks[repository.OutputCheckPrefix+name] = value
	}
	m.Checks[repository.ChunksCheck] = repository.Digest(chunkIndex)
	m.Checks["compression"] = compression.String()
	m.Checks["chunkCount"] = fmt.Sprint(len(stored.index.Chunks))
	m.Checks["chunksStored"] = fmt.Sprint(stored.stored)
	m.Checks["chunkBytes"] = fmt.Sprint(stored.fileBytes)
	m.Checks["storedBytes"] = fmt.Sprint(stored.storedBytes)
	if m.References, m.ReferencePartCounts, err = references(sets, stored.index.Objects()); err != nil {
		return Sealed{}, at("commit", err)
	}
	upload := j.uploader(begin)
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
	j.Log.Info("point sealed", "dataSet", j.DataSet, "backup", in.Backup, "run", begin.Run, "point", point, "files", len(files),
		"chunks", len(stored.index.Chunks), "chunksStored", stored.stored, "storedBytes", stored.storedBytes, "compression", compression.String())
	var size int64
	for _, e := range evidence {
		size += e.Bytes
	}
	return Sealed{Point: point, Run: begin.Run, Bytes: size}, nil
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

// archiveEntry is one file of a point's archive.
type archiveEntry struct {
	name string
	body []byte
}

func header(name string, size int64) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size, Mode: 0o644, ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatPAX}
}
