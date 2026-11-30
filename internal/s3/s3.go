// Package s3 is the little of S3 that the backup platform needs, signed with AWS Signature store.Version 4 and the standard
// library only: objects are put, got, headed and listed with a key in the Authorization header, and a request is presigned
// for someone who holds no key (the broker's grants) with the signature in the query string.
//
// A presigned request binds its method, its path, its query and the values of the headers it names, never the body
// (UNSIGNED-PAYLOAD): the broker names x-amz-checksum-sha256, so the body must match the checksum, and If-None-Match: *,
// so the key must not exist yet (both enforced by the provider). A header the holder adds is not covered, which
// is why the platform checks the lock of every object it stores (internal/reader).
//
// The specifications: https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html and
// https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-query-string-auth.html
package s3

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Header names the platform reads or binds.
const (
	HeaderChecksum    = "x-amz-checksum-sha256"
	HeaderIfNoneMatch = "if-none-match"
	HeaderLockMode    = "x-amz-object-lock-mode"
	HeaderLockUntil   = "x-amz-object-lock-retain-until-date"
	HeaderLegalHold   = "x-amz-object-lock-legal-hold"
	algorithm         = "AWS4-HMAC-SHA256"
	unsigned          = "UNSIGNED-PAYLOAD"
	timeFormat        = "20060102T150405Z"
	// LongestGrant is the longest X-Amz-Expires S3 accepts.
	LongestGrant = 7 * 24 * time.Hour
)

// Client talks to one region's object storage with one key.
type Client struct {
	Region string
	Creds  store.Credentials
	// Endpoint is the base URL of a bucket (Address.Bucket): the program knows no store of its own
	Endpoint func(bucket string) string
	HTTP     *http.Client
	Now      func() time.Time
}

// transport is every client's: the clients share their connections, and each store keeps as many idle ones as requests
// run side by side against it (the age reader's lock reads), where Go's default keeps two and closes the others after
// each request.
var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 64
	return t
}()

// New is a client of the object storage of region whose buckets endpoint addresses.
func New(region string, endpoint func(bucket string) string, creds store.Credentials) *Client {
	return &Client{Region: region, Creds: creds, Endpoint: endpoint, HTTP: &http.Client{Transport: transport, Timeout: 10 * time.Minute}, Now: time.Now}
}

func (c *Client) base(bucket string) string {
	return strings.TrimSuffix(c.Endpoint(bucket), "/")
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

// ObjectURL is the unsigned URL of an object.
func (c *Client) ObjectURL(bucket, key string) string {
	return c.base(bucket) + "/" + Encode(key, true)
}

// Encode is S3's URI encoding: every byte but the unreserved ones (and the slash in a path) as %XX.
func Encode(s string, path bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case 'A' <= ch && ch <= 'Z', 'a' <= ch && ch <= 'z', '0' <= ch && ch <= '9', ch == '-', ch == '_', ch == '.', ch == '~':
			b.WriteByte(ch)
		case ch == '/' && path:
			b.WriteByte(ch)
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func signingKey(secret, day, region string) []byte {
	key := []byte("AWS4" + secret)
	for _, part := range []string{day, region, "s3", "aws4_request"} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	return key
}

func canonicalQuery(query map[string]string) string {
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, Encode(k, false)+"="+Encode(query[k], false))
	}
	return strings.Join(parts, "&")
}

// sign is the signature of a request: path is decoded (it is encoded here, once), query holds every parameter, headers
// are the signed ones by lower-case name (host included), payload is the body's SHA-256 in hex or UNSIGNED-PAYLOAD.
func sign(creds store.Credentials, region, method, path string, query, headers map[string]string, payload string, when time.Time) (string, string) {
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	var canonicalHeaders strings.Builder
	for _, name := range names {
		canonicalHeaders.WriteString(name + ":" + strings.TrimSpace(headers[name]) + "\n")
	}
	signed := strings.Join(names, ";")
	request := strings.Join([]string{method, Encode(path, true), canonicalQuery(query), canonicalHeaders.String(), signed, payload}, "\n")
	stamp := when.UTC().Format(timeFormat)
	scope := stamp[:8] + "/" + region + "/s3/aws4_request"
	digest := sha256.Sum256([]byte(request))
	toSign := strings.Join([]string{algorithm, stamp, scope, hex.EncodeToString(digest[:])}, "\n")
	mac := hmac.New(sha256.New, signingKey(creds.SecretKey, stamp[:8], region))
	mac.Write([]byte(toSign))
	return hex.EncodeToString(mac.Sum(nil)), signed
}

