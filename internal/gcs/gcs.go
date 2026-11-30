// Package gcs is the store.Store driver of Google Cloud Storage with Object Retention Lock, through its XML API, on the
// standard library: one bucket, reached with an HMAC key of a service account whose role is limited to that bucket.
//
// Google Cloud Storage keeps a lock per object, set with the write: the driver sends x-goog-object-lock-mode COMPLIANCE
// and x-goog-object-lock-retain-until-date, its write plus the store's days, with every write, and the reader checks
// them on each object as on S3. A compliance lock can be extended but never shortened or removed, by any key; the bucket
// must have object retention enabled, which only its creation can do. A locked bucket retention policy of the same
// period may hold the bucket besides, as a floor that no write can leave out.
//
// Grants are V4 signed URLs (GOOG4-HMAC-SHA256), valid at most seven days. Google Cloud Storage refuses a request that
// sends an x-goog- header its signature does not cover, so a grant binds the conditional create
// (x-goog-if-generation-match: 0), the checksum (x-goog-hash: md5, as the service verifies no SHA-256) and the lock:
// its holder can neither replace an object, nor send another body, nor shorten or leave out the lock.
//
// The specifications: https://cloud.google.com/storage/docs/xml-api/overview,
// https://cloud.google.com/storage/docs/authentication/signatures and https://cloud.google.com/storage/docs/object-lock
package gcs

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Driver names the driver, as a BackupStore's backend.driver does.
const Driver = "gcs"

const (
	// DefaultEndpoint is the XML API's endpoint.
	DefaultEndpoint = "https://storage.googleapis.com"
	// MaxObject is the largest object one PUT writes.
	MaxObject = 5 << 40
	// LongestGrant is the longest a V4 signed URL lasts.
	LongestGrant = 7 * 24 * time.Hour
	// HeaderGeneration names the generation (the version) a write made or a read returned.
	HeaderGeneration = "x-goog-generation"
	// HeaderLockMode and HeaderLockUntil are an object's retention lock.
	HeaderLockMode  = "x-goog-object-lock-mode"
	HeaderLockUntil = "x-goog-object-lock-retain-until-date"
	// Algorithm is the V4 signing algorithm with an HMAC key.
	Algorithm  = "GOOG4-HMAC-SHA256"
	timeFormat = "20060102T150405Z"
	unsigned   = "UNSIGNED-PAYLOAD"
	// region is the location every HMAC-signed request names
	region = "auto"
)

// Config describes one bucket and the HMAC key the driver uses.
type Config struct {
	Endpoint string // the XML API's base URL; empty: DefaultEndpoint
	Bucket   string
	Key      store.Credentials // the HMAC key's ID (AccessKey) and secret (SecretKey)
	Days     int               // the lock each write sets, from the write
	HTTP     *http.Client
	Now      func() time.Time
}

// Bucket is the store of one bucket.
type Bucket struct {
	cfg  Config
	base *url.URL
}

var _ store.Store = (*Bucket)(nil)

// New is the store of a bucket.
func New(cfg Config) (*Bucket, error) {
	if cfg.Endpoint == "" {
		cfg.Endpoint = DefaultEndpoint
	}
	u, err := url.Parse(strings.TrimSuffix(cfg.Endpoint, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return nil, fmt.Errorf("the endpoint %q is no http(s) base URL", cfg.Endpoint)
	}
	if cfg.Bucket == "" {
		return nil, errors.New("no bucket")
	}
	if cfg.Key.Identity() {
		return nil, errors.New("the gcs driver signs with an HMAC key (access_key and secret_key), not a client identity")
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 10 * time.Minute}
	}
	u.Path = ""
	return &Bucket{cfg: cfg, base: u}, nil
}

func (b *Bucket) now() time.Time {
	if b.cfg.Now != nil {
		return b.cfg.Now().UTC()
	}
	return time.Now().UTC()
}

