package worker

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/parallel"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A Restore's materialize step puts one object set of its point back: every version the point's object index names,
// fetched from the objects repository by version, checked against the index and decrypted, under its original key with
// its metadata. Its destination is a directory of the Restore's run volume, where the key is a relative path, or a
// bucket written with its own credential: a restore test's private target or the store a restore writes into. It
// never overwrites: a key that exists already fails it.
//
// A restore test writes only a sample of the set into its private target (ChooseSample) and reads each sampled object
// back; every other object it reads from the repository, checks and discards, so it checks the whole set without a
// target that holds it.

// MaterializeInput names the point and the object set to put back, the directory the fetch wrote the point's object
// indexes into, and the destination: Dir (a directory of the run volume, empty and the Job's own) or Target.
// Inventory is the capture's inventory of the set in the fetched point, which the index must cover exactly; Sample
// makes the step a restore test's, which writes only its sample into Target; Written is a file the step writes the
// inventory of what it wrote into, for the steps that read the destination back. ExistingEmpty names a Target of an
// existing store (an into's): its bucket must exist already and hold no object, and the step creates none.
type MaterializeInput struct {
	Point     string
	Artifact  string
	Indexes   string
	Dir       string
	Target    *BucketSource
	Inventory string
	Sample    *Sample
	Written   string
	// ExistingEmpty: Target is an existing store's bucket, which must be empty.
	ExistingEmpty bool
	// KeysFrom is a file an earlier restore step wrote, {"keys": [...]}: the step writes exactly these keys of the set
	// (instead of all of them, or a sample) and still checks every object.
	KeysFrom string
	// Verify makes a restore test read back only the stored copies that are due (Rotation); nil reads every one.
	Verify *Rotation
}

// Rotation is a restore test's share of a large set's stored copies: every copy stored after NewAfter (since the
// previous restore test could have read it) or without a record of when it was stored, and of the older ones those
// whose slice (VerifySlice over Slices) is Slot. Successive slots read every older copy once per Slices restore tests.
// Objects the step writes are always read and checked.
type Rotation struct {
	NewAfter time.Time
	Slot     int
	Slices   int
}

// VerifySlice is the slice of a stored copy among slices: its ID's SHA-256, read as a number, modulo slices.
func VerifySlice(id string, slices int) int {
	if slices <= 1 {
		return 0
	}
	sum := sha256.Sum256([]byte(id))
	return int(binary.BigEndian.Uint64(sum[:8]) % uint64(slices))
}

// due says whether the rotation reads a stored copy back.
func (r *Rotation) due(o repository.BucketObject) bool {
	return r == nil || r.Slices <= 1 || o.StoredAt.IsZero() || o.StoredAt.After(r.NewAfter) || VerifySlice(o.ID, r.Slices) == r.Slot
}

// Materialized is what a materialize step did: how many objects and plaintext bytes it read from the repository and
// checked (every object of the set), how many of them it wrote into its destination (all, or a restore test's sample)
// and how long it took.
type Materialized struct {
	Verified      int   `json:"verified"`
	VerifiedBytes int64 `json:"verifiedBytes"`
	Written       int   `json:"written"`
	WrittenBytes  int64 `json:"writtenBytes"`
	Sampled       bool  `json:"sampled,omitempty"`
	// Skipped counts the stored copies a rotating restore test did not read back, since an earlier one did.
	Skipped      int   `json:"skipped,omitempty"`
	Milliseconds int64 `json:"milliseconds"`
}

// maxKeysFrom bounds a keysFrom file: an inventory's limit.
const maxKeysFrom = maxInventory

// ChosenKeys reads a keysFrom file and marks the objects of the index it names. Its errors name no key.
func ChosenKeys(path string, objects []repository.BucketObject) ([]bool, error) {
	wrong := func(err error) error {
		return failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the keys to write (keysFrom): %w", err))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, wrong(pathless(err))
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxKeysFrom+1))
	if err != nil {
		return nil, wrong(pathless(err))
	}
	var file struct {
		Keys []string `json:"keys"`
	}
	if len(raw) > maxKeysFrom {
		return nil, wrong(errors.New("the file is too large"))
	}
	if err := json.Unmarshal(raw, &file); err != nil || file.Keys == nil {
		return nil, wrong(errors.New(`the file is no {"keys": [...]}`))
	}
	position := make(map[string]int, len(objects))
	for i, o := range objects {
		position[o.Key] = i
	}
	write := make([]bool, len(objects))
	for n, k := range file.Keys {
		i, ok := position[k]
		switch {
		case !ok:
			return nil, wrong(fmt.Errorf("key %d is not in the set", n))
		case write[i]:
			return nil, wrong(fmt.Errorf("key %d is listed twice", n))
		}
		write[i] = true
	}
	return write, nil
}

