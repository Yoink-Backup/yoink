package repository_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// runListing is a repository listing of these runs' objects, by run and name below the run's directory.
func runListing(t *testing.T, objects map[string][]string) []store.Object {
	t.Helper()
	var out []store.Object
	for run, names := range objects {
		for _, name := range names {
			key, err := ds.ObjectKey(run, name)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, store.Object{Key: key, Size: 10})
		}
	}
	return out
}

// A checkpoint lies in an unfinished run's directory, which counts as no backup: a capture resumes from the newest
// one after the data set's newest point and before its own run.
func TestTheNewestCheckpointIsTheNewestUnfinishedRunsAfterTheNewestPoint(t *testing.T) {
	objects := runListing(t, map[string][]string{
		"20261123t010000z": {repository.CheckpointName(0)},                                                 // older than the point
		"20261124t010000z": {repository.PartName(0), repository.ManifestName},                              // the newest point
		"20261124t020000z": {repository.CheckpointName(1), repository.CheckpointName(0), "data/00000.age"}, // unfinished
		"20261124t030000z": {repository.PartName(0)},                                                       // unfinished, no checkpoint
		"20261124t040000z": {repository.CheckpointName(0)},                                                 // the capture's own run
	})
	if got := repository.Catalog(objects)[ds]; len(got) != 1 || got[0].Run != "20261124t010000z" {
		t.Fatalf("a run with a checkpoint counts as a backup: %+v", got)
	}
	cp, ok := repository.NewestCheckpoint(objects, ds, "20261124t040000z")
	dir, _ := ds.BackupDir("20261124t020000z")
	if !ok || cp.Run != "20261124t020000z" || cp.Dir != dir || !slices.Equal(cp.Segments, []string{"checkpoint/00000.age", "checkpoint/00001.age"}) {
		t.Fatalf("%+v %v", cp, ok)
	}
	if cp, ok := repository.NewestCheckpoint(objects, ds, "20261124t050000z"); !ok || cp.Run != "20261124t040000z" {
		t.Fatalf("a later capture resumes from %+v %v", cp, ok)
	}
	// a point sealed after the unfinished run holds what the next capture reuses
	sealed := append(objects, runListing(t, map[string][]string{"20261124t035000z": {repository.ManifestName}})...)
	if cp, ok := repository.NewestCheckpoint(sealed, ds, "20261124t040000z"); ok {
		t.Fatalf("a checkpoint older than the newest point: %+v", cp)
	}
	// a run whose manifest exists is a point, whatever else its directory holds
	if cp, ok := repository.NewestCheckpoint(runListing(t, map[string][]string{"20261124t020000z": {repository.CheckpointName(0), repository.ManifestName}}), ds, "20261124t040000z"); ok {
		t.Fatalf("a point's checkpoint: %+v", cp)
	}
	other := repository.DataSet{Cluster: ds.Cluster, Namespace: ds.Namespace, Name: "other"}
	if cp, ok := repository.NewestCheckpoint(objects, other, "20261124t050000z"); ok {
		t.Fatalf("another data set's checkpoint: %+v", cp)
	}
}

func TestACheckpointSegmentIsNamedInItsRun(t *testing.T) {
	key, err := ds.ObjectKey("20261124t101500z", repository.CheckpointName(7))
	if err != nil || key != "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t101500z/checkpoint/00007.age" {
		t.Fatalf("%q %v", key, err)
	}
	for _, name := range []string{"checkpoint/7.age", "checkpoint/00007.age/x", "checkpoint/../manifest.json"} {
		if _, err := ds.ObjectKey("20261124t101500z", name); err == nil {
			t.Errorf("%q is accepted", name)
		}
	}
}

