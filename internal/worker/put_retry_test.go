package worker_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

// clock is a time the test moves on, shared by the broker, the store and the seal.
type clock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
}

// sealAt seals point with p's broker, store and seal on c's time.
func sealAt(p *platform, t *testing.T, point string, c *clock) error {
	p.server.Now, p.srv.Now = c.now, c.now
	job := p.job(t, "web-app-seal")
	job.DataSet, job.Now = "orders", c.now
	_, err := job.Seal(context.Background(), worker.SealInput{Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`), Compression: repository.DefaultCompression})
	return err
}

// An upload whose attempt outlasts its grant, as one hanging on a broken connection until the client's timeout does, is
// tried again with a fresh grant: the grant it began with has expired, and the store would refuse it (403).
func TestAnUploadTriedAgainAfterItsGrantExpiredTakesAFreshGrant(t *testing.T) {
	p, point := chunkedPoint(t)
	c := &clock{}
	var mu sync.Mutex
	seen := map[string]bool{}
	p.srv.Interrupt = func(method, bucket, key string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if method != http.MethodPut || bucket != siteAObjects || !strings.Contains(key, "/objects/") || seen[key] {
			return 0, false
		}
		seen[key] = true
		c.advance(20 * time.Minute) // longer than the broker's upload grant (15 minutes)
		return http.StatusServiceUnavailable, false
	}
	if err := sealAt(p, t, point, c); err != nil {
		t.Fatalf("an upload tried again after its grant expired failed the seal: %v", err)
	}
	if len(seen) == 0 {
		t.Fatal("no upload was interrupted")
	}
}

// A batch's grants are issued together and its chunks uploaded one after another: a chunk whose grant expired while the
// chunks before it uploaded takes a fresh grant before it sends, instead of sending the expired one and taking the 403.
// The time passes once, at the first chunk's upload: that one is refused (its grant expired on its way) and sent again,
// every later chunk is sent once.
func TestAChunkWhoseBatchGrantExpiredBeforeItsTurnTakesAFreshGrant(t *testing.T) {
	p, point := chunkedPoint(t)
	c := &clock{}
	var mu sync.Mutex
	puts := map[string]int{}
	p.srv.Interrupt = func(method, bucket, key string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if method == http.MethodPut && bucket == siteAObjects && strings.Contains(key, "/objects/") {
			if len(puts) == 0 {
				c.advance(20 * time.Minute) // longer than the broker's upload grant (15 minutes)
			}
			puts[key]++
		}
		return 0, false
	}
	if err := sealAt(p, t, point, c); err != nil {
		t.Fatalf("a chunk whose batch grant expired before its turn failed the seal: %v", err)
	}
	if len(puts) < 2 {
		t.Fatalf("%d chunks uploaded, want several in one batch", len(puts))
	}
	sent := 0
	for _, n := range puts {
		sent += n
	}
	if sent != len(puts)+1 {
		t.Fatalf("%d uploads of %d chunks, want %d: only the first chunk's expired on its way", sent, len(puts), len(puts)+1)
	}
}

// A 403 to an upload, as the store answers a grant that expired on its way, is tried again once with a fresh grant.
func TestAnUploadRefusedOnceIsTriedAgainWithAFreshGrant(t *testing.T) {
	p, point := chunkedPoint(t)
	hits := interruptOnce(p, http.StatusForbidden, false)
	if err := trySeal(p, t, point); err != nil {
		t.Fatalf("a single 403 failed the seal: %v", err)
	}
	if *hits == 0 {
		t.Fatal("no upload was interrupted")
	}
}

// An upload the store keeps refusing with fresh grants fails the seal with the store's answer, without waiting out the
// attempts a transient answer gets.
func TestAnUploadRefusedWithAFreshGrantFailsTheSeal(t *testing.T) {
	p, point := chunkedPoint(t)
	var mu sync.Mutex
	puts := map[string]int{}
	p.srv.Interrupt = func(method, bucket, key string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if method != http.MethodPut || bucket != siteAObjects || !strings.Contains(key, "/objects/") {
			return 0, false
		}
		puts[key]++
		return http.StatusForbidden, false
	}
	start := time.Now()
	err := trySeal(p, t, point)
	if err == nil || !strings.Contains(err.Error(), "object storage answered 403") {
		t.Fatalf("an upload refused every time: %v", err)
	}
	for key, n := range puts {
		if n != 2 {
			t.Fatalf("%s sent %d times, want 2 (the grant it began with and one fresh grant)", key, n)
		}
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("a refused upload waited %s", took)
	}
}

// hangFirstPut is a transport whose first PUT of each chunk part never gets an answer, as one on a connection that died
// without a reset does: it waits until its request is given up.
type hangFirstPut struct {
	next http.RoundTripper
	mu   sync.Mutex
	hung map[string]bool
}

func (h *hangFirstPut) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/objects/") {
		h.mu.Lock()
		first := !h.hung[r.URL.Path]
		h.hung[r.URL.Path] = true
		h.mu.Unlock()
		if first {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
	}
	return h.next.RoundTrip(r)
}

// An upload attempt that gets no answer is given up after the job's attempt deadline and sent again, instead of holding
// the seal, and every upload behind it, until the HTTP client's own timeout.
func TestAnUploadAttemptWithoutAnAnswerIsGivenUpAndSentAgain(t *testing.T) {
	p, point := chunkedPoint(t)
	job := p.job(t, "web-app-seal")
	h := &hangFirstPut{next: job.HTTP.Transport, hung: map[string]bool{}}
	if h.next == nil {
		h.next = http.DefaultTransport
	}
	job.HTTP = &http.Client{Transport: h, Timeout: time.Hour}
	job.DataSet, job.UploadAttemptFor = "orders", 200*time.Millisecond
	done := make(chan error, 1)
	go func() {
		_, err := job.Seal(context.Background(), worker.SealInput{Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`), Compression: repository.DefaultCompression})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("an upload attempt without an answer failed the seal: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the seal waited on an upload attempt without an answer")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.hung) == 0 {
		t.Fatal("no upload attempt hung")
	}
}
