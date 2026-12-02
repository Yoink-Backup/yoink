package backend_test

import (
	"net/url"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/azblob"
	"github.com/Yoink-Backup/yoink/internal/gcs"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestGrantExpiryMatchesTheSignedURL(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 12, 1, 23, 59, 59, 900_000_000, time.UTC) }
	key := store.Credentials{AccessKey: "account", SecretKey: "dGVzdA=="}
	s := s3.New("region-a", func(string) string { return "https://s3.example.com" }, key)
	s.Now = now
	g, err := gcs.New(gcs.Config{Bucket: "test", Key: key, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	a, err := azblob.New(azblob.Config{Endpoint: "https://account.blob.example.com", Container: "test", Key: key, AccountKey: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	for name, bucket := range map[string]store.Store{"s3": s.Bucket("test"), "gcs": g, "azureBlob": a} {
		t.Run(name, func(t *testing.T) {
			grant, err := bucket.GrantGet("object", "", 1800*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(grant.URL)
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			var signedEnd time.Time
			if name == "azureBlob" {
				signedEnd, err = time.Parse(time.RFC3339, q.Get("se"))
			} else {
				prefix := map[string]string{"s3": "X-Amz-", "gcs": "X-Goog-"}[name]
				signedEnd, err = time.Parse("20060102T150405Z", q.Get(prefix+"Date"))
				if q.Get(prefix+"Expires") != "1" {
					t.Fatalf("signed lifetime = %q, want 1 second", q.Get(prefix+"Expires"))
				}
				signedEnd = signedEnd.Add(time.Second)
			}
			if err != nil || !grant.Expires.Equal(signedEnd) {
				t.Fatalf("reported expiry %v, signed expiry %v, parse error %v", grant.Expires, signedEnd, err)
			}
		})
	}
}
