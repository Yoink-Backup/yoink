package s3_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func versioned(t *testing.T) (*s3test.Server, *s3.Client) {
	t.Helper()
	srv := s3test.New(map[string]string{"writer": "w"})
	t.Cleanup(srv.Close)
	srv.AddBucket("repo", "region-a", 30, map[string][]string{"writer": {s3test.Put, s3test.Get, s3test.List, s3test.Retention, s3test.GetVersion, s3test.ListVersions, s3test.Abort}})
	return srv, srv.Client("region-a", "writer")
}

// A versioned listing names every version and which is current, over pages; a version is read by its ID.
func TestVersionsAreListedAndReadByTheirID(t *testing.T) {
	_, c := versioned(t)
	ctx := context.Background()
	for _, body := range []string{"one", "two", "three"} {
		if err := c.Put(ctx, "repo", "a", []byte(body), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Put(ctx, "repo", "b", []byte("bee"), nil); err != nil {
		t.Fatal(err)
	}
	versions, err := c.ListVersions(ctx, "repo", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 4 {
		t.Fatalf("versions %+v", versions)
	}
	var latest, first store.Version
	for _, v := range versions {
		if v.Key == "a" && v.Latest {
			latest = v
		}
		if v.Key == "a" && !v.Latest && (first.VersionID == "" || v.VersionID < first.VersionID) {
			first = v
		}
	}
	for want, v := range map[string]store.Version{"three": latest, "one": first} {
		got, err := c.GetVersion(ctx, "repo", "a", v.VersionID, 1<<10)
		if err != nil || string(got) != want {
			t.Errorf("version %s: %q, %v", v.VersionID, got, err)
		}
	}
	h, err := c.HeadVersion(ctx, "repo", "a", first.VersionID)
	if err != nil || h.Get(s3.HeaderVersionID) != first.VersionID {
		t.Errorf("head %v, %v", h, err)
	}
}

// A presigned read of a version returns that version, and its signature binds the version: another one is refused.
func TestAPresignedReadOfAVersionReturnsThatVersion(t *testing.T) {
	srv, c := versioned(t)
	ctx := context.Background()
	for _, body := range []string{"old", "new"} {
		if err := c.Put(ctx, "repo", "a", []byte(body), nil); err != nil {
			t.Fatal(err)
		}
	}
	old := srv.Version("repo", "a", "0000000000000001")
	g, err := c.PresignVersion(http.MethodGet, "repo", "a", old.VersionID, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := store.Send(ctx, srv.Server.Client(), g, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, []byte("old")) {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
	tampered := g
	tampered.URL = replaceVersion(g.URL, old.VersionID, "0000000000000002")
	resp, err = store.Send(ctx, srv.Server.Client(), tampered, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("another version with the same signature: %d", resp.StatusCode)
	}
	// a write answers with the version it made
	put, err := c.Presign(http.MethodPut, "repo", "c", map[string]string{"If-None-Match": "*"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = store.Send(ctx, srv.Server.Client(), put, []byte("c"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get(s3.HeaderVersionID) != srv.Object("repo", "c").VersionID {
		t.Fatalf("version header %q", resp.Header.Get(s3.HeaderVersionID))
	}
}

func replaceVersion(u, from, to string) string {
	return string(bytes.Replace([]byte(u), []byte("versionId="+from), []byte("versionId="+to), 1))
}
