package worker_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/worker"
)

// inFlight counts the requests of one method it carries at the same time, each held a little, and keeps the most.
type inFlight struct {
	method string
	base   http.RoundTripper
	mu     sync.Mutex
	now    int
	most   int
}

func (f *inFlight) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != f.method {
		return f.base.RoundTrip(r)
	}
	f.mu.Lock()
	f.now++
	f.most = max(f.most, f.now)
	f.mu.Unlock()
	time.Sleep(30 * time.Millisecond)
	defer func() {
		f.mu.Lock()
		f.now--
		f.mu.Unlock()
	}()
	return f.base.RoundTrip(r)
}

func (f *inFlight) client() *http.Client { return &http.Client{Transport: f} }

func objectSetOf(t *testing.T, s *objectSetSeal, n int) {
	t.Helper()
	var entries []inventoryEntry
	for i := range n {
		entries = append(entries, s.put(t, fmt.Sprintf("o/%02d.bin", i), strings.Repeat("x", 1500+i)))
	}
	s.inventory(t, entries...)
}

func TestASealReadsAnObjectSetsVersionsWithItsWorkersAtOnce(t *testing.T) {
	s := newObjectSetSeal(t)
	objectSetOf(t, s, 8)
	source := &inFlight{method: http.MethodGet, base: http.DefaultTransport}
	if _, err := s.sealWith(t, func(j *worker.Job) { j.ObjectWorkers, j.SourceHTTP = 4, source.client() }); err != nil {
		t.Fatal(err)
	}
	if source.most < 2 || source.most > 4 {
		t.Fatalf("the seal read %d versions at once, want between 2 and its 4 workers", source.most)
	}
	if n := len(objectParts(s)); n != 16 {
		t.Fatalf("want 16 parts, got %d", n)
	}
	m, _, _ := s.sealedPoint(t)
	if m.Checks["objects"] != "8" || m.Checks["stored"] != "8" {
		t.Fatalf("checks %v", m.Checks)
	}
}

func TestOneObjectWorkerReadsOneVersionAtATime(t *testing.T) {
	s := newObjectSetSeal(t)
	objectSetOf(t, s, 4)
	source := &inFlight{method: http.MethodGet, base: http.DefaultTransport}
	if _, err := s.sealWith(t, func(j *worker.Job) { j.ObjectWorkers, j.SourceHTTP = 1, source.client() }); err != nil {
		t.Fatal(err)
	}
	if source.most != 1 {
		t.Fatalf("one worker read %d versions at once", source.most)
	}
}

func TestAMaterializeWritesAnObjectSetWithItsWorkersAtOnce(t *testing.T) {
	objects := map[string]string{}
	for i := range 8 {
		objects[fmt.Sprintf("o/%02d.bin", i)] = strings.Repeat("y", 900+i)
	}
	m := fetchObjectSet(t, objects)
	target := &inFlight{method: http.MethodPut, base: http.DefaultTransport}
	m.job.ObjectWorkers, m.job.TargetHTTP = 4, target.client()
	done, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: m.target()})
	if err != nil {
		t.Fatal(err)
	}
	if done.Objects != 8 {
		t.Fatalf("result %+v", done)
	}
	if target.most < 2 || target.most > 4 {
		t.Fatalf("the materialize wrote %d objects at once, want between 2 and its 4 workers", target.most)
	}
	for key, body := range objects {
		if o := m.s.p.srv.Object(targetBucket, key); o == nil || string(o.Body) != body {
			t.Errorf("%s is not in the target as captured", key)
		}
	}
}
