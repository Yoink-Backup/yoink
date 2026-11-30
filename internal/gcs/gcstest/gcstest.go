// Package gcstest is a stand-in of Google Cloud Storage's XML API for the tests, written from its specification: no
// emulator serves what the platform needs of it (V4 signatures, x-goog-if-generation-match, x-goog-hash and Object
// Retention Lock on the XML API), so this stand-in holds the behaviour the driver relies on, as the documentation
// states it. It checks every request's GOOG4-HMAC-SHA256 signature, in its Authorization header or its query, refuses
// an x-goog- header the signature does not cover, keeps every generation of an object with its lock, refuses to replace
// or delete a locked one, and verifies x-goog-hash's MD5.
package gcstest

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/gcs"
)

// Object is one generation of an object.
type Object struct {
	Body       []byte
	Generation int64
	Modified   time.Time
	LockMode   string
	LockUntil  time.Time
	Live       bool
}

// Server is the stand-in, path-style: <URL>/<bucket>/<key>.
type Server struct {
	*httptest.Server
	mu        sync.Mutex
	secrets   map[string]string               // HMAC key ID => secret
	buckets   map[string]map[string][]*Object // bucket => key => generations, oldest first
	uploads   map[string]*upload              // a resumable upload's ID => its upload
	uploadIDs int                             // the last resumable upload's ID
	// ChunkBytes is the largest chunk a resumable upload sent, so a test can bound what its client held at once.
	ChunkBytes int
	next       int64
	Now        func() time.Time
}

// New starts a stand-in with HMAC keys and buckets with object retention enabled.
func New(secrets map[string]string, buckets ...string) *Server {
	s := &Server{secrets: secrets, buckets: map[string]map[string][]*Object{}, uploads: map[string]*upload{}, next: 1700000000000000, Now: time.Now}
	for _, b := range buckets {
		s.buckets[b] = map[string][]*Object{}
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Live is the live generation of an object, nil when it has none.
func (s *Server) Live(bucket, key string) *Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.buckets[bucket][key] {
		if o.Live {
			return o
		}
	}
	return nil
}

func fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte("<Error><Code>" + code + "</Code></Error>"))
}

// authorized checks a request's signature and that it signs every x-goog- header it sends.
func (s *Server) authorized(r *http.Request) bool {
	q := r.URL.Query()
	var credential, signedNames, signature, date string
	presigned := q.Get("X-Goog-Signature") != ""
	if presigned {
		if q.Get("X-Goog-Algorithm") != gcs.Algorithm {
			return false
		}
		credential, signedNames, signature, date = q.Get("X-Goog-Credential"), q.Get("X-Goog-SignedHeaders"), q.Get("X-Goog-Signature"), q.Get("X-Goog-Date")
		q.Del("X-Goog-Signature")
	} else {
		auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), gcs.Algorithm+" ")
		if !ok {
			return false
		}
		for _, part := range strings.Split(auth, ", ") {
			k, v, _ := strings.Cut(part, "=")
			switch k {
			case "Credential":
				credential = v
			case "SignedHeaders":
				signedNames = v
			case "Signature":
				signature = v
			}
		}
		date = r.Header.Get("x-goog-date")
	}
	when, err := time.Parse("20060102T150405Z", date)
	if err != nil {
		return false
	}
	if presigned {
		seconds, err := strconv.Atoi(q.Get("X-Goog-Expires"))
		if err != nil || seconds > int(gcs.LongestGrant/time.Second) || s.Now().After(when.Add(time.Duration(seconds)*time.Second)) {
			return false
		}
	}
	id, scope, _ := strings.Cut(credential, "/")
	secret, ok := s.secrets[id]
	if !ok || scope != gcs.Scope(when) {
		return false
	}
	names := strings.Split(signedNames, ";")
	for name := range r.Header {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-goog-") && !slices.Contains(names, lower) {
			return false
		}
	}
	headers := map[string]string{}
	for _, name := range names {
		if name == "host" {
			headers[name] = r.Host
			continue
		}
		headers[name] = r.Header.Get(name)
	}
	payload := "UNSIGNED-PAYLOAD"
	if !presigned {
		payload = r.Header.Get("x-goog-content-sha256")
	}
	path, _ := url.PathUnescape(r.URL.EscapedPath())
	canonical, _ := gcs.CanonicalRequest(r.Method, path, q, headers, payload)
	return gcs.Signature(secret, when, canonical) == signature
}