// Presign signs one request on an object for someone who holds no key, valid for expires: headers are those whose values
// it binds (x-amz-checksum-sha256, If-None-Match), which the holder must send.
func (c *Client) Presign(method, bucket, key string, headers map[string]string, expires time.Duration) (store.Grant, error) {
	return c.presign(method, bucket, key, nil, headers, expires)
}

// presign is Presign with further query parameters of the request itself (versionId), which the signature binds.
func (c *Client) presign(method, bucket, key string, params, headers map[string]string, expires time.Duration) (store.Grant, error) {
	if expires < time.Second || expires > LongestGrant {
		return store.Grant{}, fmt.Errorf("a grant lasts 1 s to %s, not %s", LongestGrant, expires)
	}
	u, err := url.Parse(c.ObjectURL(bucket, key))
	if err != nil {
		return store.Grant{}, err
	}
	when := c.now()
	stamp := when.Format(timeFormat)
	signed := map[string]string{"host": u.Host}
	sent := map[string]string{}
	for name, value := range headers {
		signed[strings.ToLower(name)] = value
		sent[strings.ToLower(name)] = value
	}
	names := make([]string, 0, len(signed))
	for name := range signed {
		names = append(names, name)
	}
	sort.Strings(names)
	query := map[string]string{
		"X-Amz-Algorithm":     algorithm,
		"X-Amz-Credential":    c.Creds.AccessKey + "/" + stamp[:8] + "/" + c.Region + "/s3/aws4_request",
		"X-Amz-Date":          stamp,
		"X-Amz-Expires":       strconv.Itoa(int(expires / time.Second)),
		"X-Amz-SignedHeaders": strings.Join(names, ";"),
	}
	for k, v := range params {
		query[k] = v
	}
	path, _ := url.PathUnescape(u.EscapedPath())
	signature, _ := sign(c.Creds, c.Region, method, path, query, signed, unsigned, when)
	query["X-Amz-Signature"] = signature
	// the query in the order the specification's example shows: its parameters by name, the signature last
	order := []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders", "X-Amz-Signature"}
	parts := make([]string, 0, len(order)+len(params))
	extra := make([]string, 0, len(params))
	for k := range params {
		extra = append(extra, k)
	}
	sort.Strings(extra)
	for _, k := range extra {
		parts = append(parts, Encode(k, false)+"="+Encode(params[k], false))
	}
	for _, k := range order {
		parts = append(parts, Encode(k, false)+"="+Encode(query[k], false))
	}
	full := u.Scheme + "://" + u.Host + Encode(path, true) + "?" + strings.Join(parts, "&")
	return store.Grant{Method: method, URL: full, Headers: sent, Expires: when.Add(expires)}, nil
}

// errorOf reads a failed answer to op, the API action on bucket.
func errorOf(action, bucket, op string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var parsed struct {
		Code string `xml:"Code"`
	}
	_ = xml.Unmarshal(body, &parsed)
	return &store.Error{Op: op, Action: action, Bucket: bucket, Status: resp.StatusCode, Code: parsed.Code}
}

// do signs a request with the key in its Authorization header and sends it.
func (c *Client) do(ctx context.Context, method, rawURL string, body []byte, headers map[string]string) (*http.Response, error) {
	digest := sha256.Sum256(body)
	return c.send(ctx, method, rawURL, bytes.NewReader(body), int64(len(body)), hex.EncodeToString(digest[:]), headers)
}

// send signs and sends a request whose body has size bytes; payload is the body's SHA-256 in hex, or UNSIGNED-PAYLOAD
// for a body streamed as it is read, which a checksum header then binds.
func (c *Client) send(ctx context.Context, method, rawURL string, body io.Reader, size int64, payload string, headers map[string]string) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	when := c.now()
	signed := map[string]string{"host": u.Host, "x-amz-content-sha256": payload, "x-amz-date": when.Format(timeFormat)}
	for name, value := range headers {
		signed[strings.ToLower(name)] = value
	}
	query := map[string]string{}
	for k, vs := range u.Query() {
		query[k] = vs[0]
	}
	path, _ := url.PathUnescape(u.EscapedPath())
	signature, names := sign(c.Creds, c.Region, method, path, query, signed, payload, when)
	req, err := http.NewRequestWithContext(ctx, method, u.Scheme+"://"+u.Host+Encode(path, true)+queryString(query), body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	if size == 0 {
		req.Body = http.NoBody
	}
	for name, value := range signed {
		if name != "host" {
			req.Header.Set(name, value)
		}
	}
	req.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s/%s/s3/aws4_request, SignedHeaders=%s, Signature=%s",
		algorithm, c.Creds.AccessKey, when.Format(timeFormat)[:8], c.Region, names, signature))
	store.StoredBytes(req)
	return c.HTTP.Do(req)
}

