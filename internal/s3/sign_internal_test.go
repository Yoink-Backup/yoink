package s3

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The GET example of AWS's specification of header authentication, with its Range header.
func TestHeaderSignatureMatchesTheSpecificationsExample(t *testing.T) {
	var auth string
	c := New("us-east-1", nil, store.Credentials{AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"})
	c.Now = func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }
	c.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		auth = r.Header.Get("Authorization")
		return &http.Response{StatusCode: 200, Body: http.NoBody, Header: http.Header{}}, nil
	})}
	resp, err := c.do(context.Background(), http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil,
		map[string]string{"Range": "bytes=0-9"})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if auth != want {
		t.Fatalf("Authorization\n got %s\nwant %s", auth, strings.TrimSpace(want))
	}
}