// upload is a resumable upload's session: its object, the headers its initiation carried, and what it received.
type upload struct {
	bucket, key string
	headers     http.Header
	body        []byte
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if id := r.URL.Query().Get("upload_id"); id != "" {
		// a resumable upload's session URI is its own grant: no signature
		s.resume(w, r, id)
		return
	}
	if !s.authorized(r) {
		fail(w, http.StatusForbidden, "SignatureDoesNotMatch")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucketName, key, _ := strings.Cut(path, "/")
	bucket, ok := s.buckets[bucketName]
	if !ok {
		fail(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if key == "" && r.Method == http.MethodGet {
		s.list(w, r, bucketName, bucket)
		return
	}
	switch r.Method {
	case http.MethodPost:
		if r.Header.Get("x-goog-resumable") != "start" {
			fail(w, http.StatusBadRequest, "InvalidArgument")
			return
		}
		if m := r.Header.Get("x-goog-if-generation-match"); m == "0" && find(bucket[key], "") != nil {
			fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		s.uploadIDs++
		id := strconv.Itoa(s.uploadIDs)
		s.uploads[id] = &upload{bucket: bucketName, key: key, headers: r.Header.Clone()}
		w.Header().Set("Location", s.URL+"/"+bucketName+"/"+key+"?upload_id="+id)
		w.WriteHeader(http.StatusCreated)
	case http.MethodPut:
		s.put(w, bucket, key, r.Header, readAll(r))
	case http.MethodGet, http.MethodHead:
		o := find(bucket[key], r.URL.Query().Get("generation"))
		if o == nil {
			fail(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		tag := etag(o.Body)
		if m := r.Header.Get("If-Match"); m != "" && m != tag {
			fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		h := w.Header()
		h.Set("ETag", tag)
		h.Set(gcs.HeaderGeneration, strconv.FormatInt(o.Generation, 10))
		h.Set("Last-Modified", o.Modified.Format(http.TimeFormat))
		h.Set("Content-Length", strconv.Itoa(len(o.Body)))
		if o.LockMode != "" {
			h.Set(gcs.HeaderLockMode, o.LockMode)
			h.Set(gcs.HeaderLockUntil, o.LockUntil.Format(time.RFC3339))
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write(o.Body)
		}
	case http.MethodDelete:
		o := find(bucket[key], "")
		if o == nil {
			fail(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		if o.LockMode != "" && s.Now().Before(o.LockUntil) {
			fail(w, http.StatusForbidden, "ObjectUnderActiveRetention")
			return
		}
		o.Live = false
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func find(generations []*Object, generation string) *Object {
	for _, o := range generations {
		if (generation == "" && o.Live) || (generation != "" && strconv.FormatInt(o.Generation, 10) == generation) {
			return o
		}
	}
	return nil
}

func etag(body []byte) string {
	sum := md5.Sum(body)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func readAll(r *http.Request) []byte {
	body := make([]byte, 0, r.ContentLength)
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Body.Read(buf)
		body = append(body, buf[:n]...)
		if err != nil {
			return body
		}
	}
}

// resume takes a chunk of a resumable upload, or its cancellation; the chunk that completes the object writes it as a
// PUT with the initiation's headers would, checking the final request's x-goog-hash.
func (s *Server) resume(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.uploads[id]
	if !ok {
		fail(w, http.StatusNotFound, "NoSuchUpload")
		return
	}
	if r.Method == http.MethodDelete {
		delete(s.uploads, id)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	chunk := readAll(r)
	s.ChunkBytes = max(s.ChunkBytes, len(chunk))
	var first, last, total int64 = 0, -1, -1
	rng := strings.TrimPrefix(r.Header.Get("Content-Range"), "bytes ")
	span, of, _ := strings.Cut(rng, "/")
	if of != "*" {
		total, _ = strconv.ParseInt(of, 10, 64)
	}
	if span != "*" {
		a, b, _ := strings.Cut(span, "-")
		first, _ = strconv.ParseInt(a, 10, 64)
		last, _ = strconv.ParseInt(b, 10, 64)
	}
	if first != int64(len(u.body)) || last-first+1 != int64(len(chunk)) {
		fail(w, http.StatusBadRequest, "InvalidRange")
		return
	}
	u.body = append(u.body, chunk...)
	if total < 0 || int64(len(u.body)) != total {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(u.body)-1))
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}
	delete(s.uploads, id)
	headers := u.headers.Clone()
	headers.Del("x-goog-hash")
	if h := r.Header.Get("x-goog-hash"); h != "" {
		headers.Set("x-goog-hash", h)
	}
	s.put(w, s.buckets[u.bucket], u.key, headers, u.body)
}

func (s *Server) put(w http.ResponseWriter, bucket map[string][]*Object, key string, header http.Header, body []byte) {
	live := find(bucket[key], "")
	if m := header.Get("x-goog-if-generation-match"); m == "0" && live != nil {
		fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
		return
	}
	if live != nil && live.LockMode != "" && s.Now().Before(live.LockUntil) {
		fail(w, http.StatusForbidden, "ObjectUnderActiveRetention")
		return
	}
	for _, part := range strings.Split(header.Get("x-goog-hash"), ",") {
		if want, ok := strings.CutPrefix(strings.TrimSpace(part), "md5="); ok {
			sum := md5.Sum(body)
			if want != base64.StdEncoding.EncodeToString(sum[:]) {
				fail(w, http.StatusBadRequest, "BadDigest")
				return
			}
		}
	}
	o := &Object{Body: body, Generation: s.next, Modified: s.Now().UTC(), Live: true}
	s.next++
	mode, until := header.Get(gcs.HeaderLockMode), header.Get(gcs.HeaderLockUntil)
	if (mode == "") != (until == "") {
		fail(w, http.StatusBadRequest, "InvalidArgument")
		return
	}
	if mode != "" {
		t, err := time.Parse(time.RFC3339, until)
		if err != nil || (mode != "COMPLIANCE" && mode != "GOVERNANCE") {
			fail(w, http.StatusBadRequest, "InvalidArgument")
			return
		}
		o.LockMode, o.LockUntil = mode, t
	}
	if live != nil {
		live.Live = false
	}
	bucket[key] = append(bucket[key], o)
	w.Header().Set(gcs.HeaderGeneration, strconv.FormatInt(o.Generation, 10))
	w.Header().Set("ETag", etag(body))
}

type entry struct {
	Key          string `xml:"Key"`
	Generation   int64  `xml:"Generation,omitempty"`
	IsLatest     bool   `xml:"IsLatest,omitempty"`
	ETag         string `xml:"ETag"`
	Size         int    `xml:"Size"`
	LastModified string `xml:"LastModified"`
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, name string, bucket map[string][]*Object) {
	q := r.URL.Query()
	prefix, delimiter := q.Get("prefix"), q.Get("delimiter")
	_, versions := q["versions"]
	type result struct {
		XMLName        xml.Name `xml:"ListBucketResult"`
		Name           string   `xml:"Name"`
		IsTruncated    bool     `xml:"IsTruncated"`
		Contents       []entry  `xml:"Contents"`
		Versions       []entry  `xml:"Version"`
		CommonPrefixes []struct {
			Prefix string `xml:"Prefix"`
		} `xml:"CommonPrefixes"`
	}
	out := result{Name: name}
	keys := make([]string, 0, len(bucket))
	for k := range bucket {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	seen := map[string]bool{}
	for _, k := range keys {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if delimiter != "" {
			if i := strings.Index(k[len(prefix):], delimiter); i >= 0 {
				p := k[:len(prefix)+i+1]
				if !seen[p] {
					seen[p] = true
					out.CommonPrefixes = append(out.CommonPrefixes, struct {
						Prefix string `xml:"Prefix"`
					}{p})
				}
				continue
			}
		}
		for _, o := range bucket[k] {
			e := entry{Key: k, ETag: etag(o.Body), Size: len(o.Body), LastModified: o.Modified.Format(time.RFC3339)}
			switch {
			case versions:
				e.Generation, e.IsLatest = o.Generation, o.Live
				out.Versions = append(out.Versions, e)
			case o.Live:
				out.Contents = append(out.Contents, e)
			}
		}
	}
	data, _ := xml.Marshal(out)
	_, _ = w.Write(data)
}
