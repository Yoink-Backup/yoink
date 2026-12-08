package offline

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestRetainedReaderReportsColdCandidateAndCanUseOnlinePeerWithoutRecall(t *testing.T) {
	post, heads := 0, 0
	available := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			post++
			w.WriteHeader(500)
			return
		}
		if r.URL.Query().Has("versions") {
			if strings.HasPrefix(r.URL.Path, "/online") && !available {
				io.WriteString(w, "<ListVersionsResult/>")
				return
			}
			io.WriteString(w, "<ListVersionsResult><Version><Key>part</Key><VersionId>old</VersionId><Size>4</Size></Version></ListVersionsResult>")
			return
		}
		if r.URL.Query().Get("versionId") != "old" {
			t.Error("read latest unpinned version")
		}
		if strings.HasPrefix(r.URL.Path, "/cold") {
			if r.Method == http.MethodHead {
				heads++
				w.Header().Set(s3.HeaderVersionID, "old")
				w.Header().Set("x-amz-storage-class", "GLACIER")
				w.Header().Set("x-amz-restore", `ongoing-request="true"`)
				return
			}
			w.WriteHeader(403)
			io.WriteString(w, "<Error><Code>InvalidObjectState</Code></Error>")
			return
		}
		io.WriteString(w, "data")
	}))
	defer server.Close()
	c := s3.New("example", func(bucket string) string { return server.URL + "/" + bucket }, store.Credentials{AccessKey: "fixture", SecretKey: "fixture"})
	sites := pointSites{{site: site{location: location{bucket: "cold"}, repo: c.Bucket("cold")}}, {site: site{location: location{bucket: "online"}, repo: c.Bucket("online")}}}
	if _, err := sites.readVersion(t.Context(), "part", 4, store.Checksum([]byte("data"))); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("lost pending archive evidence: %v", err)
	}
	available = true
	got, err := sites.readVersion(t.Context(), "part", 4, store.Checksum([]byte("data")))
	if err != nil || string(got) != "data" || post != 0 || heads != 2 {
		t.Fatalf("fallback %q %v, %d heads %d posts", got, err, heads, post)
	}
}
