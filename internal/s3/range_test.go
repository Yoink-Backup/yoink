package s3_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// A ranged read answers exactly the bytes of its range of a version, each range its own short request, so reading a
// large object never depends on one request outliving the client's timeout.
func TestARangedReadAnswersItsBytesOfAVersion(t *testing.T) {
	srv := s3test.New(map[string]string{"k": "s"})
	srv.AddBucket("src", "region-a", 0, map[string][]string{"k": {s3test.Put, s3test.Get, s3test.GetVersion, s3test.ListVersions}})
	b := srv.Client("region-a", "k").Bucket("src")
	body := []byte("0123456789abcdefghij")
	version, err := b.Put(context.Background(), "a", body, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ offset, length int64 }{{0, 5}, {5, 10}, {15, 5}, {18, 10}} {
		got, err := b.GetRange(context.Background(), "a", version, tc.offset, tc.length)
		want := body[tc.offset:min(tc.offset+tc.length, int64(len(body)))]
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("range %d+%d: %q %v, want %q", tc.offset, tc.length, got, err, want)
		}
	}
}
