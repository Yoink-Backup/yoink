package s3

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestGetVersionRestartsAnInterruptedBodyAtTheSameVersion(t *testing.T) {
	client := New("test", func(string) string { return "https://storage.example" }, store.Credentials{AccessKey: "reader", SecretKey: "example"})
	calls := 0
	client.HTTP = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet || req.URL.Query().Get("versionId") != "point+1" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		var body io.Reader = strings.NewReader("complete")
		if calls == 1 {
			body = io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
	})}
	got, err := client.GetVersion(t.Context(), "bucket", "part", "point+1", 8)
	if err != nil || string(got) != "complete" || calls != 2 {
		t.Fatalf("got %q after %d requests: %v", got, calls, err)
	}
}
