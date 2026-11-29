package copier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
)

// A snapshot repository (config.SnapshotRepository) is copied into the copy of its plan that reads from it (Source.Made),
// and copied on from there as every point: each new state, once
// its latest object changed, as one point of the backups' repository whose payload indexes every current file of the
// repository (repository.BucketIndex), each stored once, encrypted, under objects/<id>/ of the data set's place in the
// objects repository. The copier holds no key that decrypts a copy, so it cannot read an earlier point's index; it finds
// a stored copy by its ID instead, which derives from the file's key and version and the day the copy was stored
// (and an attempt number, since a failed attempt's parts cannot be replaced), and reads its parts from a clear
// description beside them (objects/<id>/object.json: the parts' names, sizes and SHA-256 of their ciphertext, the
// plaintext's size and SHA-256 and when the copy was stored). A point reuses a copy only while BucketObject.Reusable
// says it outlives the point, as every run of the objects repository does, and stores the file again otherwise.

// SnapshotKind is the data set kind of a snapshot repository's points.
const SnapshotKind = "snapshot-repository"

// ObjectDescription is the clear description of a stored copy, objects/<id>/object.json.
type ObjectDescription struct {
	Parts    []repository.ObjectPart `json:"parts"`
	Size     int64                   `json:"size"`
	SHA256   string                  `json:"sha256"` // of the plaintext, hex
	StoredAt time.Time               `json:"storedAt"`
}

const (
	descriptionName = "object.json"
	// attempts is how many failed attempts to store one file on one day the copier gets past
	attempts = 8
	// clockMargin is how far the copier's clock may lie from the object storage's: a state written this long before a
	// point's run is copied again by the next run, since that run may have listed the state before it
	clockMargin = 5 * time.Minute
)

// objectID is the ID of a file's copy stored on day, in attempt n: of no meaning to whoever does not know the key and
// version, as every object ID.
func objectID(bucket, key, version string, day time.Time, n int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("snapshot-repository object v1\x00%s\x00%s\x00%s\x00%s\x00%d", bucket, key, version, day.Format("20060102"), n)))
	return hex.EncodeToString(sum[:16])
}

// snapshot is a snapshot repository with the clients of its source and of the copy the copier makes its points in, and
// of that copy's site's objects store.
type snapshot struct {
	*config.SnapshotRepository
	source        *s3.Client
	sourceBucket  string
	points        *s3.Client
	pointsBucket  string
	objects       *s3.Client
	objectsBucket string
}