// Capabilities are Google Cloud Storage's with Object Retention Lock: compliance and governance locks, signed URLs,
// x-goog-if-generation-match: 0, MD5 and generations.
func (b *Bucket) Capabilities() store.Capabilities {
	return store.Capabilities{
		Driver: Driver, LockModes: []string{store.Compliance, store.Governance}, Presign: true, ConditionalCreate: true,
		Checksums: []string{store.MD5}, Versioning: true, MaxObject: MaxObject, LongestGrant: LongestGrant,
	}
}

// Encode is the URI encoding of the signatures: every byte but the unreserved ones (and the slash in a path) as %XX.
func Encode(s string, path bool) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case 'A' <= ch && ch <= 'Z', 'a' <= ch && ch <= 'z', '0' <= ch && ch <= '9', ch == '-', ch == '_', ch == '.', ch == '~':
			out.WriteByte(ch)
		case ch == '/' && path:
			out.WriteByte(ch)
		default:
			fmt.Fprintf(&out, "%%%02X", ch)
		}
	}
	return out.String()
}

// CanonicalRequest is a request's canonical form for a V4 signature: its method, path, query, the headers it signs and
// the payload's hash. Headers are by lower-case name; signed names the signed ones, ; separated.
func CanonicalRequest(method, path string, query url.Values, headers map[string]string, payload string) (canonical, signed string) {
	var params []string
	for k, vs := range query {
		for _, v := range vs {
			params = append(params, Encode(k, false)+"="+Encode(v, false))
		}
	}
	slices.Sort(params)
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	var h strings.Builder
	for _, name := range names {
		h.WriteString(name + ":" + strings.TrimSpace(headers[name]) + "\n")
	}
	signed = strings.Join(names, ";")
	return strings.Join([]string{method, Encode(path, true), strings.Join(params, "&"), h.String(), signed, payload}, "\n"), signed
}

// Signature signs a canonical request at when with an HMAC key's secret.
func Signature(secret string, when time.Time, canonical string) string {
	day := when.Format(timeFormat)[:8]
	key := []byte("GOOG4" + secret)
	for _, part := range []string{day, region, "storage", "goog4_request"} {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(part))
		key = m.Sum(nil)
	}
	digest := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{Algorithm, when.Format(timeFormat), Scope(when), hex.EncodeToString(digest[:])}, "\n")
	m := hmac.New(sha256.New, key)
	m.Write([]byte(toSign))
	return hex.EncodeToString(m.Sum(nil))
}

// Scope is a signature's credential scope at when.
func Scope(when time.Time) string {
	return when.Format(timeFormat)[:8] + "/" + region + "/storage/goog4_request"
}

func (b *Bucket) objectPath(key string) string {
	if key == "" {
		return "/" + b.cfg.Bucket
	}
	return "/" + b.cfg.Bucket + "/" + key
}

// errorOf reads the XML API's error code from a failed answer, never its message, which may quote a key.
func errorOf(op string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var parsed struct {
		Code string `xml:"Code"`
	}
	_ = xml.Unmarshal(body, &parsed)
	return &store.Error{Op: op, Status: resp.StatusCode, Code: parsed.Code}
}

