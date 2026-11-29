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
