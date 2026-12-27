package s3

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Driver names the S3 driver, as a BackupStore's backend.driver does.
const Driver = "s3"

// MaxObject is the largest object one PutObject carries.
const MaxObject = 5 << 30

// Bucket is one bucket of S3-compatible object storage with Object Lock: the store.Store of the S3 driver.
type Bucket struct {
	Client *Client
	Name   string
}

// Bucket is the store of one bucket with the client's key.
func (c *Client) Bucket(name string) *Bucket { return &Bucket{Client: c, Name: name} }

var (
	_ store.Store  = (*Bucket)(nil)
	_ store.Walker = (*Bucket)(nil)
)

// Capabilities are S3's with Object Lock: both lock modes, presigned requests, If-None-Match: * (signed into a grant),
// x-amz-checksum-sha256 and versions.
func (b *Bucket) Capabilities() store.Capabilities {
	return Capabilities()
}

// Capabilities describes the storage operations supported by this driver.
func Capabilities() store.Capabilities {
	return store.Capabilities{
		Driver: Driver, LockModes: []string{store.Compliance, store.Governance}, Presign: true, ConditionalCreate: true,
		Checksums: []string{store.SHA256}, Versioning: true, MaxObject: MaxObject, LongestGrant: LongestGrant, ReplacesLocked: true,
	}
}

// Put writes an object with its x-amz-checksum-sha256 and, if ifAbsent, If-None-Match: *.
func (b *Bucket) Put(ctx context.Context, key string, body []byte, ifAbsent bool) (string, error) {
	headers := map[string]string{HeaderChecksum: store.Checksum(body)}
	if ifAbsent {
		headers["If-None-Match"] = "*"
	}
	return b.Client.put(ctx, b.Name, key, body, headers)
}

// Get reads an object (a version of it), at most limit bytes, under its listing's ETag unless tag is empty.
func (b *Bucket) Get(ctx context.Context, key, version, tag string, limit int64) ([]byte, error) {
	if version != "" {
		return b.Client.GetVersion(ctx, b.Name, key, version, limit)
	}
	return b.Client.GetIfMatch(ctx, b.Name, key, tag, limit)
}

// OpenChecked streams an object and answers its length and stored SHA-256 (base64), "" when it has none.
func (b *Bucket) OpenChecked(ctx context.Context, key string) (io.ReadCloser, int64, string, error) {
	return b.Client.OpenChecksum(ctx, b.Name, key)
}

// PutStream writes an object of size bytes as it reads body, under its x-amz-checksum-sha256 and, if ifAbsent,
// If-None-Match: *.
func (b *Bucket) PutStream(ctx context.Context, key string, body io.Reader, size int64, checksum string, ifAbsent bool) (string, error) {
	var headers map[string]string
	if ifAbsent {
		headers = map[string]string{"If-None-Match": "*"}
	}
	return b.Client.PutStream(ctx, b.Name, key, body, size, checksum, headers)
}

// GetRange reads length bytes of a version of an object from offset, fewer at its end.
func (b *Bucket) GetRange(ctx context.Context, key, version string, offset, length int64) ([]byte, error) {
	return b.Client.GetRange(ctx, b.Name, key, version, offset, length)
}

// Open streams an object (a version of it).
func (b *Bucket) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	body, _, err := b.Client.OpenVersionHeaders(ctx, b.Name, key, version)
	return body, err
}

// Head reports an object (a version of it) with its lock.
func (b *Bucket) Head(ctx context.Context, key, version string) (store.Info, error) {
	h, err := b.Client.HeadVersion(ctx, b.Name, key, version)
	if err != nil {
		return store.Info{}, err
	}
	return InfoOf(h), nil
}

// InfoOf reads what S3's response headers say of an object.
func InfoOf(h http.Header) store.Info {
	info := store.Info{ETag: h.Get("ETag"), VersionID: h.Get(HeaderVersionID), Lock: store.Lock{Mode: h.Get(HeaderLockMode)}}
	info.Size, _ = strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	info.LastModified, _ = http.ParseTime(h.Get("Last-Modified"))
	info.Lock.Until, _ = time.Parse(time.RFC3339, h.Get(HeaderLockUntil))
	info.Lock.LegalHold = strings.EqualFold(h.Get(HeaderLegalHold), "ON")
	return info
}

// Delete removes an object (its current version: a versioned bucket keeps the earlier ones).
func (b *Bucket) Delete(ctx context.Context, key string) error {
	return b.Client.Delete(ctx, b.Name, key)
}

// List returns every object under prefix.
func (b *Bucket) List(ctx context.Context, prefix string) ([]store.Object, error) {
	return b.Client.List(ctx, b.Name, prefix)
}

// Walk hands out every object under prefix as it pages through the listing.
func (b *Bucket) Walk(ctx context.Context, prefix string, each func(store.Object) error) error {
	return b.Client.Walk(ctx, b.Name, prefix, each)
}

// ListVersions returns every version and delete marker under prefix.
func (b *Bucket) ListVersions(ctx context.Context, prefix string) ([]store.Version, error) {
	return b.Client.ListVersions(ctx, b.Name, prefix)
}

// GrantPut presigns a PUT that binds x-amz-checksum-sha256 and If-None-Match: *, never Content-MD5.
func (b *Bucket) GrantPut(key string, sums store.Sums, expires time.Duration) (store.Grant, error) {
	g, err := b.Client.Presign(http.MethodPut, b.Name, key, map[string]string{HeaderChecksum: sums.SHA256, "If-None-Match": "*"}, expires)
	g.VersionHeader = HeaderVersionID
	return g, err
}

// GrantGet presigns a GET of an object, of its version unless "".
func (b *Bucket) GrantGet(key, version string, expires time.Duration) (store.Grant, error) {
	if version != "" {
		return b.Client.PresignVersion(http.MethodGet, b.Name, key, version, nil, expires)
	}
	return b.Client.Presign(http.MethodGet, b.Name, key, nil, expires)
}
