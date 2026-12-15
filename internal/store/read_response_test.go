package store_test

import (
	"bytes"
	"io"
	"net/http"
	"runtime"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// response is an answer of length bytes whose body holds body.
func response(body []byte, length int64) *http.Response {
	return &http.Response{Body: io.NopCloser(bytes.NewReader(body)), ContentLength: length}
}

// A body of a known length is read into one buffer of that length: a restore reads every chunk so, and a buffer that
// grew by doubling allocated and cleared about twice the body.
func TestABodyOfKnownLengthIsReadIntoOneBuffer(t *testing.T) {
	body := bytes.Repeat([]byte{7}, 3<<20)
	var got []byte
	var err error
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got, err = store.ReadResponse(response(body, int64(len(body))), 8<<20)
	runtime.ReadMemStats(&after)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("read %d bytes: %v", len(got), err)
	}
	if n, budget := after.TotalAlloc-before.TotalAlloc, uint64(len(body)+64<<10); n > budget {
		t.Fatalf("reading %d bytes allocated %d, more than %d", len(body), n, budget)
	}
}

func TestABodyIsReadOnlyWithinItsLengthAndTheLimit(t *testing.T) {
	body := []byte("0123456789")
	for _, c := range []struct {
		name   string
		length int64
		limit  int64
		ok     bool
	}{
		{"known length", 10, 10, true},
		{"unknown length", -1, 10, true},
		{"length unset", 0, 10, true},
		{"over the limit", 10, 9, false},
		{"over the limit, unknown length", -1, 9, false},
		{"longer than announced", 9, 10, false},
		{"shorter than announced", 11, 20, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := store.ReadResponse(response(body, c.length), c.limit)
			if c.ok != (err == nil) || (c.ok && !bytes.Equal(got, body)) {
				t.Fatalf("read %q: %v", got, err)
			}
		})
	}
}