// maxObjectIndex bounds an object index a materialize step reads: an inventory's limit, with room for each object's
// stored parts.
const maxObjectIndex = 4 * maxInventory

// Materialize puts one object set of a fetched point back into its destination.
func (j *Job) Materialize(ctx context.Context, in MaterializeInput) (Materialized, error) {
	if (in.Dir == "") == (in.Target == nil) || !repository.IsArtifactName(in.Artifact) || (in.Sample != nil && in.Target == nil) || (in.Sample != nil && in.KeysFrom != "") {
		return Materialized{}, errors.New("a materialize step needs an object set and one destination: a directory or a target bucket, which a sample needs; it samples or writes the keys it is given, not both")
	}
	began := j.Now()
	index, err := j.objectIndex(ctx, in)
	if err != nil {
		return Materialized{}, err
	}
	if in.Inventory != "" {
		if err := CoversInventory(in.Inventory, index); err != nil {
			return Materialized{}, fmt.Errorf("set %s: %w", in.Artifact, err)
		}
	}
	write := make([]bool, len(index.Objects))
	if in.KeysFrom != "" {
		if write, err = ChosenKeys(in.KeysFrom, index.Objects); err != nil {
			return Materialized{}, err
		}
	} else if in.Sample != nil {
		for _, i := range ChooseSample(index.Objects, *in.Sample) {
			write[i] = true
		}
	} else {
		for i := range write {
			write[i] = true
		}
	}
	// the read grants of the set's objects, a batch at a time in the index's order
	reads := j.newPartGrants(in.Point, index.Objects)
	put, closeDestination, err := j.destination(ctx, in, reads)
	if err != nil {
		return Materialized{}, err
	}
	defer closeDestination()
	done := Materialized{Sampled: in.Sample != nil}
	// the objects move on the Job's workers, each one object at a time, which bounds the parts held in memory
	var mu sync.Mutex
	err = parallel.Each(ctx, len(index.Objects), j.objectWorkers(), func(ctx context.Context, i int) error {
		o := index.Objects[i]
		var err error
		if write[i] {
			err = put(ctx, o)
		} else if !in.Verify.due(o) {
			mu.Lock()
			defer mu.Unlock()
			done.Skipped++
			return nil
		} else {
			err = j.readParts(ctx, reads, o, func(int, []byte) error { return nil })
		}
		// a key may name data: no error names one, only its position in the index
		if err != nil {
			return fmt.Errorf("object %d of set %s: %w", i, in.Artifact, err)
		}
		mu.Lock()
		defer mu.Unlock()
		done.Verified, done.VerifiedBytes = done.Verified+1, done.VerifiedBytes+o.Size
		if write[i] {
			done.Written, done.WrittenBytes = done.Written+1, done.WrittenBytes+o.Size
		}
		return nil
	})
	done.Milliseconds = j.Now().Sub(began).Milliseconds()
	if err != nil {
		return done, err
	}
	if in.Written != "" {
		if err := WriteInventory(in.Written, index.Objects, write); err != nil {
			return done, fmt.Errorf("the inventory of what it wrote: %w", err)
		}
	}
	j.Log.Info("object set materialized", "dataSet", j.DataSet, "point", in.Point, "artifact", in.Artifact, "verified", done.Verified,
		"verifiedBytes", done.VerifiedBytes, "written", done.Written, "writtenBytes", done.WrittenBytes, "sampled", done.Sampled, "skipped", done.Skipped, "milliseconds", done.Milliseconds)
	return done, nil
}

