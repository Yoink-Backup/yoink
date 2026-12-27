// Package store is the interface between the backup platform and the write-once object storage that holds its
// repositories. A Store is one bucket (or container) of one backend, reached with one key, and a driver per backend
// kind implements it: internal/s3 for S3-compatible object storage with Object Lock, and further drivers for other
// backends. The broker, the copier, the reader and the restore tests use only this interface, so the copies of one plan
// may lie on backends of different kinds, and the copier copies between any two.
//
// The platform asks five things of a backend, which a driver declares in its Capabilities: a retention lock that no key
// can shorten (compliance mode), applied from each object's write by the bucket's default; grants, requests for one
// operation on one object that someone who holds no key can make (the seal's and the fetch's), valid for a short time;
// a create that fails when the object exists, enforced in a grant too; a checksum the backend verifies on upload; and
// versions, by which a restore reads a part.
//
// Errors of a driver are *Error values with an HTTP status: every backend so far answers over HTTP, so 404 is a missing
// object and 412 an object that exists already, whichever backend answered.
package store

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"time"
)

// Lock modes. A compliance lock cannot be shortened or removed by any key until it ends; a governance lock can be by a
// key with a special right. The platform requires compliance.
const (
	Compliance = "COMPLIANCE"
	Governance = "GOVERNANCE"
)

// Checksum algorithms a backend may verify on upload.
const (
	SHA256 = "sha256"
	MD5    = "md5"
)

// Capabilities are what a backend kind offers of the five things the platform asks of it.
type Capabilities struct {
	// Driver names the backend kind, as a BackupStore's backend.driver does.
	Driver string
	// LockModes are the lock modes the backend can apply to every object from its write by the bucket's default.
	LockModes []string
	// Presign says whether the backend serves grants: requests for one operation on one object without a key.
	Presign bool
	// ConditionalCreate says whether a write, a granted one included, can be made to fail when the object exists.
	ConditionalCreate bool
	// Checksums are the algorithms the backend verifies an upload's body against, the strongest first.
	Checksums []string
	// Versioning says whether the backend keeps and reads objects by version.
	Versioning bool
	// MaxObject is the largest object one write may carry, in bytes.
	MaxObject int64
	// LongestGrant is how long a grant may last at most.
	LongestGrant time.Duration
	// ReplacesLocked says whether a write may replace an object whose lock still runs, as a new version locked anew
	// while the earlier version keeps its lock: what the recovery bundle's relock needs.
	ReplacesLocked bool
}

// Locks says whether the backend can lock every object in mode.
func (c Capabilities) Locks(mode string) bool { return slices.Contains(c.LockModes, mode) }

// Missing names what of the platform's requirements the backend lacks for a store locked in mode, nil when none.
func (c Capabilities) Missing(mode string) []string {
	var out []string
	if !c.Locks(mode) {
		out = append(out, "a "+mode+" lock")
	}
	if !c.Presign {
		out = append(out, "grants")
	}
	if !c.ConditionalCreate {
		out = append(out, "conditional creates")
	}
	if len(c.Checksums) == 0 {
		out = append(out, "upload checksums")
	}
	if !c.Versioning {
		out = append(out, "versions")
	}
	return out
}

// Credentials are an identity's key of one site: a key of two parts (an S3 access key and its secret, a Google Cloud
// Storage HMAC key's ID and its secret, an Azure storage account's name and key), or an OAuth client identity (an
// Entra ID service principal with its secret, or a workload identity with its federated token), with which a driver
// asks for short-lived tokens and delegated grants. String never prints a secret.
type Credentials struct {
	AccessKey string
	SecretKey string

	Tenant         string
	Client         string
	ClientSecret   string
	FederatedToken string
}

// Identity says whether the credentials are a client identity.
func (c Credentials) Identity() bool { return c.Client != "" }

// String names the access key or the client only.
func (c Credentials) String() string {
	if c.Identity() {
		return "client " + c.Client + " of tenant " + c.Tenant
	}
	return "access key " + c.AccessKey
}