// do signs a request with the HMAC key in its Authorization header and sends it.
func (b *Bucket) do(ctx context.Context, method, key string, query url.Values, body []byte, headers map[string]string) (*http.Response, error) {
	if b.cfg.Key.AccessKey == "" {
		return nil, errors.New("the store was opened without a key")
	}
	when := b.now()
	signedHeaders := map[string]string{"host": b.base.Host, "x-goog-date": when.Format(timeFormat), "x-goog-content-sha256": unsigned}
	for k, v := range headers {
		signedHeaders[strings.ToLower(k)] = v
	}
	path := b.objectPath(key)
	canonical, signed := CanonicalRequest(method, path, query, signedHeaders, unsigned)
	sig := Signature(b.cfg.Key.SecretKey, when, canonical)
	u := *b.base
	u.Path, u.RawPath = path, Encode(path, true)
	u.RawQuery = encodeQuery(query)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for k, v := range signedHeaders {
		if k != "host" {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s", Algorithm, b.cfg.Key.AccessKey, Scope(when), signed, sig))
	store.StoredBytes(req)
	return b.cfg.HTTP.Do(req)
}

func encodeQuery(q url.Values) string {
	var params []string
	for k, vs := range q {
		for _, v := range vs {
			params = append(params, Encode(k, false)+"="+Encode(v, false))
		}
	}
	slices.Sort(params)
	return strings.Join(params, "&")
}

// lockHeaders are the lock a write sets: compliance until the write's latest moment plus the store's days, so the lock
// never ends before its write plus the days and outlasts it by at most margin; none for a bucket of no days (a log
// bucket, whose objects the platform removes).
func (b *Bucket) lockHeaders(margin time.Duration) map[string]string {
	if b.cfg.Days <= 0 {
		return map[string]string{}
	}
	return map[string]string{
		HeaderLockMode:  store.Compliance,
		HeaderLockUntil: b.now().Add(margin).AddDate(0, 0, b.cfg.Days).Format(time.RFC3339),
	}
}

func md5Hash(body []byte) string {
	sum := md5.Sum(body) // a transport checksum the service verifies
	return base64.StdEncoding.EncodeToString(sum[:])
}

// Put writes an object with its MD5 and its compliance lock, x-goog-if-generation-match: 0 when ifAbsent.
func (b *Bucket) Put(ctx context.Context, key string, body []byte, ifAbsent bool) (string, error) {
	headers := b.lockHeaders(time.Minute)
	headers["x-goog-hash"] = "md5=" + md5Hash(body)
	if ifAbsent {
		headers["x-goog-if-generation-match"] = "0"
	}
	resp, err := b.do(ctx, http.MethodPut, key, nil, body, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", errorOf("put "+key, resp)
	}
	return resp.Header.Get(HeaderGeneration), nil
}

func generation(version string) url.Values {
	if version == "" {
		return nil
	}
	return url.Values{"generation": {version}}
}

// Delete removes an object's live generation; an object that is gone counts as removed.
func (b *Bucket) Delete(ctx context.Context, key string) error {
	resp, err := b.do(ctx, http.MethodDelete, key, nil, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return errorOf("delete "+key, resp)
	}
	return nil
}

// Get reads an object (a generation of it), at most limit bytes, under its listing's ETag unless tag is empty.
func (b *Bucket) Get(ctx context.Context, key, version, tag string, limit int64) ([]byte, error) {
	var headers map[string]string
	if tag != "" {
		headers = map[string]string{"if-match": tag}
	}
	resp, err := b.do(ctx, http.MethodGet, key, generation(version), nil, headers)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, errorOf("get "+key, resp)
	}
	return store.ReadLimited(resp.Body, limit)
}

// GetRange reads length bytes of an object (a generation of it) from offset, fewer at its end, in a request of its own.
func (b *Bucket) GetRange(ctx context.Context, key, version string, offset, length int64) ([]byte, error) {
	if offset < 0 || length < 1 {
		return nil, fmt.Errorf("get %s: an invalid range", key)
	}
	resp, err := b.do(ctx, http.MethodGet, key, generation(version), nil, map[string]string{"range": fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, errorOf("get "+key, resp)
	}
	return store.ReadLimited(resp.Body, length)
}

// OpenChecked streams an object's live generation with its length; the XML API keeps no SHA-256 of it, so the checksum
// is "".
func (b *Bucket) OpenChecked(ctx context.Context, key string) (io.ReadCloser, int64, string, error) {
	resp, err := b.do(ctx, http.MethodGet, key, nil, nil, nil)
	if err != nil {
		return nil, 0, "", err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, 0, "", errorOf("get "+key, resp)
	}
	return resp.Body, resp.ContentLength, "", nil
}

// chunkSize is how much of a streamed object one request of a resumable upload carries, and so all the driver holds of
// it at once: a multiple of 256 KiB, as the service requires of every chunk but the last.
const chunkSize = 8 << 20

// PutStream writes an object of size bytes as it reads body, without holding it, as a resumable upload: its initiation
// carries the conditional create and the lock, each chunk goes as it is read, and the last one, which completes the
// object, goes only once the whole's SHA-256 is checksum, with the whole's MD5 for the service to verify; an upload
// whose bytes do not match is cancelled, so no object comes of it.
func (b *Bucket) PutStream(ctx context.Context, key string, body io.Reader, size int64, checksum string, ifAbsent bool) (string, error) {
	headers := b.lockHeaders(time.Minute)
	headers["x-goog-resumable"] = "start"
	if ifAbsent {
		headers["x-goog-if-generation-match"] = "0"
	}
	resp, err := b.do(ctx, http.MethodPost, key, nil, nil, headers)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 || resp.Header.Get("Location") == "" {
		return "", &store.Error{Op: "put " + key, Status: resp.StatusCode}
	}
	session := resp.Header.Get("Location")
	cancel := func() {
		req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodDelete, session, nil)
		if err == nil {
			if resp, err := b.cfg.HTTP.Do(req); err == nil {
				resp.Body.Close()
			}
		}
	}
	whole, wholeMD5 := sha256.New(), md5.New()
	current, next := make([]byte, chunkSize), make([]byte, chunkSize)
	n, err := io.ReadFull(body, current)
	var offset int64
	for {
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			cancel()
			return "", err
		}
		chunk := current[:n]
		whole.Write(chunk)
		wholeMD5.Write(chunk)
		// read ahead, so the chunk that completes the object is known before it is sent
		m := 0
		var nextErr error
		if err == nil {
			m, nextErr = io.ReadFull(body, next)
		}
		last := err != nil || m == 0
		if !last {
			if code, err := b.chunk(ctx, session, chunk, offset, -1, ""); err != nil || code != http.StatusPermanentRedirect {
				cancel()
				return "", chunkError(key, code, err)
			}
			offset += int64(len(chunk))
			current, next, n, err = next, current, m, nextErr
			continue
		}
		total := offset + int64(len(chunk))
		if total != size {
			cancel()
			return "", fmt.Errorf("put %s: read %d bytes, not %d", key, total, size)
		}
		if base64.StdEncoding.EncodeToString(whole.Sum(nil)) != checksum {
			cancel()
			return "", &store.Error{Op: "put " + key, Status: http.StatusBadRequest, Code: "BadDigest"}
		}
		resp, err := b.send(ctx, session, chunk, offset, total, "md5="+base64.StdEncoding.EncodeToString(wholeMD5.Sum(nil)))
		if err != nil {
			cancel()
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return "", errorOf("put "+key, resp)
		}
		return resp.Header.Get(HeaderGeneration), nil
	}
}

