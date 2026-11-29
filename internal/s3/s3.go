// Package s3 is the little of S3 that the backup platform needs, signed with AWS Signature Version 4 and the standard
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
	"encoding/base64"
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

// Credentials are an access key and its secret. String never prints the secret.
type Credentials struct {
	AccessKey string
	SecretKey string
}

// String names the access key only.
func (c Credentials) String() string { return "access key " + c.AccessKey }

// Client talks to one region's object storage with one key.
type Client struct {
	Region string
	Creds  Credentials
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
func New(region string, endpoint func(bucket string) string, creds Credentials) *Client {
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
func sign(creds Credentials, region, method, path string, query, headers map[string]string, payload string, when time.Time) (string, string) {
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

// Grant is a presigned request: its URL and the headers the holder must send exactly as signed.
type Grant struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	Expires time.Time         `json:"expires"`
}

// Presign signs one request on an object for someone who holds no key, valid for expires: headers are those whose values
// it binds (x-amz-checksum-sha256, If-None-Match), which the holder must send.
func (c *Client) Presign(method, bucket, key string, headers map[string]string, expires time.Duration) (Grant, error) {
	return c.presign(method, bucket, key, nil, headers, expires)
}

// presign is Presign with further query parameters of the request itself (versionId), which the signature binds.
func (c *Client) presign(method, bucket, key string, params, headers map[string]string, expires time.Duration) (Grant, error) {
	if expires < time.Second || expires > LongestGrant {
		return Grant{}, fmt.Errorf("a grant lasts 1 s to %s, not %s", LongestGrant, expires)
	}
	u, err := url.Parse(c.ObjectURL(bucket, key))
	if err != nil {
		return Grant{}, err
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
	return Grant{Method: method, URL: full, Headers: sent, Expires: when.Add(expires)}, nil
}

// Error is an answer of object storage that is no success: its status and S3's error code, never a body that might quote
// data.
type Error struct {
	Op     string
	Status int
	Code   string
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: %d %s", e.Op, e.Status, e.Code)
	}
	return fmt.Sprintf("%s: %d", e.Op, e.Status)
}

// Keyless drops what of an error may name an object's key, a key of a Bucket being data: an object storage error's
// operation and a request's URL. Its status and code stay, so a refusal or a precondition still reads as one.
func Keyless(err error) error {
	var e *Error
	if errors.As(err, &e) {
		return &Error{Op: "object storage", Status: e.Status, Code: e.Code}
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

func errorOf(op string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var parsed struct {
		Code string `xml:"Code"`
	}
	_ = xml.Unmarshal(body, &parsed)
	return &Error{Op: op, Status: resp.StatusCode, Code: parsed.Code}
}

// do signs a request with the key in its Authorization header and sends it.
func (c *Client) do(ctx context.Context, method, rawURL string, body []byte, headers map[string]string) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(body)
	payload := hex.EncodeToString(digest[:])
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
	req, err := http.NewRequestWithContext(ctx, method, u.Scheme+"://"+u.Host+Encode(path, true)+queryString(query), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for name, value := range signed {
		if name != "host" {
			req.Header.Set(name, value)
		}
	}
	req.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s/%s/s3/aws4_request, SignedHeaders=%s, Signature=%s",
		algorithm, c.Creds.AccessKey, when.Format(timeFormat)[:8], c.Region, names, signature))
	storedBytes(req)
	return c.HTTP.Do(req)
}

// storedBytes asks for an object's bytes as the store holds them: with Accept-Encoding left to it, Go's transport
// decompresses an object stored with Content-Encoding gzip, so a read no longer matches the object's size and checksum.
// The header is not signed, so it changes no signature.
func storedBytes(req *http.Request) {
	req.Header.Set("Accept-Encoding", "identity")
}

func queryString(query map[string]string) string {
	if len(query) == 0 {
		return ""
	}
	return "?" + canonicalQuery(query)
}

// Put writes an object; headers are sent and signed (x-amz-checksum-sha256, If-None-Match, a lock).
func (c *Client) Put(ctx context.Context, bucket, key string, body []byte, headers map[string]string) error {
	resp, err := c.do(ctx, http.MethodPut, c.ObjectURL(bucket, key), body, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errorOf("put "+key, resp)
	}
	return nil
}

// Delete removes an object; an object that is gone already counts as removed, as S3's DeleteObject answers.
func (c *Client) Delete(ctx context.Context, bucket, key string) error {
	resp, err := c.do(ctx, http.MethodDelete, c.ObjectURL(bucket, key), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return errorOf("delete "+key, resp)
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
		return nil, errorOf("get "+key, resp)
	}
	return ReadLimited(resp.Body, limit)
}

// ReadLimited reads r whole, refusing more than limit bytes.
func ReadLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("the object is larger than %d bytes", limit)
	}
	return data, nil
}

// Head reads an object's metadata: its headers, among them its lock.
func (c *Client) Head(ctx context.Context, bucket, key string) (http.Header, error) {
	resp, err := c.do(ctx, http.MethodHead, c.ObjectURL(bucket, key), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, &Error{Op: "head " + key, Status: resp.StatusCode}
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
		return false, errorOf("list "+bucket, resp)
	}
	body, err := ReadLimited(resp.Body, 1<<20)
	if err != nil {
		return false, err
	}
	var page listResult
	if err := xml.Unmarshal(body, &page); err != nil {
		return false, err
	}
	return len(page.Contents) == 0, nil
}

// Object is one entry of a listing.
type Object struct {
	ETag         string // opaque content validator, when provided by ListObjectsV2
	Key          string
	Size         int64
	LastModified time.Time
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
func (c *Client) List(ctx context.Context, bucket, prefix string) ([]Object, error) {
	var out []Object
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
			err := errorOf("list "+bucket, resp)
			resp.Body.Close()
			return nil, err
		}
		body, err := ReadLimited(resp.Body, 64<<20)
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
			out = append(out, Object{ETag: o.ETag, Key: o.Key, Size: o.Size, LastModified: modified.UTC()})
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
			err := errorOf("list "+bucket, resp)
			resp.Body.Close()
			return nil, err
		}
		body, err := ReadLimited(resp.Body, 64<<20)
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

// Checksum is the base64 SHA-256 of data, as x-amz-checksum-sha256 carries it.
func Checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// Send performs a grant with body: the holder's side of a presigned request, which needs no key.
func Send(ctx context.Context, client *http.Client, g Grant, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, g.Method, g.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for name, value := range g.Headers {
		req.Header.Set(name, value)
	}
	storedBytes(req)
	return client.Do(req)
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
	e := errorOf("create bucket "+bucket, resp)
	var se *Error
	if errors.As(e, &se) && se.Status == http.StatusConflict && se.Code == "BucketAlreadyOwnedByYou" {
		return nil
	}
	return e
}
