package s3_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// An object stored with Content-Encoding gzip (a log shipper's compressed batches) is read as the bytes the store holds,
// the size its listing names: the client never lets the HTTP transport decompress it, which made every such object
// "larger than" its listing (the SIEM archive's first copy, 2026-11-29), and a copy must keep the stored bytes anyway.
func TestAnEncodedObjectIsReadAsItsStoredBytes(t *testing.T) {
	var stored bytes.Buffer
	zw := gzip.NewWriter(&stored)
	_, _ = zw.Write(bytes.Repeat([]byte("event "), 200))
	_ = zw.Close()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(stored.Bytes())
	}))
	defer srv.Close()
	c := s3.New("region-a", func(string) string { return srv.URL }, store.Credentials{AccessKey: "test", SecretKey: "test"})
	ctx := context.Background()
	for name, read := range map[string]func() ([]byte, error){
		"get": func() ([]byte, error) { return c.Get(ctx, "archive", "events/a.log.gz", int64(stored.Len())) },
		"version": func() ([]byte, error) {
			return c.GetVersion(ctx, "archive", "events/a.log.gz", "v1", int64(stored.Len()))
		},
		"grant": func() ([]byte, error) {
			resp, err := store.Send(ctx, srv.Client(), store.Grant{Method: http.MethodGet, URL: srv.URL + "/archive/events/a.log.gz"}, nil)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			return io.ReadAll(resp.Body)
		},
	} {
		body, err := read()
		if err != nil || !bytes.Equal(body, stored.Bytes()) {
			t.Fatalf("%s: %d bytes, error %v; want the %d stored", name, len(body), err, stored.Len())
		}
	}
	for _, header := range asked {
		if header != "identity" {
			t.Fatalf("a request asked for Accept-Encoding %q", header)
		}
	}
}