// destination is how the step writes one object into its destination and checks what it wrote: a sample of a restore
// test is read back whole, any other object into a bucket by its size and metadata.
func (j *Job) destination(ctx context.Context, in MaterializeInput, reads *partGrants) (func(context.Context, repository.BucketObject) error, func(), error) {
	if in.Target == nil {
		// work/<name> is a directory of the run volume that no earlier step made
		if err := os.MkdirAll(in.Dir, 0o750); err != nil {
			return nil, nil, err
		}
		root, err := os.OpenRoot(in.Dir)
		if err != nil {
			return nil, nil, err
		}
		return func(ctx context.Context, o repository.BucketObject) error {
			return pathless(j.writeObject(ctx, root, reads, o))
		}, func() { _ = root.Close() }, nil
	}
	dst := in.Target.client()
	dst.HTTP = j.targetHTTP()
	if in.ExistingEmpty {
		// an existing store receives the set only while it holds nothing: the step writes over nothing of anyone's
		empty, err := dst.Empty(ctx, in.Target.Bucket)
		if err != nil {
			return nil, nil, fmt.Errorf("the target's bucket: %w", err)
		}
		if !empty {
			return nil, nil, failure.Classed(failure.InvalidDeclaration, errors.New("the target's bucket is not empty"))
		}
	} else if err := dst.CreateBucket(ctx, in.Target.Bucket); err != nil {
		// a fresh target's object store has no bucket yet: one it made already counts as made
		return nil, nil, fmt.Errorf("the target's bucket: %w", err)
	}
	return func(ctx context.Context, o repository.BucketObject) error {
		if err := j.putObject(ctx, dst, in.Target.Bucket, reads, o, true); err != nil {
			return err
		}
		if in.Sample != nil {
			return readBack(ctx, dst, in.Target.Bucket, o)
		}
		h, err := dst.Head(ctx, in.Target.Bucket, o.Key)
		if err != nil {
			return store.Keyless(err)
		}
		return holds(o, h, -1)
	}, func() {}, nil
}

// readBack reads a written object whole from the target and checks its size, SHA-256 and metadata against the index.
func readBack(ctx context.Context, dst *s3.Client, bucket string, o repository.BucketObject) error {
	body, h, err := dst.OpenVersionHeaders(ctx, bucket, o.Key, "")
	if err != nil {
		return store.Keyless(err)
	}
	defer body.Close()
	whole := sha256.New()
	n, err := io.Copy(whole, body)
	if err != nil {
		return err
	}
	if err := holds(o, h, n); err != nil {
		return err
	}
	if hex.EncodeToString(whole.Sum(nil)) != o.SHA256 {
		return failure.Classed(failure.VerifyMismatch, errors.New("the target holds other bytes"))
	}
	return nil
}

// holds checks a target's answer for an object against the index: its size (read, or its Content-Length when read is
// negative) and every metadata header the index records.
func holds(o repository.BucketObject, h http.Header, read int64) error {
	size := read
	if read < 0 {
		var err error
		if size, err = strconv.ParseInt(h.Get("Content-Length"), 10, 64); err != nil {
			size = -1
		}
	}
	if size != o.Size {
		return failure.Classed(failure.VerifyMismatch, errors.New("the target holds it at another size"))
	}
	got := s3.Metadata(h)
	for name, value := range o.Metadata {
		if got[name] != value {
			// a header's name is no data; its value may be
			return failure.Classed(failure.VerifyMismatch, fmt.Errorf("the target holds it with another %s", name))
		}
	}
	return nil
}

// CoversInventory checks the set's index against the capture's inventory: every inventoried version there, of its
// size and SHA-256, and nothing else. Its error counts what differs and names no key, which may name data.
func CoversInventory(path string, index repository.BucketIndex) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	inventory, err := readInventory(root, filepath.Base(path))
	if err != nil {
		return err
	}
	indexed := make(map[string]repository.BucketObject, len(index.Objects))
	for _, o := range index.Objects {
		indexed[o.Key] = o
	}
	var missing, other int
	for _, want := range inventory {
		o, ok := indexed[want.Key]
		switch {
		case !ok:
			missing++
		case o.SourceVersion != want.VersionID || o.Size != *want.Size || (want.SHA256 != "" && o.SHA256 != want.SHA256):
			other++
		}
		delete(indexed, want.Key)
	}
	if missing > 0 || other > 0 || len(indexed) > 0 {
		return failure.Classed(failure.VerifyMismatch, fmt.Errorf("its index differs from its inventory: %d missing, %d of another version, %d not inventoried", missing, other, len(indexed)))
	}
	return nil
}