func queryString(query map[string]string) string {
	if len(query) == 0 {
		return ""
	}
	return "?" + canonicalQuery(query)
}

// Put writes an object; headers are sent and signed (x-amz-checksum-sha256, If-None-Match, a lock).
func (c *Client) Put(ctx context.Context, bucket, key string, body []byte, headers map[string]string) error {
	_, err := c.put(ctx, bucket, key, body, headers)
	return err
}

// put is Put that returns the version it wrote.
func (c *Client) put(ctx context.Context, bucket, key string, body []byte, headers map[string]string) (string, error) {
	resp, err := c.do(ctx, http.MethodPut, c.ObjectURL(bucket, key), body, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", errorOf("PutObject", bucket, "put "+key, resp)
	}
	return resp.Header.Get(HeaderVersionID), nil
}

// PutStream writes an object of size bytes as it reads body, without holding it: the store verifies checksum, the
// SHA-256 (base64) of the body, which the request carries instead of a signed payload hash. It returns the version it
// wrote.
func (c *Client) PutStream(ctx context.Context, bucket, key string, body io.Reader, size int64, checksum string, headers map[string]string) (string, error) {
	h := map[string]string{HeaderChecksum: checksum}
	for k, v := range headers {
		h[k] = v
	}
	resp, err := c.send(ctx, http.MethodPut, c.ObjectURL(bucket, key), io.LimitReader(body, size), size, unsigned, h)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 {
		return "", errorOf("PutObject", bucket, "put "+key, resp)
	}
	return resp.Header.Get(HeaderVersionID), nil
}

// OpenChecksum streams an object and answers its length and the SHA-256 (base64) it was stored with, "" when the
// store keeps none for it or keeps one of its parts only (a composite checksum, -<parts>).
func (c *Client) OpenChecksum(ctx context.Context, bucket, key string) (io.ReadCloser, int64, string, error) {
	resp, err := c.do(ctx, http.MethodGet, c.ObjectURL(bucket, key), nil, map[string]string{"x-amz-checksum-mode": "ENABLED"})
	if err != nil {
		return nil, 0, "", err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, 0, "", errorOf("GetObject", bucket, "get "+key, resp)
	}
	if resp.ContentLength < 0 {
		resp.Body.Close()
		return nil, 0, "", fmt.Errorf("get %s: object storage named no length", key)
	}
	checksum := resp.Header.Get(HeaderChecksum)
	if strings.Contains(checksum, "-") {
		checksum = ""
	}
	return resp.Body, resp.ContentLength, checksum, nil
}

// Delete removes an object; an object that is gone already counts as removed, as S3's DeleteObject answers.
func (c *Client) Delete(ctx context.Context, bucket, key string) error {
	resp, err := c.do(ctx, http.MethodDelete, c.ObjectURL(bucket, key), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return errorOf("DeleteObject", bucket, "delete "+key, resp)
	}
	return nil
}

// Get reads an object whole; limit bounds what is read, so a broken listing cannot exhaust memory.
func (c *Client) Get(ctx context.Context, bucket, key string, limit int64) ([]byte, error) {
	return c.GetIfMatch(ctx, bucket, key, "", limit)
}

// GetIfMatch reads an object under its opaque listing ETag, if supplied.
func (c *Client) GetIfMatch(ctx context.Context, bucket, key, tag string, limit int64) ([]byte, error) {
	var headers map[string]string
	if tag != "" {
		headers = map[string]string{"If-Match": tag}
	}
	resp, err := c.do(ctx, http.MethodGet, c.ObjectURL(bucket, key), nil, headers)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, errorOf("GetObject", bucket, "get "+key, resp)
	}
	return store.ReadLimited(resp.Body, limit)
}

// Head reads an object's metadata: its headers, among them its lock.
func (c *Client) Head(ctx context.Context, bucket, key string) (http.Header, error) {
	resp, err := c.do(ctx, http.MethodHead, c.ObjectURL(bucket, key), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, &store.Error{Op: "head " + key, Action: "HeadObject", Bucket: bucket, Status: resp.StatusCode}
	}
	return resp.Header, nil
}

