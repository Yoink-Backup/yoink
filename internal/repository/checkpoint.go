package repository

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// A capture's stream server writes a checkpoint into its run's directory while it stores a directory artifact: the
// files it stored whole so far, every chunk uploaded, as segments checkpoint/<nnnnn>.age, each an age file (encrypted
// to the run's recipients like every part) of a ChunkIndex of the files stored since the segment before. A run whose
// capture ended before its seal so leaves what it stored, and the next capture of the data set may carry those files
// instead of reading them again, under the same rule as a file of the newest point (StoredObject.Reusable).
//
// A checkpoint is no point: a run without a manifest is incomplete, which every listing leaves out (Catalog), the
// copier copies nothing of it, and no restore reads it. A sealed run's checkpoint stays beside its point.

// MaxCheckpointSegment bounds one segment's plaintext, well below a part (PartSize).
const MaxCheckpointSegment = 16 << 20

// MaxCheckpointSegments bounds the segments of one run's checkpoint: a stream server writes no more.
const MaxCheckpointSegments = 500

var checkpointRE = regexp.MustCompile(`^checkpoint/\d{5}\.age$`)

// CheckpointName is the name of a checkpoint's n-th segment in its run's directory.
func CheckpointName(n int) string { return fmt.Sprintf("checkpoint/%05d.age", n) }

// IsCheckpointName says whether name is a checkpoint's segment: checkpoint/<nnnnn>.age.
func IsCheckpointName(name string) bool { return checkpointRE.MatchString(name) }

// Checkpoint is an unfinished run's checkpoint found in a listing: the run, its directory and the segments' names in
// the order they were written.
type Checkpoint struct {
	Run      string
	Dir      string
	Segments []string
}

// NewestCheckpoint is the checkpoint of the newest run of d before the run before (a capture's own) that has no
// manifest and is newer than every run of d that has one.
func NewestCheckpoint(objects []store.Object, d DataSet, before string) (Checkpoint, bool) {
	var newestPoint string
	runs := map[string]*Checkpoint{}
	for _, o := range objects {
		b, name, ok := parseRunKey(o.Key)
		if !ok || b.DataSet != d {
			continue
		}
		switch {
		case name == ManifestName:
			newestPoint = max(newestPoint, b.Run)
		case IsCheckpointName(name) && b.Run < before:
			c := runs[b.Run]
			if c == nil {
				c = &Checkpoint{Run: b.Run, Dir: b.Dir}
				runs[b.Run] = c
			}
			c.Segments = append(c.Segments, name)
		}
	}
	var newest *Checkpoint
	for run, c := range runs {
		if run > newestPoint && (newest == nil || run > newest.Run) {
			newest = c
		}
	}
	if newest == nil {
		return Checkpoint{}, false
	}
	slices.Sort(newest.Segments)
	return *newest, true
}

// ReadCheckpointSegment reads one segment's plaintext: a chunk index of this chunker whose files name its chunks.
func ReadCheckpointSegment(plain []byte) (*ChunkIndex, error) {
	var x ChunkIndex
	if err := json.Unmarshal(plain, &x); err != nil {
		return nil, fmt.Errorf("a checkpoint segment: %w", err)
	}
	if x.Chunker != ChunkerName {
		return nil, errors.New("a checkpoint segment of another chunker")
	}
	if err := x.Validate(); err != nil {
		return nil, fmt.Errorf("a checkpoint segment: %w", err)
	}
	return &x, nil
}

// CheckpointMerge joins a checkpoint's segments into one index one at a time, in the order they were written, and
// holds no segment once it added it: a reader of a checkpoint of many segments holds the merged index and one segment,
// not every segment and their merge.
type CheckpointMerge struct {
	out ChunkIndex
	// place is each chunk's position in out.Chunks by its stored copy, file each file's in out.Files by its path
	place map[storedCopy]int
	file  map[string]int
}

// NewCheckpointMerge is an empty merge.
func NewCheckpointMerge() *CheckpointMerge {
	return &CheckpointMerge{out: ChunkIndex{Chunker: ChunkerName, Chunks: []Chunk{}, Files: []ChunkedFile{}}, place: map[storedCopy]int{}, file: map[string]int{}}
}

// Add adds the segment written next: each of its files replaces one of the same path an earlier segment held.
func (m *CheckpointMerge) Add(x *ChunkIndex) {
	for _, f := range x.Files {
		g := ChunkedFile{Path: f.Path, Size: f.Size, Digest: f.Digest, Chunks: make([]int, 0, len(f.Chunks))}
		for _, n := range f.Chunks {
			c := x.Chunks[n]
			key := storedCopy{c.ID, c.SHA256}
			k, ok := m.place[key]
			if !ok {
				k = len(m.out.Chunks)
				m.place[key] = k
				m.out.Chunks = append(m.out.Chunks, c)
			}
			g.Chunks = append(g.Chunks, k)
		}
		if i, ok := m.file[f.Path]; ok {
			m.out.Files[i] = g
			continue
		}
		m.file[f.Path] = len(m.out.Files)
		m.out.Files = append(m.out.Files, g)
	}
}

