package s3_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var (
	example = store.Credentials{AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	day     = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
)

// The example of AWS's specification of query-string authentication.
func TestPresignMatchesTheSpecificationsExample(t *testing.T) {
	c := s3.New("us-east-1", func(bucket string) string { return "https://" + bucket + ".s3.amazonaws.com" }, example)
	c.Now = func() time.Time { return day }
	g, err := c.Presign(http.MethodGet, "examplebucket", "test.txt", nil, 86400*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	want := "https://examplebucket.s3.amazonaws.com/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256" +
		"&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20130524T000000Z" +
		"&X-Amz-Expires=86400&X-Amz-SignedHeaders=host" +
		"&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
	if g.URL != want {
		t.Fatalf("presigned URL\n got %s\nwant %s", g.URL, want)
	}
}

func TestEncodeKeepsOnlyUnreservedBytes(t *testing.T) {
	if got := s3.Encode("a b/c+d~e", true); got != "a%20b/c%2Bd~e" {
		t.Fatal(got)
	}
	if got := s3.Encode("a/b", false); got != "a%2Fb" {
		t.Fatal(got)
	}
}

func TestAGrantBindsItsChecksumAndAKeyThatDoesNotExist(t *testing.T) {
	srv := s3test.New(map[string]string{"writer": "secret"})
	defer srv.Close()
	srv.AddBucket("repo", "region-a", 30, map[string][]string{"writer": {s3test.Put, s3test.Get, s3test.List}})
	c := srv.Client("region-a", "writer")
	ctx := context.Background()
	body := []byte("ciphertext")
	g, err := c.Presign(http.MethodPut, "repo", "x/data/00000.age",
		map[string]string{s3.HeaderChecksum: store.Checksum(body), "If-None-Match": "*"}, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.ParseQuery(strings.SplitN(g.URL, "?", 2)[1])
	if got := q.Get("X-Amz-SignedHeaders"); got != "host;if-none-match;x-amz-checksum-sha256" {
		t.Fatalf("signed headers %q", got)
	}
	holder := srv.Server.Client()
	if resp, err := store.Send(ctx, holder, g, []byte("another body")); err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a body that does not match: %v %v", resp, err)
	}
	if resp, err := store.Send(ctx, holder, g, body); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the upload: %v %v", resp, err)
	}
	if resp, err := store.Send(ctx, holder, g, body); err != nil || resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("a second upload to the key: %v %v", resp, err)
	}
	// the grant names one key: another key's path is refused
	other := g
	other.URL = strings.Replace(g.URL, "00000.age", "00001.age", 1)
	if resp, err := store.Send(ctx, holder, other, body); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("another key: %v %v", resp, err)
	}
	// and it ends
	srv.Now = func() time.Time { return time.Now().Add(16 * time.Minute) }
	g2 := g
	g2.URL = strings.Replace(g.URL, "00000.age", "00000.age", 1)
	if resp, err := store.Send(ctx, holder, g2, body); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("after its expiry: %v %v", resp, err)
	}
}

