package s3_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestRecallExactVersionInspectsBeforeRequestAndResumes(t *testing.T) {
	const version = "old+id/2"
	var header string
	var codes []int
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bucket/data/part" || r.URL.Query().Get("versionId") != version || r.Header.Get("Authorization") == "" {
			t.Errorf("unscoped request: %v", r.URL)
		}
		w.Header().Set(s3.HeaderVersionID, version)
		w.Header().Set("x-amz-storage-class", "GLACIER")
		if header != "" {
			w.Header().Set("x-amz-restore", header)
		}
		if r.Method == http.MethodHead {
			return
		}
		if r.Method != http.MethodPost || !r.URL.Query().Has("restore") {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "<Days>2</Days>") {
			t.Error("missing finite restore duration", string(body))
		}
		requests++
		switch codes[requests-1] {
		case 409:
			w.WriteHeader(409)
			io.WriteString(w, "<Error><Code>RestoreAlreadyInProgress</Code></Error>")
		default:
			w.WriteHeader(202)
		}
	}))
	defer server.Close()
	c := s3.New("test", func(string) string { return server.URL + "/bucket" }, store.Credentials{AccessKey: "reader", SecretKey: "test"})
	c.Now = func() time.Time { return time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC) }
	codes = []int{202, 409}
	for _, tc := range []struct {
		head  string
		days  int
		want  string
		posts int
	}{
		{"", 0, "archived", 0}, {"", 2, "pending", 1}, {`ongoing-request="true"`, 2, "pending", 1},
		{"", 2, "pending", 2}, {`ongoing-request="false", expiry-date="Sun, 29 Nov 2026 00:00:00 GMT"`, 2, "available", 2},
		{`ongoing-request="false", expiry-date="Thu, 26 Nov 2026 00:00:00 GMT"`, 0, "archived", 2},
	} {
		header = tc.head
		got, err := c.RecallVersion(t.Context(), "bucket", "data/part", version, tc.days)
		if err != nil || got.State != tc.want || requests != tc.posts {
			t.Fatalf("header %q: %+v, %v, posts %d", header, got, err, requests)
		}
	}
	header = `ongoing-request="maybe"`
	if _, err := c.RecallVersion(t.Context(), "bucket", "data/part", version, 2); err == nil || requests != 2 {
		t.Fatal("ambiguous metadata triggered recall")
	}
	for _, bad := range []string{"", "null"} {
		if _, err := c.RecallVersion(t.Context(), "bucket", "data/part", bad, 2); err == nil {
			t.Fatal("accepted mutable version", bad)
		}
	}
}