// chunk sends one chunk that does not complete the upload and answers its status.
func (b *Bucket) chunk(ctx context.Context, session string, data []byte, offset, total int64, hash string) (int, error) {
	resp, err := b.send(ctx, session, data, offset, total, hash)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// send sends a chunk of a resumable upload to its session (which needs no signature: it is the upload's own grant);
// total -1 for a chunk that does not complete it.
func (b *Bucket) send(ctx context.Context, session string, data []byte, offset, total int64, hash string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, session, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(data))
	of := "*"
	if total >= 0 {
		of = strconv.FormatInt(total, 10)
	}
	switch {
	case len(data) == 0:
		req.Header.Set("Content-Range", "bytes */"+of)
	default:
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", offset, offset+int64(len(data))-1, of))
	}
	if hash != "" {
		req.Header.Set("x-goog-hash", hash)
	}
	return b.cfg.HTTP.Do(req)
}

func chunkError(key string, code int, err error) error {
	if err != nil {
		return err
	}
	return &store.Error{Op: "put " + key, Status: code}
}

// Open streams an object (a generation of it).
func (b *Bucket) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	resp, err := b.do(ctx, http.MethodGet, key, generation(version), nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, errorOf("get "+key, resp)
	}
	return resp.Body, nil
}

// Head reports an object (a generation of it) with its lock.
func (b *Bucket) Head(ctx context.Context, key, version string) (store.Info, error) {
	resp, err := b.do(ctx, http.MethodHead, key, generation(version), nil, nil)
	if err != nil {
		return store.Info{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return store.Info{}, &store.Error{Op: "head " + key, Status: resp.StatusCode}
	}
	return InfoOf(resp.Header), nil
}

// InfoOf reads what the XML API's response headers say of an object. The XML API reports no hold, so LegalHold stays
// false: a hold keeps an object longer, never shorter.
func InfoOf(h http.Header) store.Info {
	info := store.Info{ETag: h.Get("ETag"), VersionID: h.Get(HeaderGeneration), Lock: store.Lock{Mode: strings.ToUpper(h.Get(HeaderLockMode))}}
	info.Size, _ = strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	info.LastModified, _ = http.ParseTime(h.Get("Last-Modified"))
	info.Lock.Until, _ = time.Parse(time.RFC3339, h.Get(HeaderLockUntil))
	return info
}

type entry struct {
	Key          string `xml:"Key"`
	Generation   string `xml:"Generation"`
	IsLatest     bool   `xml:"IsLatest"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	LastModified string `xml:"LastModified"`
}

type listResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	NextMarker            string   `xml:"NextMarker"`
	NextGenerationMarker  string   `xml:"NextGenerationMarker"`
	Contents              []entry  `xml:"Contents"`
	Versions              []entry  `xml:"Version"`
	CommonPrefixes        []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

// list pages through a listing of the bucket; next names the next page's query parameters, false when done.
func (b *Bucket) list(ctx context.Context, query url.Values, page func(listResult), next func(listResult, url.Values) bool) error {
	seen := map[string]bool{}
	for {
		resp, err := b.do(ctx, http.MethodGet, "", query, nil, nil)
		if err != nil {
			return err
		}
		if resp.StatusCode/100 != 2 {
			err := errorOf("list "+b.cfg.Bucket, resp)
			resp.Body.Close()
			return err
		}
		body, err := store.ReadLimited(resp.Body, 64<<20)
		resp.Body.Close()
		if err != nil {
			return err
		}
		var r listResult
		if err := xml.Unmarshal(body, &r); err != nil {
			return fmt.Errorf("list %s: no ListBucketResult: %w", b.cfg.Bucket, err)
		}
		page(r)
		if !r.IsTruncated {
			return nil
		}
		if !next(r, query) {
			return fmt.Errorf("list %s: truncated without a marker", b.cfg.Bucket)
		}
		if mark := query.Encode(); seen[mark] {
			return fmt.Errorf("list %s: repeated marker", b.cfg.Bucket)
		} else {
			seen[mark] = true
		}
	}
}

func continuation(r listResult, q url.Values) bool {
	if r.NextContinuationToken == "" {
		return false
	}
	q.Set("continuation-token", r.NextContinuationToken)
	return true
}

func modified(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t.UTC()
}

// List returns every object under prefix.
func (b *Bucket) List(ctx context.Context, prefix string) ([]store.Object, error) {
	var out []store.Object
	err := b.list(ctx, url.Values{"list-type": {"2"}, "prefix": {prefix}}, func(r listResult) {
		for _, o := range r.Contents {
			out = append(out, store.Object{Key: o.Key, ETag: o.ETag, MD5: md5Of(o.ETag), Size: o.Size, LastModified: modified(o.LastModified)})
		}
	}, continuation)
	return out, err
}

// md5Of is an object's MD5 from its ETag, which is its body's MD5 for an object of one write.
func md5Of(etag string) string {
	tag := strings.ToLower(strings.Trim(etag, `"`))
	if len(tag) != 32 || strings.Trim(tag, "0123456789abcdef") != "" {
		return ""
	}
	return tag
}

// Prefixes returns the directories directly below prefix.
func (b *Bucket) Prefixes(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	err := b.list(ctx, url.Values{"list-type": {"2"}, "prefix": {prefix}, "delimiter": {"/"}}, func(r listResult) {
		for _, p := range r.CommonPrefixes {
			out = append(out, p.Prefix)
		}
	}, continuation)
	return out, err
}

// ListVersions returns every generation under prefix; the XML API lists no delete markers, so an object whose live
// generation was deleted has generations none of which is the latest.
func (b *Bucket) ListVersions(ctx context.Context, prefix string) ([]store.Version, error) {
	var out []store.Version
	err := b.list(ctx, url.Values{"versions": {""}, "prefix": {prefix}}, func(r listResult) {
		for _, v := range r.Versions {
			out = append(out, store.Version{Key: v.Key, VersionID: v.Generation, Latest: v.IsLatest, Size: v.Size, LastModified: modified(v.LastModified)})
		}
	}, func(r listResult, q url.Values) bool {
		if r.NextMarker == "" {
			return false
		}
		q.Set("marker", r.NextMarker)
		if r.NextGenerationMarker != "" {
			q.Set("generation-marker", r.NextGenerationMarker)
		}
		return true
	})
	return out, err
}

// grant signs a URL of one request on an object for expires, binding headers, which the holder must send.
func (b *Bucket) grant(method, key string, query url.Values, headers map[string]string, expires time.Duration) (store.Grant, error) {
	if expires < time.Second || expires > LongestGrant {
		return store.Grant{}, fmt.Errorf("a grant lasts 1 s to %s, not %s", LongestGrant, expires)
	}
	if b.cfg.Key.AccessKey == "" {
		return store.Grant{}, errors.New("the store was opened without a key")
	}
	when := b.now()
	signedHeaders := map[string]string{"host": b.base.Host}
	sent := map[string]string{}
	for k, v := range headers {
		signedHeaders[strings.ToLower(k)] = v
		sent[strings.ToLower(k)] = v
	}
	names := make([]string, 0, len(signedHeaders))
	for k := range signedHeaders {
		names = append(names, k)
	}
	slices.Sort(names)
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	q.Set("X-Goog-Algorithm", Algorithm)
	q.Set("X-Goog-Credential", b.cfg.Key.AccessKey+"/"+Scope(when))
	q.Set("X-Goog-Date", when.Format(timeFormat))
	q.Set("X-Goog-Expires", strconv.Itoa(int(expires/time.Second)))
	q.Set("X-Goog-SignedHeaders", strings.Join(names, ";"))
	path := b.objectPath(key)
	canonical, _ := CanonicalRequest(method, path, q, signedHeaders, unsigned)
	q.Set("X-Goog-Signature", Signature(b.cfg.Key.SecretKey, when, canonical))
	u := *b.base
	u.Path, u.RawPath = path, Encode(path, true)
	u.RawQuery = encodeQuery(q)
	return store.Grant{Method: method, URL: u.String(), Headers: sent, Expires: when.Add(expires), VersionHeader: HeaderGeneration}, nil
}

// GrantPut signs a PUT that binds x-goog-if-generation-match: 0, the body's MD5 and the compliance lock.
func (b *Bucket) GrantPut(key string, sums store.Sums, expires time.Duration) (store.Grant, error) {
	if sums.MD5 == "" {
		return store.Grant{}, errors.New("a Google Cloud Storage grant needs the body's MD5")
	}
	headers := b.lockHeaders(expires)
	headers["x-goog-hash"] = "md5=" + sums.MD5
	headers["x-goog-if-generation-match"] = "0"
	return b.grant(http.MethodPut, key, nil, headers, expires)
}

// GrantGet signs a GET of an object, of its generation unless "".
func (b *Bucket) GrantGet(key, version string, expires time.Duration) (store.Grant, error) {
	return b.grant(http.MethodGet, key, generation(version), nil, expires)
}
