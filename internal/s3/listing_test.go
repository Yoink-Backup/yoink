package s3_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestListingsRefuseUnexpectedResponseAndPaginationCycles(t *testing.T) {
	for _, versions := range []bool{false, true} {
		for _, cycle := range []bool{false, true} {
			t.Run(fmt.Sprintf("versions=%t/cycle=%t", versions, cycle), func(t *testing.T) {
				requests := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests++
					if requests > 3 {
						http.Error(w, "too many requests", http.StatusBadRequest)
						return
					}
					if !cycle {
						io.WriteString(w, "<Error><Code>ServiceUnavailable</Code></Error>")
						return
					}
					cursor := []string{"A", "B", "A"}[requests-1]
					if versions {
						fmt.Fprintf(w, "<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>same</NextKeyMarker><NextVersionIdMarker>%s</NextVersionIdMarker></ListVersionsResult>", cursor)
					} else {
						fmt.Fprintf(w, "<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>%s</NextContinuationToken></ListBucketResult>", cursor)
					}
				}))
				defer server.Close()
				client := s3.New("test", func(string) string { return server.URL }, store.Credentials{AccessKey: "reader", SecretKey: "test"})
				var err error
				if versions {
					_, err = client.ListVersions(t.Context(), "repo", "")
				} else {
					_, err = client.List(t.Context(), "repo", "")
				}
				if err == nil || requests > 3 {
					t.Fatalf("list error %v after %d requests", err, requests)
				}
			})
		}
	}
}

func TestEmptyRequiresAConclusiveListing(t *testing.T) {
	const next = "<IsTruncated>true</IsTruncated><NextContinuationToken>page two</NextContinuationToken>"
	const end = "<IsTruncated>false</IsTruncated>"
	const object = "<Contents><Key>existing</Key></Contents>"
	for _, tc := range []struct {
		name           string
		pages          []string
		empty, wantErr bool
	}{
		{"empty final page", []string{end}, true, false},
		{"object on next page", []string{next, end + object}, false, false},
		{"empty after pagination", []string{next, end}, true, false},
		{"first object settles the question", []string{next + object}, false, false},
		{"contradictory final page", []string{end + "<NextContinuationToken>more</NextContinuationToken>"}, false, true},
		{"missing pagination state", []string{""}, false, true},
		{"missing token", []string{"<IsTruncated>true</IsTruncated>"}, false, true},
		{"repeated token", []string{next, next}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("max-keys") != "1" || q.Get("list-type") != "2" || requests > 0 && q.Get("continuation-token") != "page two" {
					t.Errorf("unexpected list query %v", q)
				}
				requests++
				if requests > len(tc.pages) {
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				fmt.Fprintf(w, "<ListBucketResult>%s</ListBucketResult>", tc.pages[requests-1])
			}))
			defer server.Close()
			c := s3.New("test", func(string) string { return server.URL }, store.Credentials{})
			empty, err := c.Empty(t.Context(), "restore")
			if empty != tc.empty || (err != nil) != tc.wantErr || requests != len(tc.pages) {
				t.Fatalf("Empty = %v, %v after %d requests", empty, err, requests)
			}
		})
	}
}
