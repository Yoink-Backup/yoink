package s3

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestListRetriesOnlyTheInterruptedPage(t *testing.T) {
	var cursors []string
	client := New("test", func(string) string { return "https://storage.example" }, store.Credentials{AccessKey: "reader", SecretKey: "test"})
	client.HTTP = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		cursor := req.URL.Query().Get("continuation-token")
		cursors = append(cursors, cursor)
		var page string
		switch len(cursors) {
		case 1:
			page = "<IsTruncated>true</IsTruncated><NextContinuationToken>two</NextContinuationToken><Contents><Key>a</Key></Contents>"
		case 2:
			return nil, syscall.ECONNRESET
		case 3:
			page = "<Contents><Key>b</Key></Contents>"
		default:
			return nil, errors.New("unexpected request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("<ListBucketResult>" + page + "</ListBucketResult>"))}, nil
	})}
	objects, err := client.List(t.Context(), "bucket", "")
	if err != nil || len(objects) != 2 || objects[0].Key != "a" || objects[1].Key != "b" || strings.Join(cursors, ",") != ",two,two" {
		t.Fatalf("listed %v with cursors %v: %v", objects, cursors, err)
	}
}

func TestVersionListingStopsRetrying(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		attempts int
	}{{"reset", syscall.ECONNRESET, 3}, {"permanent", errors.New("invalid endpoint"), 1}} {
		t.Run(tc.name, func(t *testing.T) {
			client := New("test", func(string) string { return "https://storage.example" }, store.Credentials{AccessKey: "reader", SecretKey: "test"})
			calls := 0
			client.HTTP = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				return nil, tc.err
			})}
			_, err := client.ListVersions(t.Context(), "bucket", "")
			if !errors.Is(err, tc.err) || calls != tc.attempts {
				t.Fatalf("got %v after %d requests", err, calls)
			}
		})
	}
}
