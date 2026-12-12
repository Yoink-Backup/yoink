package worker_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// interruptOnce answers status to the first PUT of each chunk part, letting it take effect when done, as a store under
// load does: 408 to a slow upload, 503 at a gateway's swap, or a write whose answer is lost.
func interruptOnce(p *platform, status int, done bool) *int {
	var mu sync.Mutex
	seen := map[string]bool{}
	hits := 0
	p.srv.Interrupt = func(method, bucket, key string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if method != http.MethodPut || bucket != siteAObjects || !strings.Contains(key, "/objects/") || seen[key] {
			return 0, false
		}
		seen[key] = true
		hits++
		return status, done
	}
	return &hits
}

// chunkedPoint is a seal platform whose point holds a file of several chunks.
func chunkedPoint(t *testing.T) (*platform, string) {
	t.Helper()
	p, point := sealPlatform(t)
	if err := os.WriteFile(filepath.Join(point, "database.dump"), dumpLike(3, 3<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	return p, point
}

func trySeal(p *platform, t *testing.T, point string) error {
	job := p.job(t, "web-app-seal")
	job.DataSet = "orders"
	_, err := job.Seal(context.Background(), worker.SealInput{Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`), Compression: repository.DefaultCompression})
	return err
}

// A part whose upload object storage answers 408, 500 or 503 is uploaded again, and the seal goes on.
func TestASealUploadsAPartAgainAfterATransientAnswer(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			p, point := chunkedPoint(t)
			hits := interruptOnce(p, status, false)
			if err := trySeal(p, t, point); err != nil {
				t.Fatalf("a transient answer failed the seal: %v", err)
			}
			if *hits == 0 {
				t.Fatal("no upload was interrupted")
			}
		})
	}
}

// A part whose upload took effect while its answer was lost exists when the seal tries again: its create-only upload
// answers 412, and the part counts as written once the broker finds it with the part's size and checksum.
func TestAPartWrittenBeforeItsAnswerWasLostCountsAsWritten(t *testing.T) {
	p, point := chunkedPoint(t)
	hits := interruptOnce(p, http.StatusServiceUnavailable, true)
	if err := trySeal(p, t, point); err != nil {
		t.Fatalf("a lost answer failed the seal: %v", err)
	}
	if *hits == 0 {
		t.Fatal("no upload was interrupted")
	}
}

// A first upload whose write took effect can still answer 412: an HTTP/2 client sends a request again on its own when
// the connection or stream breaks after the store took it (GOAWAY, RST_STREAM), and the store then answers the repeat.
// The part, under its new random name, holds exactly the bytes the seal sent, so it counts as written.
func TestAFirstUploadAnswered412AfterItsWriteCountsAsWritten(t *testing.T) {
	p, point := chunkedPoint(t)
	hits := interruptOnce(p, http.StatusPreconditionFailed, true)
	if err := trySeal(p, t, point); err != nil {
		t.Fatalf("a 412 to a write that took effect failed the seal: %v", err)
	}
	if *hits == 0 {
		t.Fatal("no upload was interrupted")
	}
}

// A 412 to a first upload whose name holds nothing the seal wrote fails the seal, naming the conflict.
func TestATakenNameFailsTheSeal(t *testing.T) {
	p, point := chunkedPoint(t)
	interruptOnce(p, http.StatusPreconditionFailed, false)
	if err := trySeal(p, t, point); err == nil || !strings.Contains(err.Error(), "not the bytes this upload sent") {
		t.Fatalf("a name taken at the first upload: %v", err)
	}
}

// A first upload answered 412 under a name that holds other bytes fails the seal, naming the conflict.
func TestAFirstUploadFindingOtherBytesFailsTheSeal(t *testing.T) {
	p, point := chunkedPoint(t)
	var mu sync.Mutex
	taken := false
	p.srv.Interrupt = func(method, bucket, key string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if method != http.MethodPut || bucket != siteAObjects || !strings.Contains(key, "/objects/") || taken {
			return 0, false
		}
		taken = true
		p.srv.Buckets[bucket].Objects[key] = &s3test.Object{VersionID: "other", Body: []byte("other bytes")}
		return http.StatusPreconditionFailed, false
	}
	if err := trySeal(p, t, point); err == nil || !strings.Contains(err.Error(), "not the bytes this upload sent") {
		t.Fatalf("a name taken by other bytes at the first upload: %v", err)
	}
}

// A name another writer took between an attempt whose answer was lost and its retry holds other bytes: the retry's 412
// does not count as written, and the seal fails.
func TestARetryFindingOtherBytesFailsTheSeal(t *testing.T) {
	p, point := chunkedPoint(t)
	var mu sync.Mutex
	taken := false
	p.srv.Interrupt = func(method, bucket, key string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if method != http.MethodPut || bucket != siteAObjects || !strings.Contains(key, "/objects/") || taken {
			return 0, false
		}
		taken = true
		p.srv.Buckets[bucket].Objects[key] = &s3test.Object{VersionID: "other", Body: []byte("other bytes")}
		return http.StatusServiceUnavailable, false
	}
	if err := trySeal(p, t, point); err == nil || !strings.Contains(err.Error(), "not the bytes this upload sent") {
		t.Fatalf("a name taken by other bytes before the retry: %v", err)
	}
}
