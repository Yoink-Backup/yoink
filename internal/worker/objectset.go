package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/parallel"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// An object set is a capture artifact of type versionedObjectSet: instead of copying an object store's bytes onto the
// run volume, a capture step writes an inventory of the exact versions the point needs, and the seal stores each of them
// in the objects repository (encrypted like every part, under a random ID) unless the previous point holds a copy the
// reuse window (repository.ReuseDays) still lets it reference. The point's archive holds each set's object index,
// objectsets/<artifact>.json, right after its catalog, and the manifest vouches for it (check objectset/<artifact>) and
// lists the stored objects as its References, which the copier copies to the second region before the manifest.

// ObjectSet is one versionedObjectSet artifact a seal stores: its name, its inventory's path within the point and the
// versioned bucket its versions lie in, read with a read-only key of that bucket.
type ObjectSet struct {
	Artifact  string
	Inventory string
	Source    BucketSource
}

// Limits of one inventory.
const (
	maxInventory        = 64 << 20
	maxInventoryObjects = 1_000_000
	maxObjectKey        = 1024
)

var (
	hexSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// inventoryObject is one exact version an inventory names; SHA256 (hex) is optional, the seal hashes every version.
type inventoryObject struct {
	Key       string `json:"key"`
	VersionID string `json:"versionId"`
	Size      *int64 `json:"size"`
	SHA256    string `json:"sha256,omitempty"`
}

// readInventory reads and checks an inventory from the point: every key once, non-empty UTF-8 of at most 1024 bytes,
// a version (the "null" version of an object written while its bucket's versioning was off included), a size and, if
// given, a SHA-256.
func readInventory(root *os.Root, rel string) ([]inventoryObject, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxInventory+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxInventory {
		return nil, fmt.Errorf("the inventory exceeds %d bytes", maxInventory)
	}
	var doc struct {
		Objects *[]inventoryObject `json:"objects"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("the inventory: %w", err)
	}
	if doc.Objects == nil {
		return nil, errors.New("the inventory lists no objects")
	}
	objects := *doc.Objects
	if len(objects) > maxInventoryObjects {
		return nil, fmt.Errorf("the inventory lists more than %d objects", maxInventoryObjects)
	}
	seen := make(map[string]bool, len(objects))
	for i, o := range objects {
		switch {
		case o.Key == "" || len(o.Key) > maxObjectKey || !utf8.ValidString(o.Key):
			return nil, fmt.Errorf("object %d of the inventory has no valid key", i)
		case seen[o.Key]:
			return nil, fmt.Errorf("object %d of the inventory repeats a key", i)
		case o.VersionID == "":
			return nil, fmt.Errorf("object %d of the inventory names no version", i)
		case o.Size == nil || *o.Size < 0:
			return nil, fmt.Errorf("object %d of the inventory has no size", i)
		case o.SHA256 != "" && !hexSHA256.MatchString(o.SHA256):
			return nil, fmt.Errorf("object %d of the inventory has no hex SHA-256", i)
		}
		seen[o.Key] = true
	}
	return objects, nil
}

// storedSet is an object set as the seal stored it: its index's bytes and what it stored and references.
type storedSet struct {
	artifact string
	index    []byte
	objects  []repository.BucketObject
	stored   int
	bytes    int64
}

// storeObjectSets stores every set's versions, each set sorted by artifact, reusing what the previous point holds.
func (j *Job) storeObjectSets(ctx context.Context, begin broker.BeginAnswer, recipients []age.Recipient, root *os.Root, sets []ObjectSet, previous map[string]repository.BucketIndex) ([]storedSet, error) {
	if len(sets) == 0 {
		return nil, nil
	}
	sets = slices.Clone(sets)
	slices.SortFunc(sets, func(a, b ObjectSet) int { return strings.Compare(a.Artifact, b.Artifact) })
	for i, s := range sets {
		if !repository.IsArtifactName(s.Artifact) || (i > 0 && sets[i-1].Artifact == s.Artifact) || s.Source.Bucket == "" {
			return nil, at("objects", fmt.Errorf("object set %q needs a unique artifact name and its source bucket", s.Artifact))
		}
	}
	runStart, err := repository.RunTime(begin.Run)
	if err != nil {
		return nil, at("objects", err)
	}
	objects, err := j.newObjectStore(begin, recipients, runStart)
	if err != nil {
		return nil, at("objects", err)
	}
	out := make([]storedSet, 0, len(sets))
	for _, set := range sets {
		inventory, err := readInventory(root, set.Inventory)
		if err != nil {
			return nil, at("objects", fmt.Errorf("object set %s: %w", set.Artifact, err))
		}
		held := map[string]repository.BucketObject{}
		if p, ok := previous[set.Artifact]; ok && p.Bucket == set.Source.Bucket {
			for _, o := range p.Objects {
				held[o.Key+"\x00"+o.SourceVersion] = o
			}
		}
		src := set.Source.client()
		src.HTTP = j.SourceHTTP
		if src.HTTP == nil {
			src.HTTP = &http.Client{} // the run's deadline bounds a transfer, which may be large
		}
		stored := storedSet{artifact: set.Artifact}
		index := repository.BucketIndex{Bucket: set.Source.Bucket, Objects: make([]repository.BucketObject, len(inventory))}
		fresh := make([]bool, len(inventory))
		// the objects move on the Job's workers, each one object at a time, which bounds the parts held in memory
		err = parallel.Each(ctx, len(inventory), j.objectWorkers(), func(ctx context.Context, i int) error {
			want := inventory[i]
			mismatch := failure.Classed(failure.VerifyMismatch, at("objects", fmt.Errorf("an object of set %s differs from its inventory", set.Artifact)))
			// a null version (written while the bucket's versioning was off) is replaced in place by a later write: its
			// Last-Modified tells one write from the next, so a copy counts only for the write it was made of
			var nullModified time.Time
			var err error
			if want.VersionID == nullVersion {
				if nullModified, err = j.nullVersion(ctx, src, set.Source.Bucket, want); err != nil {
					if errors.Is(err, errChanged) {
						return mismatch
					}
					return at("objects", fmt.Errorf("an object of set %s: %w", set.Artifact, store.Keyless(err)))
				}
			}
			o, ok := held[want.Key+"\x00"+want.VersionID]
			if !ok || !o.Reusable(runStart) || (want.VersionID == nullVersion && !o.LastModified.Equal(nullModified)) {
				// a key may name data: no error names one
				v := store.Version{Key: want.Key, VersionID: want.VersionID, LastModified: nullModified}
				var reused bool
				if o, reused, err = objects.put(ctx, src, set.Source.Bucket, v, *want.Size, want.SHA256); err != nil {
					return at("objects", fmt.Errorf("an object of set %s: %w", set.Artifact, store.Keyless(err)))
				}
				if !reused && want.VersionID == nullVersion {
					// written again while it was read: the copy may be of neither write
					after, err := j.nullVersion(ctx, src, set.Source.Bucket, want)
					if err != nil && !errors.Is(err, errChanged) {
						return at("objects", fmt.Errorf("an object of set %s: %w", set.Artifact, store.Keyless(err)))
					}
					if err != nil || !after.Equal(nullModified) {
						return mismatch
					}
				}
				fresh[i] = !reused
			} else if o.Metadata == nil {
				// a copy stored before the seal kept metadata: the version's metadata, which never changes, from its source
				h, err := src.HeadVersion(ctx, set.Source.Bucket, want.Key, want.VersionID)
				if err != nil {
					return at("objects", fmt.Errorf("an object of set %s: %w", set.Artifact, store.Keyless(err)))
				}
				o.Metadata = s3.Metadata(h)
			}
			if o.Size != *want.Size || (want.SHA256 != "" && o.SHA256 != want.SHA256) {
				return mismatch
			}
			index.Objects[i] = o
			return nil
		})
		if err != nil {
			return nil, err
		}
		for i, o := range index.Objects {
			if fresh[i] {
				stored.stored++
			}
			stored.bytes += o.Size
		}
		slices.SortFunc(index.Objects, func(a, b repository.BucketObject) int { return strings.Compare(a.Key, b.Key) })
		if stored.index, err = json.Marshal(index); err != nil {
			return nil, err
		}
		// the next seal reads at most this much of an index: a larger one would fail every later seal of the data set
		if len(stored.index) > repository.MaxObjectIndex {
			return nil, at("objects", fmt.Errorf("the object index of set %s exceeds %d bytes", set.Artifact, repository.MaxObjectIndex))
		}
		stored.objects = index.Objects
		out = append(out, stored)
	}
	return out, nil
}

// previousIndexes reads the object set indexes and the chunk index of the data set's newest point, which follow its
// catalog at the start of its archive; none when the data set has no point yet.
func (j *Job) previousIndexes(ctx context.Context) (map[string]repository.BucketIndex, *repository.ChunkIndex, error) {
	var answer broker.ReadAnswer
	if err := j.Broker.Post(ctx, "/v1/read", broker.Read{DataSet: j.DataSet}, &answer, answerLimit); err != nil {
		if strings.Contains(err.Error(), " 404 ") {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	m, err := repository.ReadManifest(answer.PointManifest)
	if err != nil {
		return nil, nil, err
	}
	if m.Payload.Format != repository.PointArchive {
		return nil, nil, fmt.Errorf("the newest point holds %s", m.Payload.Format)
	}
	id, err := repository.ReadIdentity(answer.Identity)
	if err != nil {
		return nil, nil, err
	}
	reader, writer := io.Pipe()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, j.parts(answer), m, writer, id)
		_ = writer.CloseWithError(err)
		done <- err
	}()
	indexes, chunks, readErr := repository.ReadPointIndexes(reader, m.Checks)
	_ = reader.CloseWithError(errors.New("read"))
	cancel()
	fetchErr := <-done
	if readErr != nil {
		return nil, nil, readErr
	}
	// reading stops after the indexes, so the fetch ends early by design; only a failure before them counts
	if indexes == nil && fetchErr != nil {
		return nil, nil, fetchErr
	}
	return indexes, chunks, nil
}

// nullVersion is the version S3 gives an object written while its bucket's versioning was off.
const nullVersion = "null"

var errChanged = errors.New("the object differs from its inventory")

// nullVersion reads the null version's Last-Modified and checks its size against the inventory (errChanged).
func (j *Job) nullVersion(ctx context.Context, src *s3.Client, bucket string, want inventoryObject) (time.Time, error) {
	h, err := src.HeadVersion(ctx, bucket, want.Key, nullVersion)
	if err != nil {
		return time.Time{}, err
	}
	modified, err := http.ParseTime(h.Get("Last-Modified"))
	if err != nil {
		return time.Time{}, fmt.Errorf("the null version has no Last-Modified: %w", err)
	}
	if h.Get("Content-Length") != fmt.Sprint(*want.Size) {
		return time.Time{}, errChanged
	}
	return modified.UTC(), nil
}

// references are the IDs every set's objects and every chunk lie under, sorted, with each one's part count.
func references(sets []storedSet, chunks []repository.BucketObject) ([]string, []int, error) {
	all := slices.Clone(chunks)
	for _, s := range sets {
		all = append(all, s.objects...)
	}
	counts := map[string]int{}
	for _, o := range all {
		if n, found := counts[o.ID]; found && n != len(o.Parts) {
			return nil, nil, errors.New("inconsistent part counts for a shared object")
		}
		counts[o.ID] = len(o.Parts)
	}
	if len(counts) == 0 {
		return nil, nil, nil
	}
	ids := make([]string, 0, len(counts))
	for id := range counts {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	parts := make([]int, len(ids))
	for i, id := range ids {
		parts[i] = counts[id]
	}
	return ids, parts, nil
}

// objectSetChecks are a sealed point's checks of its object sets: each index's SHA-256 and the totals.
func objectSetChecks(sets []storedSet, checks map[string]string) {
	if len(sets) == 0 {
		return
	}
	var objects, stored int
	var size int64
	for _, s := range sets {
		checks[repository.ObjectSetCheck(s.artifact)] = repository.Digest(s.index)
		objects, stored, size = objects+len(s.objects), stored+s.stored, size+s.bytes
	}
	checks["objects"], checks["stored"], checks["objectBytes"] = fmt.Sprint(objects), fmt.Sprint(stored), fmt.Sprint(size)
}
