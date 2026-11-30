package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// putObject writes one object of a run into a bucket, from its parts fetched by version and decrypted; onlyIfMissing
// sends If-None-Match: *. point names the procedure point the object belongs to, empty for a bucket data set's run.
func (j *Job) putObject(ctx context.Context, dst *s3.Client, bucket string, reads *partGrants, o repository.BucketObject, onlyIfMissing bool) error {
	headers := map[string]string{}
	if onlyIfMissing {
		headers["If-None-Match"] = "*"
	}
	if len(o.Parts) <= 1 {
		maps.Copy(headers, o.Metadata)
		var plain []byte
		if err := j.readParts(ctx, reads, o, func(_ int, p []byte) error { plain = p; return nil }); err != nil {
			return err
		}
		headers[s3.HeaderChecksum] = store.Checksum(plain)
		return store.Keyless(dst.Put(ctx, bucket, o.Key, plain, headers))
	}
	upload, err := dst.CreateUpload(ctx, bucket, o.Key, o.Metadata)
	if err != nil {
		return store.Keyless(err)
	}
	abort := func(err error) error {
		_ = dst.AbortUpload(context.WithoutCancel(ctx), bucket, o.Key, upload)
		return store.Keyless(err)
	}
	tags := make([]string, 0, len(o.Parts))
	err = j.readParts(ctx, reads, o, func(i int, plain []byte) error {
		tag, err := dst.UploadPart(ctx, bucket, o.Key, upload, i+1, plain)
		tags = append(tags, tag)
		return err
	})
	if err != nil {
		return abort(err)
	}
	if _, err := dst.CompleteUpload(ctx, bucket, o.Key, upload, tags, headers); err != nil {
		return abort(err)
	}
	return nil
}

// readParts hands each part of an object to each, in order, fetched by version, checked against the index and
// decrypted; it fails, after the last part, when the whole does not have the object's size and SHA-256. A mismatch is a
// VerifyMismatch: the stored object is not what its index says.
func (j *Job) readParts(ctx context.Context, reads *partGrants, o repository.BucketObject, each func(i int, plain []byte) error) error {
	whole, size := sha256.New(), int64(0)
	for i, p := range o.Parts {
		// a grant still valid for a minute, renewed while a large object takes longer than the grants of its batch
		grant, id, err := reads.grant(ctx, o, i)
		if err != nil {
			return err
		}
		sealed, err := j.read(ctx, grant)
		if err != nil {
			return err
		}
		if int64(len(sealed)) != p.Size || store.Checksum(sealed) != p.SHA256 {
			return failure.Classed(failure.VerifyMismatch, errors.New("its stored part is not as indexed"))
		}
		plain, err := repository.Open(sealed, id)
		if err != nil {
			return failure.Classed(failure.VerifyMismatch, err)
		}
		whole.Write(plain)
		size += int64(len(plain))
		if err := each(i, plain); err != nil {
			return err
		}
	}
	if err := matches(o, whole, size); err != nil {
		return failure.Classed(failure.VerifyMismatch, err)
	}
	return nil
}

// BucketSource is the Bucket a job reads, from its contract Secret: the endpoint, region, bucket and its own key.
type BucketSource struct {
	Endpoint, Region, Bucket, AccessKey, SecretKey string
}

// parts reads the payload parts the broker granted, each through its own presigned request.
func (j *Job) parts(answer broker.ReadAnswer) repository.Getter {
	return func(ctx context.Context, name string) ([]byte, error) {
		g, ok := answer.Parts[name]
		if !ok {
			return nil, fmt.Errorf("the broker granted no read of %s", name)
		}
		resp, err := store.Send(ctx, j.HTTP, g, nil)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("object storage answered %d", resp.StatusCode)
		}
		return store.ReadLimited(resp.Body, repository.PartSize+1<<20)
	}
}

func (b BucketSource) client() *s3.Client {
	endpoint := strings.TrimSuffix(b.Endpoint, "/")
	return s3.New(b.Region, func(bucket string) string { return endpoint + "/" + bucket }, store.Credentials{AccessKey: b.AccessKey, SecretKey: b.SecretKey})
}

// objectAttempts is how many derived IDs a seal tries for one version before it names its copy at random: a later
// attempt's ID serves when an earlier one's parts exist without a record or its record does not match.
const objectAttempts = 4

// objectStore stores the versions of a seal's object sets in the objects repository, each under an ID derived from the
// namespace's object key (repository.DerivedObjectID), and reuses a copy an earlier, unsealed attempt completed. Its
// grants and its questions to the broker go a batch at a time, shared by the object workers.
type objectStore struct {
	job        *Job
	begin      broker.BeginAnswer
	recipients []age.Recipient
	runStart   time.Time
	grants     *batcher[broker.UploadObject, store.Grant]
	stored     *batcher[string, broker.StoredObject]

	mu       sync.Mutex
	identity *age.X25519Identity
}