// Lock is an object's retention lock as its backend reports it.
type Lock struct {
	Mode      string    // Compliance, Governance or "" for none
	Until     time.Time // when it ends; zero for none
	LegalHold bool      // whether a legal hold holds the object besides
}

// Info is what a backend reports of one object (one version of it) without its bytes.
type Info struct {
	Size         int64
	ETag         string
	VersionID    string
	LastModified time.Time
	Lock         Lock
}

// AddBytes totals nonnegative storage counters, capping at the largest representable byte count.
func AddBytes(total, n int64) int64 {
	if n > 0 && total > math.MaxInt64-n {
		return math.MaxInt64
	}
	return total + n
}

// Object is one entry of a listing.
type Object struct {
	ETag         string // opaque content validator, when the listing provides one
	MD5          string // the body's MD5, hex, when the listing provides it (an object of one write)
	Key          string
	Size         int64
	LastModified time.Time
}

// Walker is a store that hands out a listing as it pages through it, so that its reader decides what of it to keep.
type Walker interface {
	// Walk calls each with every object under prefix, in the listing's order, and stops at each's first error.
	Walk(ctx context.Context, prefix string, each func(Object) error) error
}

// Walk walks a store's listing under prefix: page by page where the store is a Walker, over its whole listing else.
func Walk(ctx context.Context, s Store, prefix string, each func(Object) error) error {
	if w, ok := s.(Walker); ok {
		return w.Walk(ctx, prefix, each)
	}
	objects, err := s.List(ctx, prefix)
	if err != nil {
		return err
	}
	for _, o := range objects {
		if err := each(o); err != nil {
			return err
		}
	}
	return nil
}

// Version is one entry of a versioned listing: an object's version or a delete marker.
type Version struct {
	Key          string
	VersionID    string
	Latest       bool
	DeleteMarker bool
	Size         int64
	LastModified time.Time
}

// Sums are an upload's body's checksums, base64, one per algorithm its sender computed; a grant binds the one its
// backend verifies.
type Sums struct {
	SHA256 string `json:"sha256"`
	MD5    string `json:"md5,omitempty"`
}

// SumsOf computes every checksum of data that a backend may verify.
func SumsOf(data []byte) Sums {
	return SumsFor(data, nil)
}

// SumsFor computes the checksums of data that a backend verifying checksums (Capabilities.Checksums) is given: always
// the SHA-256, which the manifests record, and the MD5 only for a backend that verifies it, or for one not named
// (none), since an MD5 of every sealed chunk took about 5 % of a capture's CPU.
func SumsFor(data []byte, checksums []string) Sums {
	sums := Sums{SHA256: Checksum(data)}
	if len(checksums) == 0 || slices.Contains(checksums, MD5) {
		m := md5.Sum(data) // a transport checksum some backends verify, never a digest the platform trusts
		sums.MD5 = base64.StdEncoding.EncodeToString(m[:])
	}
	return sums
}

// Grant is a request for one operation on one object that someone who holds no key can make: its URL and the headers
// the holder must send exactly as granted. VersionHeader names the response header in which the backend names the
// version a granted write made.
type Grant struct {
	Method        string            `json:"method"`
	URL           string            `json:"url"`
	Headers       map[string]string `json:"headers,omitempty"`
	Expires       time.Time         `json:"expires"`
	VersionHeader string            `json:"versionHeader,omitempty"`
}

// CheckedOpener opens current object versions with their stored checksums.
type CheckedOpener interface {
	// OpenChecked streams an object's current version and answers its length (-1 when unspecified) and the SHA-256 (base64) the backend
	// stored it with, "" when it keeps none; the caller closes it.
	OpenChecked(ctx context.Context, key string) (io.ReadCloser, int64, string, error)
}

