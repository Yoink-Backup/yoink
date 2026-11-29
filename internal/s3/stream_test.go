package s3_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(s[:])
}

// A streamed write sends its body as it reads it, with its length and the checksum the store verifies, never holding
// it whole; a read answers the checksum the object was stored with, when the store keeps one.
func TestAnObjectStreamsFromOneStoreIntoAnother(t *testing.T) {
	srv := s3test.New(map[string]string{"k": "s"})
	srv.AddBucket("src", "region-a", 0, map[string][]string{"k": {s3test.Put, s3test.Get, s3test.List}})
	srv.AddBucket("dst", "region-b", 0, map[string][]string{"k": {s3test.Put, s3test.Get, s3test.List}})
	src, dst := srv.Client("region-a", "k").Bucket("src"), srv.Client("region-b", "k").Bucket("dst")
	body := bytes.Repeat([]byte("yoink"), 300_000)
	ctx := context.Background()
	if _, err := src.Put(ctx, "a", body, true); err != nil {
		t.Fatal(err)
	}
	rc, size, checksum, err := src.OpenChecked(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if size != int64(len(body)) || checksum != sum(body) {
		t.Fatalf("size %d checksum %q", size, checksum)
	}
	if _, err := dst.PutStream(ctx, "a", rc, size, checksum, true); err != nil {
		t.Fatal(err)
	}
	if got := srv.Object("dst", "a"); got == nil || !bytes.Equal(got.Body, body) {
		t.Fatal("the stream did not arrive whole")
	}
	if srv.StreamedPuts != 1 {
		t.Fatalf("streamed puts %d", srv.StreamedPuts)
	}
	again, _, _, err := src.OpenChecked(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if _, err := dst.PutStream(ctx, "a", again, size, checksum, true); store.StatusOf(err) != http.StatusPreconditionFailed {
		t.Fatalf("a streamed write over an existing key: %v", err)
	}
	if _, err := dst.PutStream(ctx, "b", bytes.NewReader(body), size, sum([]byte("other")), true); store.StatusOf(err) != http.StatusBadRequest {
		t.Fatalf("a stream whose bytes are not its checksum's: %v", err)
	}
	if srv.Object("dst", "b") != nil {
		t.Fatal("a stream of other bytes was stored")
	}
}

// A store that keeps no checksum answers none: the reader then hashes the object itself.
func TestAReadAnswersNoChecksumTheStoreDoesNotKeep(t *testing.T) {
	srv := s3test.New(map[string]string{"k": "s"})
	srv.AddBucket("src", "region-a", 0, map[string][]string{"k": {s3test.Put, s3test.Get}})
	srv.NoChecksumMode = true
	src := srv.Client("region-a", "k").Bucket("src")
	if _, err := src.Put(context.Background(), "a", []byte("data"), true); err != nil {
		t.Fatal(err)
	}
	rc, size, checksum, err := src.OpenChecked(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	data, _ := io.ReadAll(rc)
	if checksum != "" || size != 4 || string(data) != "data" {
		t.Fatalf("checksum %q size %d data %q", checksum, size, data)
	}
}