// batchWait is how long an object worker's request waits for the others' to join its batch.
const batchWait = 20 * time.Millisecond

func (j *Job) newObjectStore(begin broker.BeginAnswer, recipients []age.Recipient, runStart time.Time) (*objectStore, error) {
	if len(begin.ObjectKey) == 0 {
		return nil, errors.New("the broker named no object key")
	}
	s := &objectStore{job: j, begin: begin, recipients: recipients, runStart: runStart}
	s.grants = &batcher[broker.UploadObject, store.Grant]{max: broker.MaxUploads, wait: batchWait, flush: s.askGrants}
	s.stored = &batcher[string, broker.StoredObject]{max: broker.MaxUploads, wait: batchWait, flush: s.askStored}
	return s, nil
}

// askGrants asks the broker for one batch of upload grants.
func (s *objectStore) askGrants(ctx context.Context, objects []broker.UploadObject) (map[broker.UploadObject]store.Grant, error) {
	var answer broker.UploadsAnswer
	req := broker.Uploads{DataSet: s.job.DataSet, Run: s.begin.Run, Objects: objects}
	if err := s.job.Broker.Post(ctx, "/v1/uploads", req, &answer, answerLimit); err != nil {
		return nil, err
	}
	out := make(map[broker.UploadObject]store.Grant, len(objects))
	for _, o := range objects {
		g, ok := answer.Grants[o.Name]
		if !ok {
			return nil, errors.New("the broker granted no upload of a stored object's part")
		}
		out[o] = g
	}
	return out, nil
}

// askStored asks the broker what the objects repository holds of one batch of IDs, and keeps the namespace's identity
// that opens their records.
func (s *objectStore) askStored(ctx context.Context, ids []string) (map[string]broker.StoredObject, error) {
	var answer broker.StoredAnswer
	if err := s.job.Broker.Post(ctx, "/v1/stored", broker.Stored{DataSet: s.job.DataSet, Run: s.begin.Run, IDs: ids}, &answer, answerLimit); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, ok := answer.Objects[id]; !ok {
			return nil, errors.New("the broker said nothing of a stored object")
		}
	}
	identity, err := repository.ReadIdentity(answer.Identity)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.identity = identity
	s.mu.Unlock()
	return answer.Objects, nil
}

// put stores one version of bucket, or references the complete copy an earlier attempt stored of it in this epoch,
// and says which. want is the version as the inventory names it: a reused copy must have its size and, where it names
// one, its SHA-256.
func (s *objectStore) put(ctx context.Context, src *s3.Client, bucket string, v store.Version, size int64, sha string) (repository.BucketObject, bool, error) {
	version := repository.ObjectVersion{DataSet: s.job.DataSet, Key: v.Key, VersionID: v.VersionID, LastModified: v.LastModified}
	for attempt := range objectAttempts {
		id := repository.DerivedObjectID(s.begin.ObjectKey, version, s.runStart, attempt)
		held, err := s.stored.do(ctx, id)
		if err != nil {
			return repository.BucketObject{}, false, err
		}
		if held.Record != nil {
			if o, ok := s.complete(held.Record, id, v, size, sha); ok {
				return o, true, nil
			}
			continue
		}
		if held.Used {
			// parts of an attempt that stopped before its record: not proven complete, and their names are taken
			continue
		}
		o, err := s.store(ctx, src, bucket, v, id)
		return o, false, err
	}
	o, err := s.store(ctx, src, bucket, v, repository.NewObjectID())
	return o, false, err
}

// complete opens a stored object's record and says whether it proves a complete copy of v that this run may reference:
// the same ID, version and write, the inventory's size and SHA-256, parts named as its own, and stored recently enough.
func (s *objectStore) complete(record []byte, id string, v store.Version, size int64, sha string) (repository.BucketObject, bool) {
	s.mu.Lock()
	identity := s.identity
	s.mu.Unlock()
	plain, err := repository.Open(record, identity)
	if err != nil {
		return repository.BucketObject{}, false
	}
	var o repository.BucketObject
	if json.Unmarshal(plain, &o) != nil {
		return repository.BucketObject{}, false
	}
	if o.ID != id || o.Key != v.Key || o.SourceVersion != v.VersionID || !o.LastModified.Equal(v.LastModified) ||
		o.Size != size || (sha != "" && o.SHA256 != sha) || len(o.Parts) == 0 || !o.Reusable(s.runStart) {
		return repository.BucketObject{}, false
	}
	for i, p := range o.Parts {
		if p.Name != repository.ObjectPartName(id, i) || p.VersionID == "" {
			return repository.BucketObject{}, false
		}
	}
	return o, true
}

