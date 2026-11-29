package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
)

// A Restore's materialize step puts one object set of its point back: every version the point's object index names,
// fetched from the objects repository by version, checked against the index and decrypted, under its original key. Its
// destination is a directory of the Restore's run volume, where the key is a relative path, or a bucket of the
// recovery target, written with the target's own credential. It never overwrites: a key that exists already fails it.

// MaterializeInput names the point and the object set to put back, the directory the fetch wrote the point's object
// indexes into, and the destination: Dir (a directory of the run volume, empty and the Job's own) or Target.
type MaterializeInput struct {
	Point    string
	Artifact string
	Indexes  string
	Dir      string
	Target   *BucketSource
}

// Materialized is what a materialize step put back: how many objects and their plaintext bytes.
type Materialized struct {
	Objects int   `json:"objects"`
	Bytes   int64 `json:"bytes"`
}

// maxObjectIndex bounds an object index a materialize step reads: an inventory's limit, with room for each object's
// stored parts.
const maxObjectIndex = 4 * maxInventory

// Materialize puts one object set of a fetched point back into its destination.
func (j *Job) Materialize(ctx context.Context, in MaterializeInput) (Materialized, error) {
	if (in.Dir == "") == (in.Target == nil) || !repository.IsArtifactName(in.Artifact) {
		return Materialized{}, errors.New("a materialize step needs an object set and one destination: a directory or a target bucket")
	}
	index, err := j.objectIndex(ctx, in)
	if err != nil {
		return Materialized{}, err
	}
	var done Materialized
	var put func(context.Context, repository.BucketObject) error
	if in.Target != nil {
		dst := in.Target.client()
		dst.HTTP = j.targetHTTP()
		// a fresh target's object store has no bucket yet: one it made already counts as made
		if err := dst.CreateBucket(ctx, in.Target.Bucket); err != nil {
			return Materialized{}, fmt.Errorf("the target's bucket: %w", err)
		}
		put = func(ctx context.Context, o repository.BucketObject) error {
			if err := j.putObject(ctx, dst, in.Target.Bucket, in.Point, o, true); err != nil {
				return err
			}
			h, err := dst.Head(ctx, in.Target.Bucket, o.Key)
			if err != nil {
				return s3.Keyless(err)
			}
			if n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err != nil || n != o.Size {
				return failure.Classed(failure.VerifyMismatch, errors.New("the target holds it at another size"))
			}
			return nil
		}
	} else {
		// work/<name> is a directory of the run volume that no earlier step made
		if err := os.MkdirAll(in.Dir, 0o750); err != nil {
			return Materialized{}, err
		}
		root, err := os.OpenRoot(in.Dir)
		if err != nil {
			return Materialized{}, err
		}
		defer root.Close()
		put = func(ctx context.Context, o repository.BucketObject) error {
			return pathless(j.writeObject(ctx, root, in.Point, o))
		}
	}
	// the objects move on the Job's workers, each one object at a time, which bounds the parts held in memory
	var mu sync.Mutex
	err = eachObject(ctx, len(index.Objects), j.objectWorkers(), func(ctx context.Context, i int) error {
		o := index.Objects[i]
		// a key may name data: no error names one, only its position in the index
		if err := put(ctx, o); err != nil {
			return fmt.Errorf("object %d of set %s: %w", i, in.Artifact, err)
		}
		mu.Lock()
		done.Objects, done.Bytes = done.Objects+1, done.Bytes+o.Size
		mu.Unlock()
		return nil
	})
	if err != nil {
		return done, err
	}
	j.Log.Info("object set materialized", "dataSet", j.DataSet, "point", in.Point, "artifact", in.Artifact, "objects", done.Objects, "bytes", done.Bytes)
	return done, nil
}

// objectIndex reads the object set's index the fetch wrote and checks it against the point's manifest, which the broker
// hands the fetch account for the point an open Restore asks for.
func (j *Job) objectIndex(ctx context.Context, in MaterializeInput) (repository.BucketIndex, error) {
	var answer broker.ReadAnswer
	if err := j.Broker.call(ctx, "/v1/read", broker.Read{DataSet: j.DataSet, Point: in.Point}, &answer); err != nil {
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
func (j *Job) writeObject(ctx context.Context, root *os.Root, point string, o repository.BucketObject) (err error) {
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
	if err := j.readParts(ctx, point, o, func(_ int, plain []byte) error {
		_, err := f.Write(plain)
		return err
	}); err != nil {
		return err
	}
	return f.Sync()
}

// pathless drops the path of a file system error, which names the object's key, as s3.Keyless does for a request's.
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