func (c *Copier) snapshotRepository(ctx context.Context, s config.Source) (Result, error) {
	if c.Recipients == nil {
		return Result{}, errors.New("a snapshot repository needs the broker's recipients")
	}
	source, err := c.Client(s.KeySite, s.Capture.Store)
	if err != nil {
		return Result{}, err
	}
	points, err := c.Client(s.Made.Site.Name, s.Made.Store)
	if err != nil {
		return Result{}, err
	}
	objects, err := c.Client(s.Made.Site.Name, s.Made.Site.Objects)
	if err != nil {
		return Result{}, err
	}
	sr := snapshot{s.Snapshot, source, s.Capture.Store.Bucket, points, s.Made.Store.Bucket, objects, s.Made.Site.Objects.Bucket}
	ds := s.DataSet
	latest := sr.Prefix + sr.Latest
	// the run's time is taken before the source is listed, so a state written after it is newer than the run's point
	now := c.now().UTC()
	run := repository.NewRun(now)
	runStart, _ := repository.RunTime(run)
	versions, err := source.ListVersions(ctx, sr.sourceBucket, sr.Prefix)
	if err != nil {
		return Result{}, fmt.Errorf("list %s: %w", sr.sourceBucket, err)
	}
	current := map[string]s3.Version{}
	for _, v := range versions {
		if v.Latest && !v.DeleteMarker {
			current[v.Key] = v
		}
	}
	pointer, ok := current[latest]
	if !ok {
		return Result{}, fmt.Errorf("%s has no %s", sr.sourceBucket, latest)
	}
	listed, err := sr.points.List(ctx, sr.pointsBucket, ds.Prefix()+"backups/")
	if err != nil {
		return Result{}, fmt.Errorf("list %s: %w", sr.pointsBucket, err)
	}
	// the newest point holds this state when it began after the state was written: by the copier's clock, with a
	// margin for its difference from the object storage's, which dates the latest object
	if backups := repository.Catalog(listed)[ds]; len(backups) > 0 && !backups[len(backups)-1].Time.Add(-clockMargin).Before(pointer.LastModified) {
		return Result{Present: 1}, nil
	}
	// the state is the listing's only if its latest object did not change while it was listed
	again, err := source.ListVersions(ctx, sr.sourceBucket, latest)
	if err != nil {
		return Result{}, fmt.Errorf("list %s: %w", sr.sourceBucket, err)
	}
	if !slices.ContainsFunc(again, func(v s3.Version) bool { return v.Latest && v.Key == latest && v.VersionID == pointer.VersionID }) {
		return Result{Waiting: 1}, nil
	}
	recipients, err := c.Recipients.Recipients(ctx, ds.Namespace)
	if err != nil {
		return Result{}, fmt.Errorf("the recipients of %s: %w", ds, err)
	}
	parsed, err := repository.ParseRecipients(recipients)
	if err != nil || len(recipients) < 2 {
		return Result{}, fmt.Errorf("the broker names no escrow and namespace recipients for %s", ds)
	}
	stored, err := sr.objects.List(ctx, sr.objectsBucket, ds.Prefix()+"objects/")
	if err != nil {
		return Result{}, fmt.Errorf("list %s: %w", sr.objectsBucket, err)
	}
	have := map[string]bool{} // object IDs with any part or description in the second region
	described := map[string]bool{}
	for _, o := range stored {
		rest := strings.TrimPrefix(o.Key, ds.Prefix()+"objects/")
		id, name, _ := strings.Cut(rest, "/")
		have[id] = true
		if name == descriptionName {
			described[id] = true
		}
	}
	keys := make([]string, 0, len(current))
	for k := range current {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	index := repository.BucketIndex{Bucket: sr.sourceBucket}
	var res Result
	for _, k := range keys {
		v := current[k]
		o, reused, err := c.reuse(ctx, ds, sr, v, runStart, described)
		if err == nil && !reused {
			o, err = c.storeFile(ctx, ds, sr, v, runStart, have, parsed)
			res.Copied++
		}
		if err != nil {
			c.Log.Warn("snapshot repository file not copied", "dataSet", ds.String(), "error", err.Error())
			res.Failed++
			return res, fmt.Errorf("%s: %w", ds, err)
		}
		if reused {
			res.Present++
		}
		index.Objects = append(index.Objects, o)
	}
	return res, c.commitPoint(ctx, sr, ds, run, pointer, index, recipients, parsed)
}

// reuse finds a copy of the version stored within the reuse window that the point may reference.
func (c *Copier) reuse(ctx context.Context, ds repository.DataSet, sr snapshot, v s3.Version, run time.Time, described map[string]bool) (repository.BucketObject, bool, error) {
	for back := 0; back < repository.ReuseDays; back++ {
		day := run.Truncate(24*time.Hour).AddDate(0, 0, -back)
		for n := 0; n < attempts; n++ {
			id := objectID(sr.sourceBucket, v.Key, v.VersionID, day, n)
			if !described[id] {
				continue
			}
			data, err := sr.objects.Get(ctx, sr.objectsBucket, ds.Prefix()+"objects/"+id+"/"+descriptionName, 1<<20)
			if err != nil {
				return repository.BucketObject{}, false, fmt.Errorf("read a stored copy's description: %w", err)
			}
			var d ObjectDescription
			if err := json.Unmarshal(data, &d); err != nil {
				return repository.BucketObject{}, false, fmt.Errorf("a stored copy's description: %w", err)
			}
			o := repository.BucketObject{
				Key: v.Key, SourceVersion: v.VersionID, Size: d.Size, SHA256: d.SHA256, LastModified: v.LastModified,
				ID: id, Parts: d.Parts, StoredAt: d.StoredAt,
			}
			if o.Size == v.Size && len(o.Parts) > 0 && o.Reusable(run) {
				return o, true, nil
			}
		}
	}
	return repository.BucketObject{}, false, nil
}

// storeFile stores one version, encrypted in parts, under the first unused ID of its day, its description last.
func (c *Copier) storeFile(ctx context.Context, ds repository.DataSet, sr snapshot, v s3.Version, run time.Time, have map[string]bool, recipients []age.Recipient) (repository.BucketObject, error) {
	id := ""
	for n := 0; n < attempts; n++ {
		if candidate := objectID(sr.sourceBucket, v.Key, v.VersionID, run.Truncate(24*time.Hour), n); !have[candidate] {
			id = candidate
			break
		}
	}
	if id == "" {
		return repository.BucketObject{}, errors.New("every attempt of today is used by a failed one")
	}
	have[id] = true
	// taken before the first part's upload, so no part's lock began earlier
	storedAt := c.now().UTC()
	body, err := sr.source.OpenVersion(ctx, sr.sourceBucket, v.Key, v.VersionID)
	if err != nil {
		return repository.BucketObject{}, fmt.Errorf("read a source version: %w", err)
	}
	defer body.Close()
	put := func(ctx context.Context, name string, data []byte) error {
		return sr.objects.Put(ctx, sr.objectsBucket, ds.Prefix()+name, data, map[string]string{s3.HeaderChecksum: s3.Checksum(data), "If-None-Match": "*"})
	}
	whole := sha256.New()
	var parts []repository.ObjectPart
	var size int64
	buf := make([]byte, repository.PartSize)
	for n := 0; ; n++ {
		read, err := io.ReadFull(body, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return repository.BucketObject{}, fmt.Errorf("read a source version: %w", err)
		}
		if read == 0 && n > 0 {
			break
		}
		whole.Write(buf[:read])
		size += int64(read)
		sealed, err := repository.Seal(buf[:read], recipients)
		if err != nil {
			return repository.BucketObject{}, err
		}
		name := repository.ObjectPartName(id, n)
		if err := put(ctx, name, sealed); err != nil {
			return repository.BucketObject{}, fmt.Errorf("store a part: %w", err)
		}
		parts = append(parts, repository.ObjectPart{Name: name, Size: int64(len(sealed)), SHA256: s3.Checksum(sealed)})
		if read < len(buf) {
			break
		}
	}
	if size != v.Size {
		return repository.BucketObject{}, fmt.Errorf("a version holds %d bytes, its listing %d", size, v.Size)
	}
	o := repository.BucketObject{
		Key: v.Key, SourceVersion: v.VersionID, Size: size, SHA256: hex.EncodeToString(whole.Sum(nil)), LastModified: v.LastModified,
		ID: id, Parts: parts, StoredAt: storedAt,
	}
	description, err := json.Marshal(ObjectDescription{Parts: parts, Size: o.Size, SHA256: o.SHA256, StoredAt: storedAt})
	if err != nil {
		return o, err
	}
	if err := put(ctx, "objects/"+id+"/"+descriptionName, description); err != nil {
		return o, fmt.Errorf("store a copy's description: %w", err)
	}
	return o, nil
}

// commitPoint writes the point: its index, encrypted, and its manifest last, which names every object it references.
func (c *Copier) commitPoint(ctx context.Context, sr snapshot, ds repository.DataSet, run string, pointer s3.Version, index repository.BucketIndex, recipients []string, parsed []age.Recipient) error {
	upload := func(ctx context.Context, name string, body []byte) error {
		key, err := ds.ObjectKey(run, name)
		if err != nil {
			return err
		}
		err = sr.points.Put(ctx, sr.pointsBucket, key, body, map[string]string{s3.HeaderChecksum: s3.Checksum(body), "If-None-Match": "*"})
		if s3.StatusOf(err) == http.StatusPreconditionFailed {
			return fmt.Errorf("run %s is used", run)
		}
		return err
	}
	data, err := json.Marshal(index)
	if err != nil {
		return err
	}
	payload, err := repository.Write(ctx, strings.NewReader(string(data)), parsed, upload, repository.PartSize, repository.BucketIndexFormat)
	if err != nil {
		return err
	}
	m := &repository.Manifest{
		Kind: SnapshotKind, DataSet: ds, Run: run, Tier: sr.Tier, IntervalSeconds: int64(24 * time.Hour / time.Second),
		Started: pointer.LastModified, Finished: c.now().UTC(), Program: c.Program, Recipients: recipients, Payload: payload,
		Engine: map[string]string{"latest": pointer.VersionID},
		Checks: map[string]string{"objects": fmt.Sprint(len(index.Objects))},
	}
	for _, o := range index.Objects {
		m.References = append(m.References, o.ID)
		m.ReferencePartCounts = append(m.ReferencePartCounts, len(o.Parts))
	}
	return repository.Commit(ctx, m, upload)
}