// WriteInventory writes the inventory of the objects the step wrote, in the capture's format and sorted by key, to a
// new file.
func WriteInventory(path string, objects []repository.BucketObject, written []bool) error {
	type entry struct {
		Key       string `json:"key"`
		VersionID string `json:"versionId"`
		Size      int64  `json:"size"`
		SHA256    string `json:"sha256"`
	}
	entries := []entry{}
	for i, o := range objects {
		if written[i] {
			entries = append(entries, entry{Key: o.Key, VersionID: o.SourceVersion, Size: o.Size, SHA256: o.SHA256})
		}
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.Key, b.Key) })
	raw, err := json.Marshal(map[string]any{"objects": entries})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return pathless(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return pathless(err)
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// objectIndex reads the object set's index the fetch wrote and checks it against the point's manifest, which the broker
// hands the fetch account for the point an open Restore asks for.
func (j *Job) objectIndex(ctx context.Context, in MaterializeInput) (repository.BucketIndex, error) {
	var answer broker.ReadAnswer
	if err := j.Broker.Post(ctx, "/v1/read", broker.Read{DataSet: j.DataSet, Point: in.Point}, &answer, answerLimit); err != nil {
		return repository.BucketIndex{}, err
	}
	if repository.PointID(answer.PointManifest) != in.Point {
		return repository.BucketIndex{}, errors.New("the broker answered with another point's manifest")
	}
	m, err := repository.ReadManifest(answer.PointManifest)
	if err != nil {
		return repository.BucketIndex{}, err
	}
	want := m.Checks[repository.ObjectSetCheck(in.Artifact)]
	if want == "" {
		return repository.BucketIndex{}, fmt.Errorf("point %s holds no object set %s", in.Point, in.Artifact)
	}
	root, err := os.OpenRoot(in.Indexes)
	if err != nil {
		return repository.BucketIndex{}, err
	}
	defer root.Close()
	f, err := root.Open(repository.ObjectSetEntry(in.Artifact))
	if err != nil {
		return repository.BucketIndex{}, fmt.Errorf("the fetched object index of %s: %w", in.Artifact, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxObjectIndex+1))
	if err != nil {
		return repository.BucketIndex{}, err
	}
	if len(raw) > maxObjectIndex || repository.Digest(raw) != want {
		return repository.BucketIndex{}, failure.Classed(failure.VerifyMismatch, fmt.Errorf("the object index of %s differs from its manifest", in.Artifact))
	}
	var index repository.BucketIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		return repository.BucketIndex{}, fmt.Errorf("the object index of %s: %w", in.Artifact, err)
	}
	return index, nil
}

// SafeObjectPath says whether an object key can be a relative path in a directory: no leading slash, no empty, "." or
// ".." segment and no NUL.
func SafeObjectPath(key string) bool {
	if key == "" || strings.HasPrefix(key, "/") || strings.ContainsRune(key, 0) {
		return false
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// writeObject writes an object as the file of its key below root; os.Root follows no link out of it. A file that
// exists already fails, and a file that failed is removed.
func (j *Job) writeObject(ctx context.Context, root *os.Root, reads *partGrants, o repository.BucketObject) (err error) {
	if !SafeObjectPath(o.Key) {
		return failure.Classed(failure.InvalidDeclaration, errors.New("its key is no relative path"))
	}
	if d := path.Dir(o.Key); d != "." {
		if err := root.MkdirAll(d, 0o750); err != nil {
			return err
		}
	}
	f, err := root.OpenFile(o.Key, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, f.Close())
		if err != nil {
			_ = root.Remove(o.Key)
		}
	}()
	if err := j.readParts(ctx, reads, o, func(_ int, plain []byte) error {
		_, err := f.Write(plain)
		return err
	}); err != nil {
		return err
	}
	return f.Sync()
}

// pathless drops the path of a file system error, which names the object's key, as store.Keyless does for a request's.
func pathless(err error) error {
	var p *os.PathError
	if errors.As(err, &p) {
		return fmt.Errorf("%s: %w", p.Op, p.Err)
	}
	var l *os.LinkError
	if errors.As(err, &l) {
		return fmt.Errorf("%s: %w", l.Op, l.Err)
	}
	return err
}

// targetHTTP is the client of a materialize step's target bucket.
func (j *Job) targetHTTP() *http.Client {
	if j.TargetHTTP != nil {
		return j.TargetHTTP
	}
	return &http.Client{Timeout: 5 * time.Minute}
}
