package offline

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestVersionAuditObservesOnlyTheSignedVersionAndDistinguishesDeadlines(t *testing.T) {
	now := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	until := now.Add(24 * time.Hour)
	ceiling := now.Add(48 * time.Hour)
	for _, tc := range []struct {
		name           string
		head, list     int
		held, listBody string
		observe, until time.Time
		want           string
	}{
		{"exact retained", 200, 0, "OFF", "", now, until, "lockVerified"},
		{"version hold", 200, 0, "ON", "", now, until, "held"},
		{"hold unavailable", 200, 0, "denied", "", now, until, "unverified"},
		{"short lock", 200, 0, "OFF", "", now, now, "insufficientLock"},
		{"long lock", 200, 0, "OFF", "", now, ceiling.Add(time.Hour), "lockedBeyondDisposalDeadline"},
		{"still present", 200, 0, "OFF", "", ceiling, until, "presentAtOrPastDisposalDeadline"},
		{"wrong version from HEAD", 200, 0, "mismatch", "", now, until, "unverified"},
		{"read denied", 403, 0, "", "", now, until, "unverified"},
		{"cannot list", 404, 403, "", "", now, until, "unverified"},
		{"listed after missing HEAD", 404, 200, "", "<Version><Key>part</Key><VersionId>v/1</VersionId></Version>", now, until, "unverified"},
		{"marker alone during recovery", 404, 200, "", "<DeleteMarker><Key>part</Key><VersionId>other</VersionId></DeleteMarker>", now, until, "missingDuringRecoveryWindow"},
		{"absent between deadlines", 404, 200, "", "", until.Add(time.Hour), until, "absentAfterRecoveryWindow"},
		{"absence after deadline", 404, 200, "", "", ceiling.Add(time.Second), until, "absentTimingUnknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch {
				case r.Method == http.MethodHead && q.Get("versionId") == "v/1":
					version := "v/1"
					if tc.held == "mismatch" {
						version = "current"
					}
					w.Header().Set(s3.HeaderVersionID, version)
					w.Header().Set(s3.HeaderLockMode, "COMPLIANCE")
					w.Header().Set(s3.HeaderLockUntil, tc.until.Format(time.RFC3339))
					w.WriteHeader(tc.head)
				case r.Method == http.MethodGet && q.Has("legal-hold") && q.Get("versionId") == "v/1":
					if tc.held == "denied" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					fmt.Fprintf(w, "<LegalHold><Status>%s</Status></LegalHold>", tc.held)
				case r.Method == http.MethodGet && q.Has("versions") && q.Get("prefix") == "part" && tc.list != 0:
					w.WriteHeader(tc.list)
					io.WriteString(w, "<ListVersionsResult><Name>bucket</Name><IsTruncated>false</IsTruncated>"+tc.listBody+"</ListVersionsResult>")
				default:
					t.Errorf("unexpected store request: %s %s", r.Method, r.URL)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			c := s3.New("region", func(string) string { return server.URL }, store.Credentials{AccessKey: "reader", SecretKey: "test"})
			o := observeVersion(t.Context(), site{client: c, location: location{bucket: "bucket"}}, versionRef{"part", "v/1"}, versionAudit{RecoverThrough: until, DisposeBy: &ceiling}, func() time.Time { return tc.observe })
			if tc.held == "denied" && (o.Reason != "LegalHoldUnavailable" || o.ReadHTTPStatus != 403) {
				t.Fatalf("missing legal hold detail: %+v", o)
			}
			if o.State != tc.want {
				t.Fatalf("got %+v, want %s", o, tc.want)
			}
		})
	}
}

func TestAbsenceNeedsTheNamedBucketAndAnExplicitLastPage(t *testing.T) {
	for _, response := range []string{
		"<ListVersionsResult/>",
		"<ListVersionsResult><Name>bucket</Name></ListVersionsResult>",
		"<ListVersionsResult><Name>other</Name><IsTruncated>false</IsTruncated></ListVersionsResult>",
		"<ListVersionsResult><Name>bucket</Name><IsTruncated>false</IsTruncated><Version><Key>part</Key></Version></ListVersionsResult>",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, response) }))
		c := s3.New("region", func(string) string { return server.URL }, store.Credentials{AccessKey: "reader", SecretKey: "test"})
		absent, err := c.VersionAbsent(t.Context(), "bucket", "part", "v1")
		server.Close()
		if absent || err == nil {
			t.Fatalf("unsupported absence claim: %s", response)
		}
	}
}
