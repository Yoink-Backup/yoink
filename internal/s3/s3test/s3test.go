// Package s3test is a local stand-in of the provider's object storage for the tests: path-style buckets in memory that
// check every request's signature, admit each access key only to the actions its bucket's policy grants, lock every new
// object with the bucket's default COMPLIANCE retention, keep the lock headers an upload sends (as the provider does;
// with LockHeadersNeedRights only from a key its bucket grants the retention or legal-hold action, as the
// provider will once it checks them), refuse a body whose x-amz-checksum-sha256 does not match, and answer 412 to If-None-Match: * on an existing
// key. Every write makes a version (x-amz-version-id), which a read, a head and a retention may name; ?versions lists
// them, and a retention only grows (COMPLIANCE, as the provider takes it). It refuses every delete, as a compliance-locked
// bucket does for its locked objects; Delete puts a delete marker as an app's delete of a versioned key does. A multipart
// upload (?uploads, ?partNumber&uploadId, ?uploadId) makes one version once completed, honouring If-None-Match: *.
package s3test

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Actions a bucket policy grants an access key.
const (
	Put  = "s3:PutObject"
	Get  = "s3:GetObject"
	List = "s3:ListBucket"
	// Retention and LegalHold are what an upload's lock headers need under LockHeadersNeedRights.
	Retention = "s3:PutObjectRetention"
	// GetVersion and ListVersions are what a read of a named version and a versioned listing take, as object storage
	// grants them apart from Get and List.
	GetVersion   = "s3:GetObjectVersion"
	ListVersions = "s3:ListBucketVersions"
	LegalHold    = "s3:PutObjectLegalHold"
	Abort        = "s3:AbortMultipartUpload"
	Delete       = "s3:DeleteObject"
)

// Object is a stored object with its lock.
type Object struct {
	VersionID    string
	Body         []byte
	LastModified time.Time
	LockMode     string
	LockUntil    time.Time
	LegalHold    string
	DeleteMarker bool
	// Metadata is what its upload gave it of its content headers and user metadata (s3.Metadata), which reads return.
	Metadata map[string]string
	// Checksum is the x-amz-checksum-sha256 its upload carried, which a read with x-amz-checksum-mode answers.
	Checksum string
}

// Bucket is one bucket: its region, its default lock and who may do what.
type Bucket struct {
	Region   string
	LockDays int
	Policy   map[string][]string  // access key => actions
	Owner    string               // the key that created it with CreateBucket, if one did
	Objects  map[string]*Object   // the current version of each key
	Versions map[string][]*Object // every version of each key, the oldest first
}

// Server is the stand-in.
type Server struct {
	*httptest.Server
	mu      sync.Mutex
	Buckets map[string]*Bucket
	Secrets map[string]string
	Now     func() time.Time
	// Requests counts the requests per access key ("" for an anonymous one), for tests that a key was never used;
	// Methods counts them per HTTP method.
	Requests map[string]int
	Methods  map[string]int
	// LockHeadersNeedRights refuses an upload's lock headers (403) unless its bucket grants the key Retention, or
	// LegalHold for a legal hold: what the provider does once it checks them.
	LockHeadersNeedRights bool
	// Refuse, when set, answers 403 to the requests it names (method, bucket, key): an object a test makes unreadable.
	Refuse       func(method, bucket, key string) bool
	RefuseStatus int // HTTP status for a refused fixture request, default 403
	// Interrupt, when set, answers the status it returns (0: none) to the request it names instead of the request's
	// own answer: done says whether the request takes effect first, as a write whose answer is lost does.
	Interrupt func(method, bucket, key string) (status int, done bool)
	// Creators are the keys that may create buckets, in CreateRegion, each owning what it creates with every right.
	Creators     map[string]bool
	CreateRegion string
	// NoChecksumMode answers no stored checksum to a read with x-amz-checksum-mode, as a store that keeps none does.
	NoChecksumMode bool
	// StreamedPuts counts the writes whose payload was streamed (UNSIGNED-PAYLOAD) rather than hashed whole;
	// RangedGets the reads of a range.
	StreamedPuts, RangedGets int
	uploads                  map[string]*upload
}

