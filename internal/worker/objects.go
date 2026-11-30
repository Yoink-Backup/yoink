package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"strings"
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

// storeObject stores one version of an object of bucket under a new ID in the objects repository: its parts encrypted,
// each written once.
func (j *Job) storeObject(ctx context.Context, src *s3.Client, bucket string, begin broker.BeginAnswer, recipients []age.Recipient, v store.Version) (repository.BucketObject, error) {
	body, h, err := src.OpenVersionHeaders(ctx, bucket, v.Key, v.VersionID)
	if err != nil {
		return repository.BucketObject{}, err
	}
	defer body.Close()
	id := repository.NewObjectID()
	// each part's lock runs from its own write: the time before the first part's bounds them all
	written := j.Now()
	versions := map[string]string{}
	upload := func(ctx context.Context, name string, data []byte) error {
		var n int
		if _, err := fmt.Sscanf(name, "data/%05d.age", &n); err != nil {
			return fmt.Errorf("part %q", name)
		}
		version, err := j.uploadObjectPart(ctx, begin, repository.ObjectPartName(id, n), data)
		versions[name] = version
		return err
	}
	whole := sha256.New()
	payload, err := repository.Write(ctx, io.TeeReader(body, whole), recipients, upload, begin.PartSize, objectFormat)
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
	return o, nil
}

// uploadObjectPart writes one sealed part of an object under the data set's place in the objects repository, once, and
// returns the version the write made, by which a restore reads it.
func (j *Job) uploadObjectPart(ctx context.Context, begin broker.BeginAnswer, part string, sealed []byte) (string, error) {
	var g store.Grant
	sums := store.SumsOf(sealed)
	req := broker.Upload{DataSet: j.DataSet, Run: begin.Run, Name: part, SHA256: sums.SHA256, MD5: sums.MD5}
	if err := j.Broker.Post(ctx, "/v1/upload", req, &g, answerLimit); err != nil {
		return "", err
	}
	return j.putGranted(ctx, g, part, sealed)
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
