package s3_test

import (
	"maps"
	"net/http"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3"
)

func TestAnObjectsMetadataIsItsContentHeadersAndUserMetadata(t *testing.T) {
	h := http.Header{}
	h.Set("Content-Type", "application/vnd.oci.image.layer.v1.tar+gzip")
	h.Set("Content-Encoding", "gzip")
	h.Set("X-Amz-Meta-Origin", "build 7")
	h.Set("Content-Length", "12")
	h.Set("ETag", `"abc"`)
	h.Set("X-Amz-Version-Id", "v1")
	h.Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
	want := map[string]string{"content-type": "application/vnd.oci.image.layer.v1.tar+gzip", "content-encoding": "gzip", "x-amz-meta-origin": "build 7"}
	if got := s3.Metadata(h); !maps.Equal(got, want) {
		t.Fatalf("metadata %v", got)
	}
	if got := s3.Metadata(http.Header{"Content-Length": {"1"}}); got != nil {
		t.Fatalf("an object without metadata: %v", got)
	}
}
