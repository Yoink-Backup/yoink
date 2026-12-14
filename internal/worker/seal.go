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
	// Chain bounds a delta point of a chained procedure, which the manifest records; nil for any other point.
	Chain *repository.Chain
	// Outputs are the capture steps' string outputs, which the manifest records for the point's restores
	// (repository.OutputCheckPrefix); short words only.
	Outputs map[string]string
	// Compression is how the seal compresses the point's chunks (chunks.go); the zero value is the default. A capture
	// whose steps streamed their artifacts keeps the compression its stream server chose.
	Compression repository.Compression
	// Records is the directory of the capture's stream server's records (ServeCapture): the run it began, which the
	// seal continues, and each streamed artifact's chunks; empty, or a directory without a run, when no step streamed.
	Records string
}

// Sealed names the point a seal wrote: its ID (the manifest's SHA-256), its repository run and its files' size.
type Sealed struct {
	Point string `json:"id"`
	Run   string `json:"run"`
	Bytes int64  `json:"bytes"`
}

// Seal writes a captured point to the repository: every file of the point as chunks in the objects repository
// (chunks.go), the artifacts the capture's stream server stored already by its records, one encrypted tar of the frozen
// catalog, the chunk index and the steps' evidence, then the manifest. A file whose length or digest differs from its
// step's report, or a reported file that is neither in the point nor recorded so, ends the seal before the manifest, so
// no point exists.
func (j *Job) Seal(ctx context.Context, in SealInput) (Sealed, error) {
	started := j.Now().UTC()
	run, records, err := streamRecords(in.Records)
	if err != nil {
		return Sealed{}, at("records", err)
	}
	req := broker.Begin{DataSet: j.DataSet, Kind: api.KindBackup, DataSetKind: repository.KindProcedure, Backup: in.Backup}
	if run != nil {
		// the run the stream server began, whose start bounds which chunks it reused
		req.Run, in.Compression = run.Run, run.Compression
		if t, err := repository.RunTime(run.Run); err == nil {
			started = t
		}
	}
	var begin broker.BeginAnswer
	if err := j.Broker.Post(ctx, "/v1/begin", req, &begin, answerLimit); err != nil {
		return Sealed{}, err
	}
	if run != nil && begin.Run != run.Run {
		return Sealed{}, at("begin", fmt.Errorf("the broker began run %s, not the stream server's %s", begin.Run, run.Run))
	}
	return j.seal(ctx, begin, in, records, started)
}