// upload is an open multipart upload: its key and the parts uploaded so far.
type upload struct {
	bucket, key string
	parts       map[int][]byte
	metadata    map[string]string
}

// New starts a stand-in with the given access keys and their secrets.
func New(secrets map[string]string) *Server {
	s := &Server{
		Buckets: map[string]*Bucket{}, Secrets: secrets, Now: time.Now, Requests: map[string]int{}, Methods: map[string]int{},
		uploads: map[string]*upload{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// AddBucket creates a bucket whose objects are locked lockDays (0: no lock) and whose policy grants these actions.
func (s *Server) AddBucket(name, region string, lockDays int, policy map[string][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Buckets[name] = &Bucket{Region: region, LockDays: lockDays, Policy: policy, Objects: map[string]*Object{}, Versions: map[string][]*Object{}}
}

// Endpoint is the client's Endpoint for this stand-in.
func (s *Server) Endpoint(bucket string) string { return s.URL + "/" + bucket }

// Client is a client of a region of this stand-in with a key.
func (s *Server) Client(region, access string) *s3.Client {
	c := s3.New(region, s.Endpoint, store.Credentials{AccessKey: access, SecretKey: s.Secrets[access]})
	c.HTTP = s.Server.Client()
	c.Now = s.Now
	return c
}

// Count counts the requests of one HTTP method so far, safely while requests run.
func (s *Server) Count(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Methods[method]
}

// Object returns a stored object, or nil.
func (s *Server) Object(bucket, key string) *Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.Buckets[bucket]
	if b == nil {
		return nil
	}
	return b.Objects[key]
}

// Keys lists a bucket's keys.
func (s *Server) Keys(bucket string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k, o := range s.Buckets[bucket].Objects {
		if !o.DeleteMarker {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// Store writes an object as its writer would have, without a request, with the bucket's default lock unless lock is given.
func (s *Server) Store(bucket, key string, body []byte, modified time.Time, lock *Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.Buckets[bucket]
	o := &Object{Body: body, LastModified: modified.UTC().Truncate(time.Second)}
	if b.LockDays > 0 {
		o.LockMode, o.LockUntil = "COMPLIANCE", o.LastModified.AddDate(0, 0, b.LockDays)
	}
	if lock != nil {
		o.LockMode, o.LockUntil, o.LegalHold = lock.LockMode, lock.LockUntil, lock.LegalHold
	}
	s.keep(b, key, o)
}

// StoreUnversioned writes an object as it was written before its bucket's versioning was enabled, or while it was
// suspended: as the version "null", which replaces the key's earlier null version in place.
func (s *Server) StoreUnversioned(bucket, key string, body []byte, modified time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.Buckets[bucket]
	o := &Object{Body: body, LastModified: modified.UTC().Truncate(time.Second), VersionID: "null"}
	kept := b.Versions[key][:0]
	for _, v := range b.Versions[key] {
		if v.VersionID != "null" {
			kept = append(kept, v)
		}
	}
	b.Objects[key] = o
	b.Versions[key] = append(kept, o)
}

// Delete puts a delete marker as key's current version, as an app's delete of a versioned key does.
func (s *Server) Delete(bucket, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keep(s.Buckets[bucket], key, &Object{DeleteMarker: true, LastModified: s.Now().UTC().Truncate(time.Second)})
}

// OpenUploads counts the multipart uploads neither completed nor aborted.
func (s *Server) OpenUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

// Version returns one version of an object, or nil.
func (s *Server) Version(bucket, key, versionID string) *Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Buckets[bucket].version(key, versionID)
}

// keep stores o as the new current version of key.
func (s *Server) keep(b *Bucket, key string, o *Object) {
	n := 0
	for _, vs := range b.Versions {
		n += len(vs)
	}
	o.VersionID = fmt.Sprintf("%016d", n+1)
	b.Objects[key] = o
	b.Versions[key] = append(b.Versions[key], o)
}

func (b *Bucket) version(key, versionID string) *Object {
	if versionID == "" {
		return b.Objects[key]
	}
	for _, o := range b.Versions[key] {
		if o.VersionID == versionID {
			return o
		}
	}
	return nil
}

func fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
}

// createBucket answers CreateBucket: a creator's new bucket, 409 BucketAlreadyOwnedByYou for one it owns, 409
// BucketAlreadyExists for another's, 403 for a key that may create none.
func (s *Server) createBucket(w http.ResponseWriter, r *http.Request, name string, b *Bucket) {
	access, _, err := s3.Verify(r, s.CreateRegion, s.Secrets, s.Now())
	s.Requests[access]++
	switch {
	case err != nil || !s.Creators[access]:
		fail(w, http.StatusForbidden, "AccessDenied")
	case b != nil && b.Owner == access:
		fail(w, http.StatusConflict, "BucketAlreadyOwnedByYou")
	case b != nil:
		fail(w, http.StatusConflict, "BucketAlreadyExists")
	default:
		s.Buckets[name] = &Bucket{Region: s.CreateRegion, Owner: access, Policy: map[string][]string{access: {Put, Get, List, Abort, Delete}},
			Objects: map[string]*Object{}, Versions: map[string][]*Object{}}
		w.WriteHeader(http.StatusOK)
	}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Interrupt != nil {
		name, key := s3.PathKey(r.URL)
		if status, done := s.Interrupt(r.Method, name, key); status != 0 {
			if done {
				s.handle(httptest.NewRecorder(), r)
			}
			fail(w, status, http.StatusText(status))
			return
		}
	}
	s.handle(w, r)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.Methods[r.Method]++
	name, key := s3.PathKey(r.URL)
	b := s.Buckets[name]
	if key == "" && r.Method == http.MethodPut && s.Creators != nil {
		s.createBucket(w, r, name, b)
		return
	}
	if b == nil {
		fail(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	access, _, err := s3.Verify(r, b.Region, s.Secrets, s.Now())
	s.Requests[access]++
	if err != nil {
		fail(w, http.StatusForbidden, "AccessDenied")
		return
	}
	action := map[string]string{http.MethodPut: Put, http.MethodPost: Put, http.MethodGet: Get, http.MethodHead: Get, http.MethodDelete: Delete}[r.Method]
	_, create := r.URL.Query()["uploads"]
	uploadID := r.URL.Query().Get("uploadId")
	if r.Method == http.MethodDelete && uploadID != "" {
		action = Abort
	}
	if key == "" && r.Method == http.MethodGet {
		action = List
	}
	_, retention := r.URL.Query()["retention"]
	if retention {
		action = Retention
	}
	if _, listVersions := r.URL.Query()["versions"]; listVersions && action == List {
		action = ListVersions
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && key != "" && r.URL.Query().Get("versionId") != "" {
		action = GetVersion
	}
	if s.Refuse != nil && s.Refuse(r.Method, name, key) {
		status := s.RefuseStatus
		if status == 0 {
			status = http.StatusForbidden
		}
		fail(w, status, http.StatusText(status))
		return
	}
	if !b.grants(access, action) || (r.Method == http.MethodPut && s.LockHeadersNeedRights && !b.lockHeadersAllowed(access, r.Header)) {
		fail(w, http.StatusForbidden, "AccessDenied")
		return
	}
	_, versions := r.URL.Query()["versions"]
	switch {
	case action == ListVersions && versions:
		s.listVersions(w, r, b)
	case action == List:
		s.list(w, r, b)
	case retention:
		// no key of the platform may change a retention, so no program asks for it
		fail(w, http.StatusNotImplemented, "NotImplemented")
	case r.Method == http.MethodPost && create:
		id := fmt.Sprintf("upload-%d", len(s.uploads)+s.Methods[http.MethodPost])
		s.uploads[id] = &upload{bucket: name, key: key, parts: map[int][]byte{}, metadata: s3.Metadata(r.Header)}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
	case uploadID != "":
		s.multipart(w, r, b, name, key, uploadID)
	case r.Method == http.MethodPut:
		s.put(w, r, b, key)
	case r.Method == http.MethodDelete && key != "":
		// a delete marker, as a versioned bucket keeps; an unversioned one forgets the key, which reads the same
		if o := b.Objects[key]; o != nil && !o.DeleteMarker {
			s.keep(b, key, &Object{DeleteMarker: true, LastModified: s.Now().UTC().Truncate(time.Second)})
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		o := b.version(key, r.URL.Query().Get("versionId"))
		if o == nil || o.DeleteMarker {
			fail(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("Last-Modified", o.LastModified.Format(http.TimeFormat))
		if o.LockMode != "" {
			w.Header().Set(s3.HeaderLockMode, o.LockMode)
			w.Header().Set(s3.HeaderLockUntil, o.LockUntil.Format(time.RFC3339))
		}
		if o.LegalHold != "" {
			w.Header().Set(s3.HeaderLegalHold, o.LegalHold)
		}
		if tag := r.Header.Get("If-Match"); tag != "" && tag != etag(o.Body) {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		for name, value := range o.Metadata {
			w.Header().Set(name, value)
		}
		w.Header().Set(s3.HeaderVersionID, o.VersionID)
		if r.Header.Get("x-amz-checksum-mode") == "ENABLED" && o.Checksum != "" && !s.NoChecksumMode {
			w.Header().Set(s3.HeaderChecksum, o.Checksum)
		}
		body := o.Body
		if rng := r.Header.Get("Range"); rng != "" && r.Method == http.MethodGet {
			var from, to int
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &from, &to); err != nil || from > to || from >= len(body) {
				fail(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
				return
			}
			s.RangedGets++
			body = body[from:min(to+1, len(body))]
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	default:
		fail(w, http.StatusForbidden, "AccessDenied")
	}
}

func (b *Bucket) grants(access, action string) bool {
	for _, a := range b.Policy[access] {
		if a == action {
			return true
		}
	}
	return false
}

func (b *Bucket) lockHeadersAllowed(access string, h http.Header) bool {
	if (h.Get(s3.HeaderLockMode) != "" || h.Get(s3.HeaderLockUntil) != "") && !b.grants(access, Retention) {
		return false
	}
	return h.Get(s3.HeaderLegalHold) == "" || b.grants(access, LegalHold)
}

// exists says whether key has a current version that is no delete marker.
func (b *Bucket) exists(key string) bool {
	return b.Objects[key] != nil && !b.Objects[key].DeleteMarker
}

// checksumMatches says whether a body matches the x-amz-checksum-sha256 its request names, if it names one.
func checksumMatches(r *http.Request, body []byte) bool {
	want := r.Header.Get(s3.HeaderChecksum)
	sum := sha256.Sum256(body)
	return want == "" || base64.StdEncoding.EncodeToString(sum[:]) == want
}

// multipart uploads a part of an open upload (PUT), completes it into one version (POST) or aborts it (DELETE).
func (s *Server) multipart(w http.ResponseWriter, r *http.Request, b *Bucket, bucket, key, id string) {
	u := s.uploads[id]
	if u == nil || u.bucket != bucket || u.key != key {
		fail(w, http.StatusNotFound, "NoSuchUpload")
		return
	}
	body, _ := io.ReadAll(r.Body)
	switch r.Method {
	case http.MethodPut:
		var n int
		if _, err := fmt.Sscan(r.URL.Query().Get("partNumber"), &n); err != nil || n < 1 {
			fail(w, http.StatusBadRequest, "InvalidArgument")
			return
		}
		if !checksumMatches(r, body) {
			fail(w, http.StatusBadRequest, "BadDigest")
			return
		}
		u.parts[n] = body
		w.Header().Set("ETag", fmt.Sprintf("%q", fmt.Sprintf("part-%d-%d", n, len(body))))
	case http.MethodPost:
		var done struct {
			Parts []struct {
				PartNumber int    `xml:"PartNumber"`
				ETag       string `xml:"ETag"`
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(body, &done); err != nil || len(done.Parts) == 0 {
			fail(w, http.StatusBadRequest, "MalformedXML")
			return
		}
		if r.Header.Get("If-None-Match") == "*" && b.exists(key) {
			fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		var whole []byte
		for i, p := range done.Parts {
			data, ok := u.parts[p.PartNumber]
			if !ok || p.PartNumber != i+1 || p.ETag != fmt.Sprintf("%q", fmt.Sprintf("part-%d-%d", p.PartNumber, len(data))) {
				fail(w, http.StatusBadRequest, "InvalidPart")
				return
			}
			whole = append(whole, data...)
		}
		delete(s.uploads, id)
		o := s.stored(b, whole)
		o.Metadata = u.metadata
		s.keep(b, key, o)
		w.Header().Set(s3.HeaderVersionID, o.VersionID)
		fmt.Fprint(w, "<CompleteMultipartUploadResult></CompleteMultipartUploadResult>")
	case http.MethodDelete:
		delete(s.uploads, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

// stored is a new object of body, locked by its bucket's default.
func (s *Server) stored(b *Bucket, body []byte) *Object {
	o := &Object{Body: body, LastModified: s.Now().UTC().Truncate(time.Second)}
	if b.LockDays > 0 {
		o.LockMode, o.LockUntil = "COMPLIANCE", o.LastModified.AddDate(0, 0, b.LockDays)
	}
	return o
}

func (s *Server) put(w http.ResponseWriter, r *http.Request, b *Bucket, key string) {
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("x-amz-content-sha256") == "UNSIGNED-PAYLOAD" {
		s.StreamedPuts++
	}
	if r.Header.Get("If-None-Match") == "*" && b.exists(key) {
		fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
		return
	}
	if !checksumMatches(r, body) {
		fail(w, http.StatusBadRequest, "BadDigest")
		return
	}
	o := s.stored(b, body)
	o.Metadata = s3.Metadata(r.Header)
	o.Checksum = r.Header.Get(s3.HeaderChecksum)
	// the provider takes the lock headers of an upload as they come, signed or not
	if mode := r.Header.Get(s3.HeaderLockMode); mode != "" {
		o.LockMode = mode
	}
	if until := r.Header.Get(s3.HeaderLockUntil); until != "" {
		if t, err := time.Parse(time.RFC3339, until); err == nil {
			o.LockUntil = t.UTC()
		}
	}
	if hold := r.Header.Get(s3.HeaderLegalHold); hold != "" {
		o.LegalHold = hold
	}
	s.keep(b, key, o)
	w.Header().Set(s3.HeaderVersionID, o.VersionID)
	w.WriteHeader(http.StatusOK)
}

// listVersions answers ListObjectVersions in pages of two versions.
func (s *Server) listVersions(w http.ResponseWriter, r *http.Request, b *Bucket) {
	prefix := r.URL.Query().Get("prefix")
	type entry struct {
		key string
		o   *Object
	}
	var all []entry
	keys := make([]string, 0, len(b.Versions))
	for k := range b.Versions {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		vs := b.Versions[k]
		for i := len(vs) - 1; i >= 0; i-- { // the newest first, as object storage lists them
			all = append(all, entry{k, vs[i]})
		}
	}
	start := 0
	if marker := r.URL.Query().Get("version-id-marker"); marker != "" {
		for i, e := range all {
			if e.key == r.URL.Query().Get("key-marker") && e.o.VersionID == marker {
				start = i + 1
			}
		}
	}
	end := min(start+2, len(all))
	type version struct {
		Key          string `xml:"Key"`
		VersionID    string `xml:"VersionId"`
		IsLatest     bool   `xml:"IsLatest"`
		Size         int    `xml:"Size"`
		LastModified string `xml:"LastModified"`
	}
	result := struct {
		XMLName             xml.Name  `xml:"ListVersionsResult"`
		IsTruncated         bool      `xml:"IsTruncated"`
		NextKeyMarker       string    `xml:"NextKeyMarker,omitempty"`
		NextVersionIDMarker string    `xml:"NextVersionIdMarker,omitempty"`
		Versions            []version `xml:"Version"`
		DeleteMarkers       []version `xml:"DeleteMarker"`
	}{IsTruncated: end < len(all)}
	if result.IsTruncated {
		result.NextKeyMarker, result.NextVersionIDMarker = all[end-1].key, all[end-1].o.VersionID
	}
	for _, e := range all[start:end] {
		v := version{
			Key: e.key, VersionID: e.o.VersionID, IsLatest: b.Objects[e.key] == e.o, Size: len(e.o.Body),
			LastModified: e.o.LastModified.Format(time.RFC3339),
		}
		if e.o.DeleteMarker {
			result.DeleteMarkers = append(result.DeleteMarkers, v)
			continue
		}
		result.Versions = append(result.Versions, v)
	}
	data, _ := xml.Marshal(result)
	_, _ = w.Write(data)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, b *Bucket) {
	prefix := r.URL.Query().Get("prefix")
	delimiter := r.URL.Query().Get("delimiter")
	keys := []string{}
	common := map[string]bool{}
	for k, o := range b.Objects {
		if !strings.HasPrefix(k, prefix) || o.DeleteMarker {
			continue
		}
		// with a delimiter, a key below a further directory is listed as that directory, once
		if rest := k[len(prefix):]; delimiter != "" && strings.Contains(rest, delimiter) {
			common[prefix+rest[:strings.Index(rest, delimiter)+len(delimiter)]] = true
			continue
		}
		keys = append(keys, k)
	}
	for p := range common {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	// pages of two, so that every listing in the tests follows a continuation token
	start := 0
	if token := r.URL.Query().Get("continuation-token"); token != "" {
		fmt.Sscan(token, &start)
	}
	end := min(start+2, len(keys))
	type content struct {
		ETag         string `xml:"ETag"`
		Key          string `xml:"Key"`
		Size         int    `xml:"Size"`
		LastModified string `xml:"LastModified"`
	}
	type commonPrefix struct {
		Prefix string `xml:"Prefix"`
	}
	result := struct {
		XMLName               xml.Name       `xml:"ListBucketResult"`
		IsTruncated           bool           `xml:"IsTruncated"`
		NextContinuationToken string         `xml:"NextContinuationToken,omitempty"`
		Contents              []content      `xml:"Contents"`
		CommonPrefixes        []commonPrefix `xml:"CommonPrefixes"`
	}{IsTruncated: end < len(keys)}
	if result.IsTruncated {
		result.NextContinuationToken = fmt.Sprint(end)
	}
	for _, k := range keys[start:end] {
		if common[k] {
			result.CommonPrefixes = append(result.CommonPrefixes, commonPrefix{Prefix: k})
			continue
		}
		o := b.Objects[k]
		result.Contents = append(result.Contents, content{ETag: etag(o.Body), Key: k, Size: len(o.Body), LastModified: o.LastModified.Format(time.RFC3339)})
	}
	data, _ := xml.Marshal(result)
	_, _ = w.Write(data)
}

// etag is a single PUT's ETag, as object storage answers it: its body's MD5 in hex, quoted.
func etag(body []byte) string {
	sum := md5.Sum(body) //nolint:gosec // an ETag, as object storage computes it
	return `"` + hex.EncodeToString(sum[:]) + `"`
}