// store stores one version of bucket under id in the objects repository: its parts encrypted, each written once, then
// its record, which proves it complete to a later attempt.
func (s *objectStore) store(ctx context.Context, src *s3.Client, bucket string, v store.Version, id string) (repository.BucketObject, error) {
	body, h, err := src.OpenVersionHeaders(ctx, bucket, v.Key, v.VersionID)
	if err != nil {
		return repository.BucketObject{}, err
	}
	defer body.Close()
	// each part's lock runs from its own write: the time before the first part's bounds them all
	written := s.job.Now()
	versions := map[string]string{}
	upload := func(ctx context.Context, name string, data []byte) error {
		var n int
		if _, err := fmt.Sscanf(name, "data/%05d.age", &n); err != nil {
			return fmt.Errorf("part %q", name)
		}
		version, err := s.upload(ctx, repository.ObjectPartName(id, n), data)
		versions[name] = version
		return err
	}
	whole := sha256.New()
	payload, err := repository.Write(ctx, io.TeeReader(body, whole), s.recipients, upload, s.begin.PartSize, objectFormat)
	if err != nil {
		return repository.BucketObject{}, err
	}
	o := repository.BucketObject{
		Key: v.Key, SourceVersion: v.VersionID, Size: payload.Size, SHA256: hex.EncodeToString(whole.Sum(nil)), LastModified: v.LastModified,
		ID: id, StoredAt: written.UTC().Truncate(time.Second), Metadata: s3.Metadata(h),
	}
	for i, p := range payload.Parts {
		o.Parts = append(o.Parts, repository.ObjectPart{Name: repository.ObjectPartName(id, i), VersionID: versions[p.Name], Size: p.Size, SHA256: p.SHA256})
	}
	record, err := json.Marshal(o)
	if err != nil {
		return repository.BucketObject{}, err
	}
	sealed, err := repository.Seal(record, s.recipients)
	if err != nil {
		return repository.BucketObject{}, err
	}
	if _, err := s.upload(ctx, repository.ObjectRecordName(id), sealed); err != nil {
		return repository.BucketObject{}, err
	}
	return o, nil
}

// upload writes one sealed object of the objects repository, once, with a grant of a batch, and returns the version the
// write made, by which a restore reads it.
func (s *objectStore) upload(ctx context.Context, name string, sealed []byte) (string, error) {
	sums := store.SumsOf(sealed)
	g, err := s.grants.do(ctx, broker.UploadObject{Name: name, SHA256: sums.SHA256, MD5: sums.MD5})
	if err != nil {
		return "", err
	}
	return s.job.putGranted(ctx, g, name, sealed)
}

// putGranted writes one sealed part with its grant and returns the version the write made.
func (j *Job) putGranted(ctx context.Context, g store.Grant, part string, sealed []byte) (string, error) {
	resp, err := store.Send(ctx, j.HTTP, g, sealed)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	version := ""
	if g.VersionHeader != "" {
		version = resp.Header.Get(g.VersionHeader)
	}
	if resp.StatusCode/100 != 2 || version == "" {
		return "", fmt.Errorf("upload %s: object storage answered %d without a version", part, resp.StatusCode)
	}
	return version, nil
}

// objectGrants has the broker grant reads of the objects' parts by version, in batches it takes, and decodes the
// namespace's identity that opens them; nil for no object.
func (j *Job) objectGrants(ctx context.Context, point string, objects []repository.BucketObject) (map[string]store.Grant, *age.X25519Identity, error) {
	var refs []broker.ObjectRef
	for _, o := range objects {
		for _, p := range o.Parts {
			refs = append(refs, broker.ObjectRef{Name: p.Name, VersionID: p.VersionID})
		}
	}
	if len(refs) == 0 {
		return nil, nil, nil
	}
	grants := map[string]store.Grant{}
	var identity string
	for start := 0; start < len(refs); start += broker.MaxObjects {
		var answer broker.ObjectsAnswer
		req := broker.Objects{DataSet: j.DataSet, Point: point, Objects: refs[start:min(start+broker.MaxObjects, len(refs))]}
		if err := j.Broker.Post(ctx, "/v1/objects", req, &answer, answerLimit); err != nil {
			return nil, nil, err
		}
		for k, g := range answer.Grants {
			grants[k] = g
		}
		identity = answer.Identity
	}
	id, err := repository.ReadIdentity(identity)
	if err != nil {
		return nil, nil, err
	}
	return grants, id, nil
}

func (j *Job) read(ctx context.Context, g store.Grant) ([]byte, error) {
	resp, err := store.Send(ctx, j.HTTP, g, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("object storage answered %d", resp.StatusCode)
	}
	return store.ReadLimited(resp.Body, repository.PartSize+1<<20)
}

// matches says whether what was read of an object has its indexed size and SHA-256.
func matches(o repository.BucketObject, whole hash.Hash, size int64) error {
	if size != o.Size || hex.EncodeToString(whole.Sum(nil)) != o.SHA256 {
		return errors.New("it does not match its size and SHA-256")
	}
	return nil
}

const (
	objectFormat = "object"
	sampleSize   = 20
)