func TestPutGetHeadAndListWithTheKey(t *testing.T) {
	srv := s3test.New(map[string]string{"k": "s"})
	defer srv.Close()
	srv.AddBucket("b", "region-b", 30, map[string][]string{"k": {s3test.Put, s3test.Get, s3test.List}})
	c := srv.Client("region-b", "k")
	ctx := context.Background()
	for _, key := range []string{"p/a", "p/b c", "p/d", "q/e"} {
		if err := c.Put(ctx, "b", key, []byte(key), map[string]string{s3.HeaderChecksum: store.Checksum([]byte(key))}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.Get(ctx, "b", "p/b c", 100)
	if err != nil || string(got) != "p/b c" {
		t.Fatalf("get: %q %v", got, err)
	}
	if _, err := c.Get(ctx, "b", "p/b c", 2); err == nil {
		t.Fatal("a body above the limit is refused")
	}
	h, err := c.Head(ctx, "b", "p/a")
	if err != nil || h.Get(s3.HeaderLockMode) != "COMPLIANCE" {
		t.Fatalf("head: %v %v", h, err)
	}
	objects, err := c.List(ctx, "b", "p/")
	if err != nil || len(objects) != 3 || objects[1].Key != "p/b c" {
		t.Fatalf("list across pages: %v %v", objects, err)
	}
	if _, err := c.Get(ctx, "b", "missing", 10); store.StatusOf(err) != http.StatusNotFound {
		t.Fatalf("missing: %v", err)
	}
	stranger := srv.Client("region-b", "k")
	stranger.Creds.SecretKey = "wrong"
	if _, err := stranger.List(ctx, "b", ""); store.StatusOf(err) != http.StatusForbidden {
		t.Fatalf("a wrong secret: %v", err)
	}
}

func TestPresignRefusesAnEndlessGrant(t *testing.T) {
	if _, err := s3.New("region-a", func(b string) string { return "https://" + b + ".s3.region-a.example.com" }, example).Presign(http.MethodGet, "b", "k", nil, 8*24*time.Hour); err == nil {
		t.Fatal("a grant longer than seven days")
	}
}

func TestCredentialsNeverPrintTheirSecret(t *testing.T) {
	if s := example.String(); strings.Contains(s, example.SecretKey) {
		t.Fatal(s)
	}
}

// Delete removes an object with the key's right to delete; deleting one that is gone succeeds, as S3's DeleteObject does.
func TestDeleteRemovesAnObjectWithTheRightToDelete(t *testing.T) {
	srv := s3test.New(map[string]string{"k": "s", "reader": "r"})
	defer srv.Close()
	srv.AddBucket("b", "region-b", 0, map[string][]string{"k": {s3test.Put, s3test.Get, s3test.Delete}, "reader": {s3test.Get}})
	c := srv.Client("region-b", "k")
	ctx := context.Background()
	if err := c.Put(ctx, "b", "logs/a", []byte("x"), nil); err != nil {
		t.Fatal(err)
	}
	if err := srv.Client("region-b", "reader").Delete(ctx, "b", "logs/a"); store.StatusOf(err) != http.StatusForbidden {
		t.Fatalf("a key without the right to delete: %v", err)
	}
	if err := c.Delete(ctx, "b", "logs/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, "b", "logs/a", 10); store.StatusOf(err) != http.StatusNotFound {
		t.Fatalf("the object is gone: %v", err)
	}
	if err := c.Delete(ctx, "b", "logs/a"); err != nil {
		t.Fatalf("deleting what is gone: %v", err)
	}
}

func TestPrefixesListsTheDirectoriesBelowAPrefix(t *testing.T) {
	srv := s3test.New(map[string]string{"k": "s"})
	defer srv.Close()
	srv.AddBucket("b", "region-a", 30, map[string][]string{"k": {s3test.Put, s3test.List}})
	c := srv.Client("region-a", "k")
	ctx := context.Background()
	for _, key := range []string{"events/a=1/x", "events/a=1/y", "events/b=2/z", "events/c=3/d/e", "events/f", "other/g/h"} {
		if err := c.Put(ctx, "b", key, []byte(key), map[string]string{s3.HeaderChecksum: store.Checksum([]byte(key))}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.Prefixes(ctx, "b", "events/")
	if err != nil || strings.Join(got, ",") != "events/a=1/,events/b=2/,events/c=3/" {
		t.Fatalf("prefixes across pages: %v %v", got, err)
	}
}

// The stand-in of object storage knows each access key as it is: a key with anything added is another, unknown key, as
// the program adds nothing to the keys the hosting composes.
func TestTheStandInKnowsAKeyOnlyAsItIs(t *testing.T) {
	srv := s3test.New(map[string]string{"reader": "secret"})
	defer srv.Close()
	srv.AddBucket("repo", "region-a", 30, map[string][]string{"reader": {s3test.List}})
	ctx := context.Background()
	if _, err := srv.Client("region-a", "reader").List(ctx, "repo", ""); err != nil {
		t.Fatalf("the key as it is: %v", err)
	}
	other := s3.New("region-a", srv.Endpoint, store.Credentials{AccessKey: "reader@elsewhere", SecretKey: "secret"})
	if _, err := other.List(ctx, "repo", ""); err == nil {
		t.Fatal("a key with a suffix is the stand-in's")
	}
}
