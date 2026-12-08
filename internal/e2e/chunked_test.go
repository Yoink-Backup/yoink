package e2e_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/azblob"
	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/gcs"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestChunkedObjectsCanBeCopiedAndDownloaded(t *testing.T) {
	body := []byte("chunked backup data")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/damaged" {
			w.Header().Set(s3.HeaderChecksum, store.Checksum([]byte("other")))
		} else if r.URL.Path == "/summed" {
			w.Header().Set(s3.HeaderChecksum, store.Checksum(body))
		}
		w.(http.Flusher).Flush() // chunked transfer, no Content-Length
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	client := s3.New("region-a", func(string) string { return srv.URL }, store.Credentials{AccessKey: "test", SecretKey: "test"})
	google, err := gcs.New(gcs.Config{Endpoint: srv.URL, Bucket: "source", Key: store.Credentials{AccessKey: "test", SecretKey: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	azure, err := azblob.New(azblob.Config{Endpoint: srv.URL + "/account", Container: "source", AccountKey: true, Key: store.Credentials{AccessKey: "account", SecretKey: "dGVzdA=="}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, key string
		src       store.CheckedOpener
	}{
		{"S3 stored checksum", "summed", client.Bucket("source")},
		{"S3 computed checksum", "plain", client.Bucket("source")},
		{"Google Cloud Storage", "plain", google},
		{"Azure Blob Storage", "plain", azure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, size, checksum, err := store.OpenSummed(t.Context(), tc.src, tc.key)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, body) || size != int64(len(body)) || checksum != store.Checksum(body) {
				t.Fatalf("read %q, size %d, checksum %q, error %v", got, size, checksum, err)
			}
		})
	}
	t.Run("stored checksum mismatch", func(t *testing.T) {
		r, _, _, err := store.OpenSummed(t.Context(), client.Bucket("source"), "damaged")
		if err == nil {
			r.Close()
			t.Fatal("accepted bytes that differ from their stored checksum")
		}
	})
	t.Run("bundle download", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "blob")
		src := bundlestore.Bucket{Store: client.Bucket("source"), Name: "source"}
		if err := src.Download(t.Context(), "plain", path); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
			t.Fatalf("downloaded %q, error %v", got, err)
		}
	})
}
