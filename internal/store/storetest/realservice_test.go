package storetest_test

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store/storetest"
)

func TestARunsNameIsAValidBucketAndContainerNameThatGivesItsStartBack(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	name := storetest.RunName(at)
	// both an Azure container's and a Google Cloud Storage bucket's rules, with room for a suffix of the run's
	if !regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{1,40})[a-z0-9]$`).MatchString(name) {
		t.Fatalf("%q", name)
	}
	if got, ok := storetest.StartOf(name + "-logs"); !ok || !got.Equal(at) {
		t.Fatalf("StartOf(%q) = %s, %v", name, got, ok)
	}
	for _, other := range []string{"repository", "yoink-ci-", "yoink-ci-notatime000000"} {
		if _, ok := storetest.StartOf(other); ok {
			t.Errorf("%q was read as a run's", other)
		}
	}
}

func TestARealServiceRunSkipsWithoutItsVariables(t *testing.T) {
	t.Setenv(storetest.RealServices, "1")
	t.Setenv("YOINK_TEST_SET", "set")
	t.Setenv("YOINK_TEST_UNSET", "")
	var skipped bool
	t.Run("run", func(t *testing.T) {
		defer func() { skipped = t.Skipped() }()
		storetest.RealService(t, "YOINK_TEST_SET", "YOINK_TEST_UNSET")
	})
	if !skipped {
		t.Fatal("a run without its variables did not skip")
	}
}

func TestTheGitHubIDTokenIsAskedForTheAudience(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer request-token" || r.URL.Query().Get("audience") != "api://example" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"value":"id-token"}`))
	}))
	defer srv.Close()
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", srv.URL+"/token?api-version=2.0")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "request-token")
	if got := storetest.GitHubIDToken(t, "api://example"); got != "id-token" {
		t.Fatalf("%q", got)
	}
}