// Empty says whether a bucket holds no object, from a listing of at most one key.
func (c *Client) Empty(ctx context.Context, bucket string) (bool, error) {
	q := url.Values{"list-type": {"2"}, "max-keys": {"1"}}
	resp, err := c.do(ctx, http.MethodGet, c.base(bucket)+"/?"+q.Encode(), nil, nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return false, errorOf("ListObjectsV2", bucket, "list "+bucket, resp)
	}
	body, err := store.ReadLimited(resp.Body, 1<<20)
	if err != nil {
		return false, err
	}
	var page listResult
	if err := xml.Unmarshal(body, &page); err != nil {
		return false, err
	}
	return len(page.Contents) == 0, nil
}

type listResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	Contents              []struct {
		ETag         string `xml:"ETag"`
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
}

// List returns every object under prefix (ListObjectsV2, all pages).
func (c *Client) List(ctx context.Context, bucket, prefix string) ([]store.Object, error) {
	var out []store.Object
	token := ""
	seen := map[string]bool{}
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := c.do(ctx, http.MethodGet, c.base(bucket)+"/?"+q.Encode(), nil, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode/100 != 2 {
			err := errorOf("ListObjectsV2", bucket, "list "+bucket, resp)
			resp.Body.Close()
			return nil, err
		}
		body, err := store.ReadLimited(resp.Body, 64<<20)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		var page listResult
		if err := xml.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("list %s: no ListBucketResult: %w", bucket, err)
		}
		for _, o := range page.Contents {
			modified, _ := time.Parse(time.RFC3339, o.LastModified)
			out = append(out, store.Object{ETag: o.ETag, MD5: md5Of(o.ETag), Key: o.Key, Size: o.Size, LastModified: modified.UTC()})
		}
		if !page.IsTruncated {
			return out, nil
		}
		if page.NextContinuationToken == "" {
			return nil, fmt.Errorf("list %s: truncated without a continuation token", bucket)
		}
		token = page.NextContinuationToken
		if seen[token] {
			return nil, fmt.Errorf("list %s: repeated continuation token", bucket)
		}
		seen[token] = true
	}
}

type prefixResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	CommonPrefixes        []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

// Prefixes returns the directories directly below prefix (ListObjectsV2 with the delimiter /, all pages), each ending in
// /: what a listing of the objects would group under them, without listing those objects.
func (c *Client) Prefixes(ctx context.Context, bucket, prefix string) ([]string, error) {
	var out []string
	token := ""
	seen := map[string]bool{}
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}, "delimiter": {"/"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := c.do(ctx, http.MethodGet, c.base(bucket)+"/?"+q.Encode(), nil, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode/100 != 2 {
			err := errorOf("ListObjectsV2", bucket, "list "+bucket, resp)
			resp.Body.Close()
			return nil, err
		}
		body, err := store.ReadLimited(resp.Body, 64<<20)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		var page prefixResult
		if err := xml.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("list %s: no ListBucketResult: %w", bucket, err)
		}
		for _, p := range page.CommonPrefixes {
			out = append(out, p.Prefix)
		}
		if !page.IsTruncated {
			return out, nil
		}
		if page.NextContinuationToken == "" {
			return nil, fmt.Errorf("list %s: truncated without a continuation token", bucket)
		}
		token = page.NextContinuationToken
		if seen[token] {
			return nil, fmt.Errorf("list %s: repeated continuation token", bucket)
		}
		seen[token] = true
	}
}

// CreateBucket makes a bucket in the client's region (path-style on an Endpoint); a bucket the key owns already counts
// as made (409 BucketAlreadyOwnedByYou), any other answer fails.
func (c *Client) CreateBucket(ctx context.Context, bucket string) error {
	var body []byte
	if c.Region != "" && c.Region != "us-east-1" {
		body = []byte(`<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>` + c.Region + `</LocationConstraint></CreateBucketConfiguration>`)
	}
	resp, err := c.do(ctx, http.MethodPut, c.base(bucket)+"/", body, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 {
		return nil
	}
	e := errorOf("CreateBucket", bucket, "create bucket "+bucket, resp)
	var se *store.Error
	if errors.As(e, &se) && se.Status == http.StatusConflict && se.Code == "BucketAlreadyOwnedByYou" {
		return nil
	}
	return e
}

// md5Of is an object's MD5 from its ETag: an object of one PUT has its body's MD5 as its ETag, one of a multipart upload
// another value (with a dash), which names no MD5.
func md5Of(etag string) string {
	tag := strings.ToLower(strings.Trim(etag, `"`))
	if len(tag) != 32 || strings.Trim(tag, "0123456789abcdef") != "" {
		return ""
	}
	return tag
}