// Store is one bucket of one backend with one key. Keys are object keys below the bucket; version "" means an object's
// current version.
type Store interface {
	CheckedOpener
	// Capabilities are the backend kind's.
	Capabilities() Capabilities
	// Put writes an object with the checksum its backend verifies; ifAbsent makes it fail with 412 when the object
	// exists. It returns the version it wrote, "" when the backend names none.
	Put(ctx context.Context, key string, body []byte, ifAbsent bool) (string, error)
	// Get reads an object whole, at most limit bytes; tag, unless empty, is a listing's ETag the object must still have.
	Get(ctx context.Context, key, version, tag string, limit int64) ([]byte, error)
	// PutStream writes an object of size bytes as it reads body, without holding it, under checksum (its SHA-256,
	// base64), which the backend verifies; ifAbsent as Put's.
	PutStream(ctx context.Context, key string, body io.Reader, size int64, checksum string, ifAbsent bool) (string, error)
	// GetRange reads length bytes of an object (of its version, unless "") from offset, fewer at its end: a request of
	// its own per range, so a large object is read in requests that each end soon.
	GetRange(ctx context.Context, key, version string, offset, length int64) ([]byte, error)
	// Open streams an object; the caller closes it.
	Open(ctx context.Context, key, version string) (io.ReadCloser, error)
	// Head reports an object without its bytes, its lock included.
	Head(ctx context.Context, key, version string) (Info, error)
	// List returns every object under prefix.
	List(ctx context.Context, prefix string) ([]Object, error)
	// ListVersions returns every version and delete marker under prefix.
	ListVersions(ctx context.Context, prefix string) ([]Version, error)
	// GrantPut grants one create of key with the checksum of sums that the backend verifies, failing when the object
	// exists, for expires.
	GrantPut(key string, sums Sums, expires time.Duration) (Grant, error)
	// GrantGet grants one read of key (of its version, unless "") for expires.
	GrantGet(key, version string, expires time.Duration) (Grant, error)
}

// Remover is a store whose driver can remove an object: a bucket the platform keeps mutable data in, such as the
// archive API's log bucket, never a repository, whose lock refuses it. An object that is gone counts as removed.
type Remover interface {
	Delete(ctx context.Context, key string) error
}

// Error is an answer of object storage that is no success: what was asked (Op, which may name an object's key), the
// API action and the bucket that answered, its status and the backend's error code, never a body that might quote
// data.
type Error struct {
	Op     string
	Action string // the API action, such as ListObjectVersions, GetObject or PutObject
	Bucket string
	Status int
	Code   string
}

func (e *Error) Error() string {
	text := e.Op
	if e.Action != "" {
		text = fmt.Sprintf("%s (%s on bucket %s)", text, e.Action, e.Bucket)
	}
	if e.Code != "" {
		return fmt.Sprintf("%s: %d %s", text, e.Status, e.Code)
	}
	return fmt.Sprintf("%s: %d", text, e.Status)
}

// Keyless drops what of an error may name an object's key, a key of a bucket being data: an object storage error's
// operation and a request's URL. Its API action, bucket, status and code stay, so a refusal or a precondition still
// reads as one and names the bucket and action that refused.
func Keyless(err error) error {
	var e *Error
	if errors.As(err, &e) {
		return &Error{Op: "object storage", Action: e.Action, Bucket: e.Bucket, Status: e.Status, Code: e.Code}
	}
	var u *url.Error
	if errors.As(err, &u) {
		return fmt.Errorf("object storage: %s: %w", u.Op, u.Err)
	}
	return err
}

// StatusOf is the HTTP status of an object storage error, 0 for any other error.
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// BytesText is a size for people, in binary units.
func BytesText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// Create writes body under key only if no object lies there, and answers the version it wrote. A 412 does not prove
// another writer: an HTTP/2 client sends a request again on its own when the connection or stream breaks after the
// store took it (GOAWAY, RST_STREAM), and a create then sees the 412 to its own repeat. So a 412 counts as written when
// key holds exactly body; anything else under key answers the 412, for the caller to treat as a name taken.
func Create(ctx context.Context, c Store, key string, body []byte) (string, error) {
	version, err := c.Put(ctx, key, body, true)
	if StatusOf(err) != http.StatusPreconditionFailed {
		return version, err
	}
	info, headErr := c.Head(ctx, key, "")
	if headErr != nil || info.Size != int64(len(body)) {
		return "", err
	}
	held, getErr := c.Get(ctx, key, "", info.ETag, int64(len(body))+1)
	if getErr != nil || !bytes.Equal(held, body) {
		return "", err
	}
	return info.VersionID, nil
}