// A checkpoint's segments together are one chunk index: a file a later segment holds again is the later one's.
func TestACheckpointsSegmentsMergeLaterFilesFirst(t *testing.T) {
	chunk := func(id string, size int64) repository.Chunk {
		return repository.Chunk{SHA256: id, Size: size, Compression: repository.CompressionNone, ID: id,
			Parts: []repository.ObjectPart{{Name: repository.ObjectPartName(id, 0)}}}
	}
	a, b := chunk("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 3), chunk("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 4)
	first := &repository.ChunkIndex{Chunker: repository.ChunkerName, Chunks: []repository.Chunk{a, b},
		Files: []repository.ChunkedFile{{Path: "d/x", Size: 3, Digest: "sha256:1", Chunks: []int{0}}, {Path: "d/y", Size: 4, Digest: "sha256:2", Chunks: []int{1}}}}
	second := &repository.ChunkIndex{Chunker: repository.ChunkerName, Chunks: []repository.Chunk{b},
		Files: []repository.ChunkedFile{{Path: "d/x", Size: 4, Digest: "sha256:3", Chunks: []int{0}}}}
	merge := repository.NewCheckpointMerge()
	merge.Add(first)
	merge.Add(second)
	merged := merge.Index()
	if err := merged.Validate(); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range merged.Files {
		got[f.Path] = f.Digest + "/" + merged.Chunks[f.Chunks[0]].ID[:1]
	}
	if len(merged.Files) != 2 || got["d/x"] != "sha256:3/b" || got["d/y"] != "sha256:2/b" || len(merged.Chunks) != 1 {
		t.Fatalf("%+v", merged)
	}
	raw, _ := json.Marshal(first)
	if x, err := repository.ReadCheckpointSegment(raw); err != nil || len(x.Files) != 2 {
		t.Fatalf("%+v %v", x, err)
	}
	for name, raw := range map[string]string{"no index": `[]`, "another chunker": `{"chunker":"other","chunks":[],"files":[]}`,
		"a file without its chunk": `{"chunker":"` + repository.ChunkerName + `","chunks":[],"files":[{"path":"d/x","size":3,"digest":"sha256:1","chunks":[0]}]}`} {
		if _, err := repository.ReadCheckpointSegment([]byte(raw)); err == nil {
			t.Errorf("%s: read", name)
		}
	}
}

// A sub-index written a chunk and a file at a time is byte for byte the sub-index json.Marshal writes: a chunk two
// files name once, the files' chunks numbered anew in the order they are first named, and no chunk of another file.
func TestASubIndexWrittenInPiecesIsTheMarshaledSubIndex(t *testing.T) {
	chunk := func(id string, size int64) repository.Chunk {
		return repository.Chunk{SHA256: id, Size: size, Compression: repository.CompressionNone, ID: id,
			Parts: []repository.ObjectPart{{Name: repository.ObjectPartName(id, 0), VersionID: "v-" + id[:4]}}}
	}
	a, b, c := chunk("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 3), chunk("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 4), chunk("cccccccccccccccccccccccccccccccc", 5)
	x := &repository.ChunkIndex{Chunker: repository.ChunkerName, Chunks: []repository.Chunk{a, b, c},
		Files: []repository.ChunkedFile{
			{Path: "d/x", Size: 7, Digest: "sha256:1", Chunks: []int{1, 0}},
			{Path: "d/y", Size: 5, Digest: "sha256:2", Chunks: []int{2}},
			{Path: "d/<z>", Size: 4, Digest: "sha256:3", Chunks: []int{1}},
		}}
	for name, files := range map[string][]repository.ChunkedFile{"all": x.Files, "some": {x.Files[0], x.Files[2]}, "none": {}} {
		want, err := json.Marshal(repository.SubIndex(x, files))
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := repository.WriteSubIndex(&got, x, files); err != nil {
			t.Fatal(err)
		}
		if got.String() != string(want) {
			t.Errorf("%s:\n%s\n%s", name, got.String(), want)
		}
	}
}

// An index written a chunk and a file at a time is byte for byte the index json.Marshal writes: with and without
// chunks, files and directories, and with characters JSON escapes.
func TestAnIndexWrittenInPiecesIsTheMarshaledIndex(t *testing.T) {
	c := repository.Chunk{SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Size: 3, Compression: repository.CompressionNone, ID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Parts: []repository.ObjectPart{{Name: repository.ObjectPartName("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 0)}}}
	for name, x := range map[string]*repository.ChunkIndex{
		"nothing": {Chunker: repository.ChunkerName},
		"empty":   {Chunker: repository.ChunkerName, Chunks: []repository.Chunk{}, Files: []repository.ChunkedFile{}},
		"files": {Chunker: repository.ChunkerName, Chunks: []repository.Chunk{c, c},
			Files:       []repository.ChunkedFile{{Path: "d/<x>&y", Size: 3, Digest: "sha256:1", Chunks: []int{0}}, {Path: "d/z", Size: 3, Digest: "sha256:2", Chunks: []int{1}}},
			Directories: []string{"d"}},
	} {
		want, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := repository.WriteIndex(&got, x); err != nil {
			t.Fatal(err)
		}
		if got.String() != string(want) {
			t.Errorf("%s:\n%s\n%s", name, got.String(), want)
		}
	}
}