func (j *Job) seal(ctx context.Context, begin broker.BeginAnswer, in SealInput, records []streamRecord, started time.Time) (Sealed, error) {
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
	var adopted []streamRecord
	directories := map[string]procedure.Input{}
	for _, e := range in.Evidence {
		rel, ok := strings.CutPrefix(e.Path, "/point/")
		if !ok {
			return Sealed{}, at("evidence", fmt.Errorf("reported file %s is not in the point", e.Path))
		}
		if slices.Contains(files, rel) && !e.Directory {
			expected[rel] = e
			continue
		}
		// a streamed artifact: the record of the stream that took exactly what its step wrote, one file or a directory
		i := slices.IndexFunc(records, func(r streamRecord) bool {
			if e.Directory {
				return r.Directory != nil && *r.Directory == e
			}
			f := r.Index.Files[0]
			return r.Directory == nil && f.Path == rel && f.Size == e.Bytes && f.Digest == e.Digest
		})
		if i < 0 && e.Directory && slices.ContainsFunc(files, func(f string) bool { return strings.HasPrefix(f, rel+"/") }) {
			// a directory artifact whose files a local capture wrote into the point
			directories[rel] = e
			continue
		}
		if i < 0 {
			return Sealed{}, at("evidence", fmt.Errorf("reported file %s is neither in the point nor stored by its stream", e.Path))
		}
		adopted = append(adopted, records[i])
	}
	if len(files) == 0 && len(adopted) == 0 {
		return Sealed{}, at("point", errors.New("the point holds no file"))
	}
	compression := in.Compression
	if compression.Algorithm == "" {
		compression = repository.DefaultCompression
	}
	if err := compression.Validate(); err != nil {
		return Sealed{}, at("chunks", err)
	}
	// the newest point's chunk index and the checkpoint after it name what this point may reference instead of storing
	// it again; without them the chunks are only stored again
	// the earlier indexes for files the seal stores itself, and to count what a stream server that counted nothing stored
	uncounted := slices.ContainsFunc(adopted, func(r streamRecord) bool { return r.Stored == nil })
	r := sealReuse(len(files) > 0 || uncounted, func() reuse { return j.reuseFor(ctx, begin.Run) })
	stored, err := j.storeChunks(ctx, begin, recipients, root, files, expected, directories, adopted, r, compression)
	if err != nil {
		return Sealed{}, err
	}
	r = reuse{}
	index, err := chunkIndexEntry(&stored.index)
	if err != nil {
		return Sealed{}, err
	}
	evidence := stored.evidence
	rawEvidence, err := json.Marshal(evidence)
	if err != nil {
		return Sealed{}, err
	}
	produce := func(_ context.Context, w io.Writer) error {
		t := tar.NewWriter(w)
		// the chunk index right after the catalog, so the next seal reads it from the first parts
		entries := []archiveEntry{{repository.CatalogName, in.Catalog}, {repository.ChunkIndexEntry, nil}, {"evidence.json", rawEvidence}}
		for _, e := range entries {
			if e.name == repository.ChunkIndexEntry {
				if err := t.WriteHeader(header(e.name, index.size)); err != nil {
					return err
				}
				if err := index.write(t); err != nil {
					return err
				}
				continue
			}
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
		Checks: map[string]string{"catalog": fmt.Sprintf("sha256:%x", sha256.Sum256(in.Catalog)), "files": fmt.Sprint(len(stored.index.Files)), "backup": in.Backup},
	}
	if in.Chain != nil {
		m.Checks[repository.ChainFromCheck], m.Checks[repository.ChainToCheck] = in.Chain.From, in.Chain.To
	}
	for name, value := range in.Outputs {
		m.Checks[repository.OutputCheckPrefix+name] = value
	}
	m.Checks[repository.ChunksCheck] = index.digest
	m.Checks["compression"] = compression.String()
	m.Checks["chunkCount"] = fmt.Sprint(len(stored.index.Chunks))
	m.Checks["chunksStored"] = fmt.Sprint(stored.stored)
	m.Checks["chunkBytes"] = fmt.Sprint(stored.fileBytes)
	m.Checks["storedBytes"] = fmt.Sprint(stored.storedBytes)
	if m.References, m.ReferencePartCounts, err = chunkReferences(stored.index.Chunks); err != nil {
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
	j.Log.Info("point sealed", "dataSet", j.DataSet, "backup", in.Backup, "run", begin.Run, "point", point, "files", len(stored.index.Files),
		"chunks", len(stored.index.Chunks), "chunksStored", stored.stored, "storedBytes", stored.storedBytes, "compression", compression.String())
	var size int64
	for _, f := range stored.index.Files {
		size += f.Size
	}
	return Sealed{Point: point, Run: begin.Run, Bytes: size}, nil
}

// pointFiles lists the files the steps wrote into the point's directory in a stable order. Anything else (a link, a
// device) is refused: a point holds only what the steps wrote.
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

// sealReuse is what a seal may reuse of its data set's earlier runs: read's, the newest point's index and the
// checkpoint, when it needs them (need: the point holds files the seal stores itself, or a stream record counts no
// stored chunks), and nothing when every artifact streamed, whose stream server reused what it could and counted what
// it stored.
func sealReuse(need bool, read func() reuse) reuse {
	if !need {
		return reuse{}
	}
	return read()
}

// indexEntry is the point's chunk index as its archive entry: its size, its digest (repository.Digest) and a write of
// its bytes.
type indexEntry struct {
	size   int64
	digest string
	write  func(io.Writer) error
}

// chunkIndexEntry is the archive entry of x, which may hold at most repository.MaxChunkIndex bytes. It writes x twice
// a chunk and a file at a time (repository.WriteIndex), once now for its size and digest and once into the archive,
// so the seal never holds the index's bytes.
func chunkIndexEntry(x *repository.ChunkIndex) (indexEntry, error) {
	h := sha256.New()
	counted := &countingWriter{w: h}
	if err := repository.WriteIndex(counted, x); err != nil {
		return indexEntry{}, err
	}
	if counted.n > repository.MaxChunkIndex {
		return indexEntry{}, at("chunks", fmt.Errorf("the chunk index exceeds %d bytes", repository.MaxChunkIndex))
	}
	return indexEntry{size: counted.n, digest: fmt.Sprintf("sha256:%x", h.Sum(nil)), write: func(w io.Writer) error {
		return repository.WriteIndex(w, x)
	}}, nil
}