// Checksum is the base64 SHA-256 of data, the digest the platform's manifests record.
func Checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// OpenSummed streams an object's current version with its length and its SHA-256 (base64): the one the backend stored
// it with. When its checksum or length is unknown, the first read measures both and the object is reopened. An object
// whose length changed between the two reads fails; one whose bytes changed fails at the store that verifies the
// checksum. The caller closes the reader. The copier streams its copies so.
func OpenSummed(ctx context.Context, src CheckedOpener, key string) (io.ReadCloser, int64, string, error) {
	body, size, checksum, err := src.OpenChecked(ctx, key)
	if err != nil || (size >= 0 && checksum != "") {
		return body, size, checksum, err
	}
	h := sha256.New()
	n, err := io.Copy(h, body)
	body.Close()
	if err != nil {
		return nil, 0, "", err
	}
	if size >= 0 && n != size {
		return nil, 0, "", fmt.Errorf("get %s: read %d of %d bytes", key, n, size)
	}
	computed := base64.StdEncoding.EncodeToString(h.Sum(nil))
	if checksum != "" && checksum != computed {
		return nil, 0, "", fmt.Errorf("get %s: stored checksum differs from the downloaded bytes", key)
	}
	body, again, _, err := src.OpenChecked(ctx, key)
	if err != nil {
		return nil, 0, "", err
	}
	if again >= 0 && again != n {
		body.Close()
		return nil, 0, "", fmt.Errorf("%s changed while it was copied", key)
	}
	return body, n, computed, nil
}

// RangeHeader returns the inclusive HTTP byte range for an object read.
func RangeHeader(key string, offset, length int64) (string, error) {
	if offset < 0 || length < 1 || length-1 > math.MaxInt64-offset {
		return "", fmt.Errorf("get %s: an invalid range", key)
	}
	return fmt.Sprintf("bytes=%d-%d", offset, offset+(length-1)), nil
}

// ReadLimited reads r whole, refusing more than limit bytes.
func ReadLimited(r io.Reader, limit int64) ([]byte, error) {
	if limit < math.MaxInt64 {
		r = io.LimitReader(r, limit+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("the object is larger than %d bytes", limit)
	}
	return data, nil
}

// ReadResponse reads an answer's body of at most limit bytes: one of a known length (Content-Length) into one buffer of
// that length, which a buffer that grew by doubling allocated and cleared about twice, and fails on a body longer or
// shorter than announced; one of unknown length as ReadLimited does, and so one of length 0, which a RoundTripper that
// builds its own answer leaves unset.
func ReadResponse(resp *http.Response, limit int64) ([]byte, error) {
	n := resp.ContentLength
	if n <= 0 {
		return ReadLimited(resp.Body, limit)
	}
	if n > limit {
		return nil, fmt.Errorf("the object is larger than %d bytes", limit)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(resp.Body, data); err != nil {
		return nil, err
	}
	var more [1]byte
	if k, _ := io.ReadFull(resp.Body, more[:]); k > 0 {
		return nil, fmt.Errorf("the object is longer than its announced %d bytes", n)
	}
	return data, nil
}

// Send performs a grant with body: the holder's side of a grant, which needs no key.
func Send(ctx context.Context, client *http.Client, g Grant, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, g.Method, g.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for name, value := range g.Headers {
		req.Header.Set(name, value)
	}
	StoredBytes(req)
	return client.Do(req)
}

// StoredBytes asks for an object's bytes as the store holds them: with Accept-Encoding left to it, Go's transport
// decompresses an object stored with Content-Encoding gzip, so a read no longer matches the object's size and checksum.
// The header is no signed one, so it changes no signature.
func StoredBytes(req *http.Request) {
	req.Header.Set("Accept-Encoding", "identity")
}