// Index is the merged index, without the chunks that only files written again later named. The merge takes no
// segment after it.
func (m *CheckpointMerge) Index() *ChunkIndex {
	m.place, m.file = nil, nil
	used := make([]bool, len(m.out.Chunks))
	for _, f := range m.out.Files {
		for _, n := range f.Chunks {
			used[n] = true
		}
	}
	// compact in place: each kept chunk moves to its new position, which is never after its old one
	moved := make([]int, len(m.out.Chunks))
	kept := 0
	for i, c := range m.out.Chunks {
		if used[i] {
			moved[i] = kept
			m.out.Chunks[kept] = c
			kept++
		}
	}
	clear(m.out.Chunks[kept:])
	m.out.Chunks = m.out.Chunks[:kept]
	for _, f := range m.out.Files {
		for k, n := range f.Chunks {
			f.Chunks[k] = moved[n]
		}
	}
	return &m.out
}

// SubIndex is the index of files of x: the files and the chunks they name, numbered anew.
func SubIndex(x *ChunkIndex, files []ChunkedFile) ChunkIndex {
	out := ChunkIndex{Chunker: x.Chunker, Chunks: []Chunk{}, Files: []ChunkedFile{}}
	out.add(x, files, map[storedCopy]int{})
	return out
}

// WriteSubIndex writes the JSON of SubIndex(x, files) to w, byte for byte what json.Marshal writes for it, a chunk and
// a file at a time: it holds the new numbering of the chunks, not the index.
func WriteSubIndex(w io.Writer, x *ChunkIndex, files []ChunkedFile) error {
	bw := bufio.NewWriter(w)
	place := map[storedCopy]int{}
	write := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			panic(fmt.Sprintf("an index: %v", err))
		}
		_, _ = bw.Write(raw)
	}
	_, _ = bw.WriteString(`{"chunker":`)
	write(x.Chunker)
	_, _ = bw.WriteString(`,"chunks":[`)
	for _, f := range files {
		for _, n := range f.Chunks {
			c := x.Chunks[n]
			key := storedCopy{c.ID, c.SHA256}
			if _, ok := place[key]; ok {
				continue
			}
			if len(place) > 0 {
				_ = bw.WriteByte(',')
			}
			place[key] = len(place)
			write(c)
		}
	}
	_, _ = bw.WriteString(`],"files":[`)
	for i, f := range files {
		g := ChunkedFile{Path: f.Path, Size: f.Size, Digest: f.Digest, Chunks: make([]int, 0, len(f.Chunks))}
		for _, n := range f.Chunks {
			c := x.Chunks[n]
			g.Chunks = append(g.Chunks, place[storedCopy{c.ID, c.SHA256}])
		}
		if i > 0 {
			_ = bw.WriteByte(',')
		}
		write(g)
	}
	_, _ = bw.WriteString(`]}`)
	return bw.Flush()
}

// WriteIndex writes the JSON of x to w, byte for byte what json.Marshal writes for it, a chunk and a file at a time.
func WriteIndex(w io.Writer, x *ChunkIndex) error {
	bw := bufio.NewWriter(w)
	write := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			panic(fmt.Sprintf("an index: %v", err))
		}
		_, _ = bw.Write(raw)
	}
	list := func(name string, n int, item func(i int) any) {
		_, _ = bw.WriteString(`,"` + name + `":`)
		if n == 0 && item == nil {
			_, _ = bw.WriteString("null")
			return
		}
		_ = bw.WriteByte('[')
		for i := range n {
			if i > 0 {
				_ = bw.WriteByte(',')
			}
			write(item(i))
		}
		_ = bw.WriteByte(']')
	}
	_, _ = bw.WriteString(`{"chunker":`)
	write(x.Chunker)
	if x.Chunks == nil {
		list("chunks", 0, nil)
	} else {
		list("chunks", len(x.Chunks), func(i int) any { return x.Chunks[i] })
	}
	if x.Files == nil {
		list("files", 0, nil)
	} else {
		list("files", len(x.Files), func(i int) any { return x.Files[i] })
	}
	if len(x.Directories) > 0 {
		list("directories", len(x.Directories), func(i int) any { return x.Directories[i] })
	}
	_ = bw.WriteByte('}')
	return bw.Flush()
}

// storedCopy names a chunk by its stored copy's ID and its SHA-256, sharing the chunk's strings.
type storedCopy struct{ id, sha256 string }

// add adds files of x to the index with their chunks, each chunk once by its stored copy's ID and SHA-256 (place).
func (out *ChunkIndex) add(x *ChunkIndex, files []ChunkedFile, place map[storedCopy]int) {
	for _, f := range files {
		g := ChunkedFile{Path: f.Path, Size: f.Size, Digest: f.Digest, Chunks: make([]int, 0, len(f.Chunks))}
		for _, n := range f.Chunks {
			c := x.Chunks[n]
			key := storedCopy{c.ID, c.SHA256}
			k, ok := place[key]
			if !ok {
				k = len(out.Chunks)
				place[key] = k
				out.Chunks = append(out.Chunks, c)
			}
			g.Chunks = append(g.Chunks, k)
		}
		out.Files = append(out.Files, g)
	}
}
