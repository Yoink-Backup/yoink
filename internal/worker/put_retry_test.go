package worker_test

import (
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// interruptOnce answers status to the first PUT of each key matching want, letting it take effect when done, as a
// store under load does: 408 to a slow upload, 503 at a gateway's swap, or a write whose answer is lost.
func interruptOnce(s *objectSetSeal, want string, status int, done bool) *int {
	var mu sync.Mutex
	seen := map[string]bool{}
	hits := 0
	s.p.srv.Interrupt = func(method, bucket, key string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if method != http.MethodPut || bucket != siteAObjects || !strings.Contains(key, want) || seen[key] {
			return 0, false
		}
		seen[key] = true
		hits++
		return status, done
	}
	return &hits
}

// A part whose upload object storage answers 408, 500 or 503 is uploaded again, and the seal goes on.
func TestASealUploadsAPartAgainAfterATransientAnswer(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := newObjectSetSeal(t)
			manyObjects(t, s, 3)
			hits := interruptOnce(s, "/objects/", status, false)
			if _, err := s.seal(t); err != nil {
				t.Fatalf("a transient answer failed the seal: %v", err)
			}
			if *hits == 0 {
				t.Fatal("no upload was interrupted")
			}
			if n := len(objectRecords(s)); n != 3 {
				t.Fatalf("%d records", n)
			}
		})
	}
}

// A part whose upload took effect while its answer was lost exists when the seal tries again: its create-only upload
// answers 412, and the part counts as written once the broker finds it with the part's size and checksum.
func TestAPartWrittenBeforeItsAnswerWasLostCountsAsWritten(t *testing.T) {
	s := newObjectSetSeal(t)
	manyObjects(t, s, 3)
	hits := interruptOnce(s, "/objects/", http.StatusServiceUnavailable, true)
	if _, err := s.seal(t); err != nil {
		t.Fatalf("a lost answer failed the seal: %v", err)
	}
	if *hits == 0 {
		t.Fatal("no upload was interrupted")
	}
	m, _, files := s.sealedPoint(t)
	if setReferences(m) != 3 || !strings.Contains(string(files["objectsets/blobs.json"]), "o/002.bin") {
		t.Fatalf("the point references every object: %v", m.References)
	}
}

// A 412 to a first upload is a name already taken by other bytes: the seal fails, as before.
func TestATakenNameFailsTheSeal(t *testing.T) {
	s := newObjectSetSeal(t)
	manyObjects(t, s, 1)
	interruptOnce(s, "/objects/", http.StatusPreconditionFailed, false)
	if _, err := s.seal(t); err == nil {
		t.Fatal("a name taken at the first upload passed")
	}
}

// A name another writer took between an attempt whose answer was lost and its retry holds other bytes: the retry's 412
// does not count as written, and the seal fails.
func TestARetryFindingOtherBytesFailsTheSeal(t *testing.T) {
	s := newObjectSetSeal(t)
	manyObjects(t, s, 1)
	var mu sync.Mutex
	taken := false
	s.p.srv.Interrupt = func(method, bucket, key string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if method != http.MethodPut || bucket != siteAObjects || !strings.Contains(key, "/objects/") || taken {
			return 0, false
		}
		taken = true
		s.p.srv.Buckets[bucket].Objects[key] = &s3test.Object{VersionID: "other", Body: []byte("other bytes")}
		return http.StatusServiceUnavailable, false
	}
	if _, err := s.seal(t); err == nil || !strings.Contains(err.Error(), "other bytes than") {
		t.Fatalf("a name taken by other bytes before the retry: %v", err)
	}
}
