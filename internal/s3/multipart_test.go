package s3_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A multipart upload makes one version of its parts in order once completed; until then the key holds nothing, and an
// aborted one leaves nothing.
func TestAMultipartUploadMakesOneVersionOnceCompleted(t *testing.T) {
	srv, c := versioned(t)
	ctx := context.Background()
	id, err := c.CreateUpload(ctx, "repo", "big", nil)
	if err != nil {
		t.Fatal(err)
	}
	var tags []string
	for _, part := range []string{"one ", "two ", "three"} {
		tag, err := c.UploadPart(ctx, "repo", "big", id, len(tags)+1, []byte(part))
		if err != nil {
			t.Fatal(err)
		}
		tags = append(tags, tag)
	}
	if srv.Object("repo", "big") != nil {
		t.Fatal("an object before the upload completed")
	}
	version, err := c.CompleteUpload(ctx, "repo", "big", id, tags, nil)
	if err != nil {
		t.Fatal(err)
	}
	if o := srv.Object("repo", "big"); o == nil || string(o.Body) != "one two three" || o.VersionID != version {
		t.Fatalf("%+v, version %q", o, version)
	}
	if n := srv.OpenUploads(); n != 0 {
		t.Fatalf("%d uploads still open", n)
	}
	aborted, err := c.CreateUpload(ctx, "repo", "gone", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.UploadPart(ctx, "repo", "gone", aborted, 1, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := c.AbortUpload(ctx, "repo", "gone", aborted); err != nil {
		t.Fatal(err)
	}
	if srv.Object("repo", "gone") != nil || srv.OpenUploads() != 0 {
		t.Fatal("an aborted upload left something")
	}
}

// Completed with If-None-Match: *, a multipart upload never replaces a key's current version.
func TestACompletionWithIfNoneMatchReplacesNothing(t *testing.T) {
	srv, c := versioned(t)
	ctx := context.Background()
	if err := c.Put(ctx, "repo", "a", []byte("live"), nil); err != nil {
		t.Fatal(err)
	}
	id, err := c.CreateUpload(ctx, "repo", "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := c.UploadPart(ctx, "repo", "a", id, 1, []byte("old"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CompleteUpload(ctx, "repo", "a", id, []string{tag}, map[string]string{"If-None-Match": "*"}); store.StatusOf(err) != http.StatusPreconditionFailed {
		t.Fatalf("completed over the current version: %v", err)
	}
	if string(srv.Object("repo", "a").Body) != "live" {
		t.Fatal("replaced")
	}
}

// A deleted key's delete marker is its current version: it is listed as one, and the key reads as missing.
func TestADeletedKeyIsListedWithItsDeleteMarker(t *testing.T) {
	srv, c := versioned(t)
	ctx := context.Background()
	if err := c.Put(ctx, "repo", "a", []byte("a"), nil); err != nil {
		t.Fatal(err)
	}
	srv.Delete("repo", "a")
	versions, err := c.ListVersions(ctx, "repo", "")
	if err != nil {
		t.Fatal(err)
	}
	markers := 0
	for _, v := range versions {
		if v.DeleteMarker != v.Latest {
			t.Fatalf("only the delete marker is current: %+v", versions)
		}
		if v.DeleteMarker {
			markers++
		}
	}
	if len(versions) != 2 || markers != 1 {
		t.Fatalf("%+v", versions)
	}
	if _, err := c.Get(ctx, "repo", "a", 10); store.StatusOf(err) != http.StatusNotFound {
		t.Fatalf("a deleted key read: %v", err)
	}
}

func TestMultipartCompletionRejectsAnIncompleteResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1024")
		w.Header().Set(s3.HeaderVersionID, "unconfirmed")
		_, _ = w.Write([]byte("<CompleteMultipartUploadResult>"))
	}))
	defer srv.Close()
	c := s3.New("region-a", func(string) string { return srv.URL }, store.Credentials{AccessKey: "test", SecretKey: "test"})
	version, err := c.CompleteUpload(context.Background(), "repo", "big", "upload", []string{"tag"}, nil)
	if err == nil || !strings.Contains(err.Error(), "read complete upload response") || version != "" {
		t.Fatalf("version %q, error %v", version, err)
	}
}
