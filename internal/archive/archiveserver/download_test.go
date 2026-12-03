package archiveserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/archive/archivetest"
	"github.com/Yoink-Backup/yoink/internal/broker"

	genericapiserver "k8s.io/apiserver/pkg/server"
	restclient "k8s.io/client-go/rest"
)

// keyHolder stands in for the broker: it answers a download with the range of its content and records what it was
// asked, or refuses with refuse.
type keyHolder struct {
	mu      sync.Mutex
	asked   []broker.DownloadRequest
	content string
	refuse  error
}

func (k *keyHolder) Download(_ context.Context, in broker.DownloadRequest) (*http.Response, error) {
	k.mu.Lock()
	k.asked = append(k.asked, in)
	k.mu.Unlock()
	if k.refuse != nil {
		return nil, k.refuse
	}
	body := k.content[min(int(in.Offset), len(k.content)):]
	rec := httptest.NewRecorder()
	rec.Header().Set(broker.SizeHeader, "11")
	rec.Header().Set(broker.DigestHeader, "sha256:abc")
	rec.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.WriteString(rec, body)
	return rec.Result(), nil
}

func downloadServer(t *testing.T, k *keyHolder) *httptest.Server {
	t.Helper()
	store, _ := archivetest.Store(t)
	points, _, _ := archivetest.Points(t)
	generic := genericapiserver.NewRecommendedConfig(Codecs)
	generic.ExternalAddress = "127.0.0.1:443"
	generic.LoopbackClientConfig = &restclient.Config{}
	server, err := NewServer(generic, Config{Store: store, Points: points, Downloads: k, Authenticator: people, Authorizer: rights})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.Handler)
	t.Cleanup(srv.Close)
	return srv
}

const pointPath = "/apis/" + archive.Group + "/" + archive.Version + "/namespaces/shop/recoverypoints/orders.20261202t210139z/" + archive.DownloadSubresource

// A person the cluster allows to get recoverypoints/download downloads a point's file through the API server: the
// archive API hands the broker the person as the API server authenticated them and streams its answer.
func TestAPermittedPersonDownloadsThroughTheArchiveAPI(t *testing.T) {
	k := &keyHolder{content: "hello world"}
	srv := downloadServer(t, k)
	resp, body := call(t, srv, "dora", http.MethodGet, pointPath+"?path=%2Fpoint%2Fdump&offset=6&length=5", "", "")
	if resp.StatusCode != http.StatusOK || body != "world" || resp.Header.Get(broker.SizeHeader) != "11" || resp.Header.Get(broker.DigestHeader) != "sha256:abc" {
		t.Fatalf("dora's download: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if len(k.asked) != 1 {
		t.Fatalf("the broker was asked %d times", len(k.asked))
	}
	got := k.asked[0]
	if got.User.Name != "dora" || len(got.User.Groups) != 1 || got.Namespace != "shop" || got.DataSet != "orders" || got.Run != "20261202t210139z" ||
		got.Path != "/point/dump" || got.Offset != 6 || got.Length != 5 {
		t.Fatalf("the broker was asked: %+v", got)
	}
}

func TestArchiveDownloadRejectsRepeatedOptions(t *testing.T) {
	k := &keyHolder{content: "hello world"}
	srv := downloadServer(t, k)
	for _, query := range []string{"path=&path=/point/dump", "offset=0&offset=2", "length=5&length=1"} {
		if resp, _ := call(t, srv, "dora", http.MethodGet, pointPath+"?"+query, "", ""); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s returned HTTP %d", query, resp.StatusCode)
		}
	}
	if len(k.asked) != 0 {
		t.Errorf("broker received %d ambiguous requests", len(k.asked))
	}
}

// Reading a point is not downloading it: a person who may get recoverypoints but not their download, one who may
// download in another namespace only, and one the broker refuses, get no byte.
func TestTheArchiveAPIRefusesADownloadTheClusterDoesNotAllow(t *testing.T) {
	k := &keyHolder{content: "hello world"}
	srv := downloadServer(t, k)
	if resp, body := call(t, srv, "alice", http.MethodGet, strings.Replace(pointPath, "/recoverypoints/orders.20261202t210139z/download", "/recoverypoints/orders.20261202t210139z", 1), "", ""); resp.StatusCode == http.StatusForbidden {
		t.Fatalf("alice reads the point: %d %s", resp.StatusCode, body)
	}
	if resp, _ := call(t, srv, "alice", http.MethodGet, pointPath, "", ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("alice, who may read points, downloads: %d", resp.StatusCode)
	}
	if resp, _ := call(t, srv, "dora", http.MethodGet, strings.Replace(pointPath, "/namespaces/shop/", "/namespaces/payments/", 1), "", ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("dora downloads in another namespace: %d", resp.StatusCode)
	}
	if len(k.asked) != 0 {
		t.Fatalf("the broker was asked for a refused download: %+v", k.asked)
	}
	k.refuse = &broker.DownloadError{Status: http.StatusForbidden, Message: "dora may not"}
	if resp, body := call(t, srv, "dora", http.MethodGet, pointPath, "", ""); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "dora may not") {
		t.Fatalf("the broker's refusal: %d %s", resp.StatusCode, body)
	}
	k.refuse = &broker.DownloadError{Status: http.StatusNotFound, Message: "no file"}
	if resp, _ := call(t, srv, "dora", http.MethodGet, pointPath+"?path=%2Fpoint%2Fmissing", "", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a missing file: %d", resp.StatusCode)
	}
	if resp, _ := call(t, srv, "dora", http.MethodGet, pointPath+"?offset=-1", "", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a negative offset: %d", resp.StatusCode)
	}
}
