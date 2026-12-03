package web_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/web"
)

const pointBase = "/apis/" + archive.Group + "/" + archive.Version + "/namespaces/shop/recoverypoints/orders.20261202t210139z"

// archiveAPI is the cluster's archive API as the console sees it: one point of shop/orders with two files, which dora
// may download and alice may only read. Each download answers at most perRequest bytes of the asked range, so a
// console that reads a large file must ask in ranges.
type archiveAPI struct {
	files        map[string]string
	digest       map[string]string
	perRequest   int
	laterHeaders http.Header
	mu           sync.Mutex
	asked        []string
}

func newArchiveAPI() *archiveAPI {
	a := &archiveAPI{files: map[string]string{"/point/dump": strings.Repeat("0123456789", 7), "/point/meta/database.json": `{"major":17}`},
		digest: map[string]string{}, perRequest: 16}
	for p, body := range a.files {
		a.digest[p] = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body)))
	}
	return a
}

func (a *archiveAPI) serve(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
		body, _ := io.ReadAll(r.Body)
		object, _, _ := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
		review := object.(*authorizationv1.SelfSubjectAccessReview)
		attrs := review.Spec.ResourceAttributes
		allowed := token == "dora" && attrs.Subresource == archive.DownloadSubresource && attrs.Namespace == "shop" && attrs.Resource == archive.RecoveryPointResource
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":%t}}`, allowed)
	case r.Method == http.MethodGet && r.URL.Path == pointBase:
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"apiVersion":%q,"kind":"RecoveryPoint","metadata":{"name":"orders.20261202t210139z","namespace":"shop"},
			"spec":{"dataSet":{"name":"orders","exists":false},"run":"20261202t210139z","id":"sha256:point"},
			"files":[{"path":"/point/dump","bytes":70,"sha256":%q},{"path":"/point/meta/database.json","bytes":12,"sha256":%q}]}`,
			archive.Group+"/"+archive.Version, a.digest["/point/dump"], a.digest["/point/meta/database.json"])
	case r.Method == http.MethodGet && r.URL.Path == pointBase+"/"+archive.DownloadSubresource:
		a.mu.Lock()
		a.asked = append(a.asked, token+" "+r.URL.RawQuery)
		a.mu.Unlock()
		if token != "dora" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,"message":"recoverypoints.archive.yoink-backup.org \"orders.20261202t210139z\" is forbidden: User \"alice\" cannot get resource \"recoverypoints/download\""}`)
			return
		}
		q := r.URL.Query()
		body, ok := a.files[q.Get("path")]
		digest := a.digest[q.Get("path")]
		if q.Get("path") == "" {
			body, ok, digest = "a tar of both files", true, ""
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		offset, _ := strconv.Atoi(q.Get("offset"))
		length, _ := strconv.Atoi(q.Get("length"))
		end := min(offset+min(length, a.perRequest), len(body))
		w.Header().Set("Yoink-Size", strconv.Itoa(len(body)))
		if digest != "" {
			w.Header().Set("Yoink-Digest", digest)
		}
		if offset > 0 {
			for key, values := range a.laterHeaders {
				w.Header()[key] = values
			}
		}
		_, _ = io.WriteString(w, body[min(offset, end):end])
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func pointPage(t *testing.T, h http.Handler, token string) string {
	t.Helper()
	w := request(h, http.MethodGet, "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z", token)
	if w.Code != http.StatusOK {
		t.Fatalf("the point's page for %s: %d %s", token, w.Code, w.Body.String())
	}
	return w.Body.String()
}

// The point's page offers its files' downloads, each file's and all of them as one tar, only to a person who may
// download the point; everyone else reads why, in one sentence.
func TestThePointPageOffersDownloadsOnlyToWhoMayDownload(t *testing.T) {
	a := newArchiveAPI()
	h := testConsole(t, a.serve, false, "")
	page := pointPage(t, h, "dora")
	for _, want := range []string{
		`href="/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download?path=%2Fpoint%2Fdump"`,
		`href="/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("dora's page lacks %s", want)
		}
	}
	page = pointPage(t, h, "alice")
	if strings.Contains(page, "points/20261202t210139z/download") {
		t.Fatal("alice's page offers a download")
	}
	if !strings.Contains(page, "Downloading this point&#39;s files needs the right get recoverypoints/download in namespace shop") {
		t.Fatal("alice's page does not say why she cannot download")
	}
}

func get(t *testing.T, srv *httptest.Server, path, token string) (*http.Response, string, error) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		// a download cut off before its headers
		return &http.Response{}, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp, string(body), err
}

// A download streams the file in ranges the archive API answers, with the person's own token, as an attachment of
// the file's length, and checks the whole against the file's SHA-256; the tar of all files streams the same way.
func TestTheConsoleStreamsAPointsFileInRanges(t *testing.T) {
	a := newArchiveAPI()
	srv := httptest.NewServer(testConsole(t, a.serve, false, ""))
	t.Cleanup(srv.Close)
	base := "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download"
	resp, body, err := get(t, srv, base+"?path=%2Fpoint%2Fdump", "dora")
	if err != nil || resp.StatusCode != http.StatusOK || body != a.files["/point/dump"] {
		t.Fatalf("dora's download: %d %v %q", resp.StatusCode, err, body)
	}
	if resp.Header.Get("Content-Length") != "70" || resp.Header.Get("Content-Disposition") != `attachment; filename=dump` ||
		resp.Header.Get("Content-Type") != "application/octet-stream" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("the download's headers: %v", resp.Header)
	}
	if len(a.asked) != 5 {
		t.Fatalf("the console asked %d times for 70 bytes in ranges of 16: %v", len(a.asked), a.asked)
	}
	resp, body, err = get(t, srv, base, "dora")
	if err != nil || resp.StatusCode != http.StatusOK || body != "a tar of both files" ||
		resp.Header.Get("Content-Disposition") != `attachment; filename=orders-20261202t210139z.tar` || resp.Header.Get("Content-Type") != "application/x-tar" {
		t.Fatalf("dora's tar: %d %v %q %v", resp.StatusCode, err, body, resp.Header)
	}
}

// A later range must describe the same file or tar as the range that began the download.
func TestTheConsoleStopsWhenDownloadMetadataChanges(t *testing.T) {
	for _, tt := range []struct{ name, query, header, value string }{
		{"tar grows", "", "Yoink-Size", "32"},
		{"tar loses size", "", "Yoink-Size", ""},
		{"file digest changes", "?path=%2Fpoint%2Fdump", "Yoink-Digest", "sha256:different"},
		{"file loses digest", "?path=%2Fpoint%2Fdump", "Yoink-Digest", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := newArchiveAPI()
			a.laterHeaders = make(http.Header)
			a.laterHeaders.Set(tt.header, tt.value)
			srv := httptest.NewServer(testConsole(t, a.serve, false, ""))
			t.Cleanup(srv.Close)
			url := "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download" + tt.query
			if _, body, err := get(t, srv, url, "dora"); err == nil || len(body) > a.perRequest {
				t.Fatalf("client received %d bytes, error %v", len(body), err)
			}
		})
	}
}

// The client must see an incomplete download when the digest fails, even after the response has streamed.
func TestTheConsoleDoesNotCompleteACorruptDownload(t *testing.T) {
	for _, size := range []int{0, 1, 256 << 10} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			a := newArchiveAPI()
			a.files["/point/dump"] = strings.Repeat("x", size)
			a.perRequest = 64 << 10
			srv := httptest.NewServer(testConsole(t, a.serve, false, ""))
			t.Cleanup(srv.Close)
			url := "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download?path=%2Fpoint%2Fdump"
			if _, body, err := get(t, srv, url, "dora"); err == nil || (size > 0 && len(body) >= size) {
				t.Fatalf("client received %d of %d bytes, error %v", len(body), size, err)
			}
			a.digest["/point/dump"] = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(a.files["/point/dump"])))
			if resp, body, err := get(t, srv, url, "dora"); err != nil || resp.StatusCode != http.StatusOK || body != a.files["/point/dump"] {
				t.Fatalf("verified download: HTTP %d, %d of %d bytes, error %v", resp.StatusCode, len(body), size, err)
			}
		})
	}
}

// A person the cluster does not allow gets the API server's refusal in one sentence, and the console asks with their
// own token only.
func TestTheConsoleRefusesADownloadTheClusterRefuses(t *testing.T) {
	a := newArchiveAPI()
	srv := httptest.NewServer(testConsole(t, a.serve, false, ""))
	t.Cleanup(srv.Close)
	base := "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download"
	resp, body, _ := get(t, srv, base+"?path=%2Fpoint%2Fdump", "alice")
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "cannot get resource \"recoverypoints/download\"") {
		t.Fatalf("alice's download: %d %q", resp.StatusCode, body)
	}
	if len(a.asked) != 1 || !strings.HasPrefix(a.asked[0], "alice ") {
		t.Fatalf("the console asked: %v", a.asked)
	}
	if resp, _, _ := get(t, srv, base+"?path=%2Fpoint%2Fmissing", "dora"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a missing file: %d", resp.StatusCode)
	}
	if resp, _, _ := get(t, srv, base+"?path=dump&other=1", "dora"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("an unknown query: %d", resp.StatusCode)
	}
}

func TestConsoleDownloadRejectsRepeatedPaths(t *testing.T) {
	a := newArchiveAPI()
	srv := httptest.NewServer(testConsole(t, a.serve, false, ""))
	t.Cleanup(srv.Close)
	base := "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download"
	for _, query := range []string{"path=&path=/point/dump", "path=/point/dump&path="} {
		if resp, _, _ := get(t, srv, base+"?"+query, "dora"); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s returned HTTP %d", query, resp.StatusCode)
		}
	}
	if len(a.asked) != 0 {
		t.Errorf("archive received %d ambiguous requests", len(a.asked))
	}
}

func mcpCall(t *testing.T, h http.Handler, token, body string) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	return out
}

// The MCP server lists a point's files and reads a range of one, at most its cap at once, with the caller's token:
// text comes back as text, the range's place and the file's size and SHA-256 with it; a refused caller gets an error
// result.
func TestTheMCPServerReadsAPointsFilesWithTheCallersRight(t *testing.T) {
	a := newArchiveAPI()
	a.perRequest = 1 << 30
	h := testConsole(t, a.serve, false, "")
	listed := fmt.Sprint(mcpCall(t, h, "dora", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if !strings.Contains(listed, "list_point_files") || !strings.Contains(listed, "read_point_file") {
		t.Fatalf("the tools: %s", listed)
	}
	files := mcpCall(t, h, "dora", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_point_files","arguments":{"namespace":"shop","dataSet":"orders","run":"20261202t210139z"}}}`)
	structured := files["result"].(map[string]any)["structuredContent"].(map[string]any)
	if fmt.Sprint(structured["mayDownload"]) != "true" || !strings.Contains(fmt.Sprint(structured["files"]), "/point/meta/database.json") {
		t.Fatalf("the files: %v", files)
	}
	read := mcpCall(t, h, "dora", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_point_file","arguments":{"namespace":"shop","dataSet":"orders","run":"20261202t210139z","path":"/point/dump","offset":10,"length":20}}}`)
	result := read["result"].(map[string]any)
	got := result["structuredContent"].(map[string]any)
	text := result["content"].([]any)[0].(map[string]any)["text"]
	if text != a.files["/point/dump"][10:30] || got["size"] != float64(70) || got["offset"] != float64(10) || got["bytes"] != float64(20) ||
		got["sha256"] != a.digest["/point/dump"] || got["complete"] != false {
		t.Fatalf("the range: %v", read)
	}
	// a binary range comes back as a blob
	a.files["/point/dump"] = "\xff\xfe\x00binary"
	read = mcpCall(t, h, "dora", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"read_point_file","arguments":{"namespace":"shop","dataSet":"orders","run":"20261202t210139z","path":"/point/dump"}}}`)
	resource := read["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["resource"].(map[string]any)
	if blob, _ := base64.StdEncoding.DecodeString(fmt.Sprint(resource["blob"])); string(blob) != "\xff\xfe\x00binary" {
		t.Fatalf("the binary range: %v", read)
	}
	if out := fmt.Sprint(mcpCall(t, h, "dora", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"read_point_file","arguments":{"namespace":"shop","dataSet":"orders","run":"20261202t210139z","path":"/point/dump","length":2000000}}}`)); !strings.Contains(out, "at most") {
		t.Fatalf("a range over the cap: %s", out)
	}
	refused := mcpCall(t, h, "alice", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"read_point_file","arguments":{"namespace":"shop","dataSet":"orders","run":"20261202t210139z","path":"/point/dump"}}}`)
	if r := refused["result"].(map[string]any); r["isError"] != true || !strings.Contains(fmt.Sprint(r["content"]), "recoverypoints/download") {
		t.Fatalf("alice's read: %v", refused)
	}
}

func TestMCPFileRangeProgressAndEndOfFile(t *testing.T) {
	for _, tt := range []struct {
		name, size, data    string
		offset              int64
		wantError, complete bool
	}{
		{"empty file", "0", "", 0, false, true},
		{"past EOF", "5", "", 8, false, true},
		{"short range", "8", "xy", 1, false, false},
		{"last range", "3", "xy", 1, false, true},
		{"no progress", "9", "", 2, true, false},
		{"negative size", "-1", "", 0, true, false},
		{"past file boundary", "4", "xyz", 2, true, false},
		{"past requested length", "9", "abcd", 0, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := testConsole(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != pointBase+"/"+archive.DownloadSubresource {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Yoink-Size", tt.size)
				_, _ = io.WriteString(w, tt.data)
			}, false, "")
			call := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_point_file","arguments":{"namespace":"shop","dataSet":"orders","run":"20261202t210139z","path":"/point/dump","offset":%d,"length":3}}}`, tt.offset)
			result := mcpCall(t, h, "dora", call)["result"].(map[string]any)
			if tt.wantError {
				if result["isError"] != true || result["structuredContent"] != nil {
					t.Fatalf("invalid range returned %v", result)
				}
				return
			}
			out, ok := result["structuredContent"].(map[string]any)
			if !ok || out["complete"] != tt.complete || out["bytes"] != float64(len(tt.data)) {
				t.Fatalf("file range returned %v", result)
			}
		})
	}
}

// Point tools reject arguments outside their published schemas before contacting the archive API.
func TestMCPPointFileArguments(t *testing.T) {
	a := newArchiveAPI()
	h := testConsole(t, a.serve, false, "")
	for _, tt := range []struct{ tool, extra string }{
		{"list_point_files", `"offset":0`},
		{"list_point_files", `"path":""`},
		{"list_point_files", `"length":0`},
		{"read_point_file", `"path":"/point/dump","length":0`},
		{"read_point_file", `"path":"/point/dump","length":null`},
		{"read_point_file", `"path":"/point/dump","offset":null`},
		{"read_point_file", `"Path":"/point/dump"`},
	} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{"namespace":"shop","dataSet":"orders","run":"20261202t210139z",%s}}}`, tt.tool, tt.extra)
		out := mcpCall(t, h, "dora", body)
		if rpcError, ok := out["error"].(map[string]any); !ok || rpcError["code"] != float64(-32602) {
			t.Errorf("%s with %s: expected invalid arguments, got %v", tt.tool, tt.extra, out)
		}
	}
}

// A fleet serves each cluster's MCP server below the cluster's path, with the tools that read (the status and a point's
// files) and none that starts or stops a run, which stay with a cluster's own console; a file reads with the caller's
// token from that cluster alone.
func TestAFleetServesEachClustersReadingMCPTools(t *testing.T) {
	a := newArchiveAPI()
	a.perRequest = 1 << 30
	h, err := web.NewFleet([]web.FleetCluster{fleetTarget(t, "cell", a.serve)}, web.Jobs{Enabled: true, Origin: "https://yoink.example"})
	if err != nil {
		t.Fatal(err)
	}
	call := func(token, body string) map[string]any {
		r := httptest.NewRequest(http.MethodPost, "/clusters/cell/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		return out
	}
	listed := fmt.Sprint(call("dora", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	for _, tool := range []string{"backup_status", "list_point_files", "read_point_file"} {
		if !strings.Contains(listed, tool) {
			t.Fatalf("the fleet's MCP lacks %s: %s", tool, listed)
		}
	}
	if strings.Contains(listed, "start_backup") || strings.Contains(listed, "stop_run") {
		t.Fatalf("the fleet's MCP starts runs: %s", listed)
	}
	read := call("dora", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_point_file","arguments":{"namespace":"shop","dataSet":"orders","run":"20261202t210139z","path":"/point/dump","length":10}}}`)
	if got := fmt.Sprint(read["result"]); !strings.Contains(got, a.files["/point/dump"][:10]) {
		t.Fatalf("the fleet's read: %v", read)
	}
	refused := call("alice", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_point_file","arguments":{"namespace":"shop","dataSet":"orders","run":"20261202t210139z","path":"/point/dump"}}}`)
	if r := refused["result"].(map[string]any); r["isError"] != true {
		t.Fatalf("alice's read through the fleet: %v", refused)
	}
}

func TestConsoleResumesFileDownload(t *testing.T) {
	a := newArchiveAPI()
	h := testConsole(t, a.serve, false, "")
	file := a.files["/point/dump"]
	tag := strconv.Quote(a.digest["/point/dump"])
	for _, tt := range []struct {
		span, validator, token string
		code                   int
		contentRange, body     string
	}{
		{"bytes=19-39", tag, "dora", 206, "bytes 19-39/70", file[19:40]},
		{"bytes=65-", "", "dora", 206, "bytes 65-69/70", file[65:]},
		{"bytes=-4", "", "dora", 206, "bytes 66-69/70", file[66:]},
		{"bytes=66-99999999999999999999999", "", "dora", 206, "bytes 66-69/70", file[66:]},
		{"bytes=1-2,4-5", "", "dora", 200, "", file},
		{"bytes=70-", "", "dora", 416, "bytes */70", ""},
		{"bytes=70-", "", "alice", 403, "", ""},
		{"bytes=19-", `"old"`, "dora", 200, "", file},
	} {
		req := httptest.NewRequest(http.MethodGet, "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download?path=/point/dump", nil)
		req.Header.Set("Authorization", "Bearer "+tt.token)
		req.Header.Set("Range", tt.span)
		req.Header.Set("If-Range", tt.validator)
		before := len(a.asked)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tt.code || w.Header().Get("Content-Range") != tt.contentRange || tt.body != "" && w.Body.String() != tt.body {
			t.Errorf("%s for %s: HTTP %d, Content-Range %q, body %q", tt.span, tt.token, w.Code, w.Header().Get("Content-Range"), w.Body.String())
		}
		if tt.span == "bytes=-4" {
			reads := a.asked[before:]
			if len(reads) != 2 || !strings.Contains(reads[0], "length=1&") ||
				!strings.Contains(reads[1], "length=4&offset=66&") {
				t.Errorf("suffix download read beyond its metadata probe and four-byte tail: %v", reads)
			}
		}
		if w.Code < 300 && (w.Header().Get("Accept-Ranges") != "bytes" || w.Header().Get("ETag") != tag) {
			t.Errorf("missing resume headers: %v", w.Header())
		}
	}
}

func TestConsoleResumeChecksFileIdentity(t *testing.T) {
	a := newArchiveAPI()
	a.laterHeaders = http.Header{"Yoink-Digest": {"sha256:different"}}
	h := testConsole(t, a.serve, false, "")
	req := httptest.NewRequest(http.MethodGet, "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download?path=/point/dump", nil)
	req.Header.Set("Authorization", "Bearer dora")
	req.Header.Set("Range", "bytes=-4")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway || w.Header().Get("Content-Range") != "" {
		t.Fatalf("resume after the archive changed the file digest: %d %v", w.Code, w.Header())
	}
}

func TestConsoleDownloadHEADReadsOnlyMetadataProbe(t *testing.T) {
	for _, tt := range []struct {
		query, token string
		code, size   int
	}{
		{"?path=/point/dump", "dora", 200, 70},
		{"", "dora", 200, len("a tar of both files")},
		{"?path=/point/dump", "alice", 403, 0},
	} {
		a := newArchiveAPI()
		h := testConsole(t, a.serve, false, "")
		req := httptest.NewRequest(http.MethodHead, "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download"+tt.query, nil)
		req.Header.Set("Authorization", "Bearer "+tt.token)
		req.Header.Set("Range", "bytes=-4")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tt.code || len(a.asked) != 1 || !slices.Contains(strings.Split(strings.TrimPrefix(a.asked[0], tt.token+" "), "&"), "length=1") {
			t.Fatalf("HEAD %q for %s: HTTP %d after reads %v", tt.query, tt.token, w.Code, a.asked)
		}
		if w.Code == http.StatusOK && (w.Header().Get("Content-Length") != strconv.Itoa(tt.size) || w.Body.Len() != 0 || w.Header().Get("Content-Disposition") == "") {
			t.Fatalf("HEAD %q: headers %v, %d body bytes", tt.query, w.Header(), w.Body.Len())
		}
	}
}

func TestConsoleResumeReportsArchiveRefusalBeforeStreaming(t *testing.T) {
	a := newArchiveAPI()
	h := testConsole(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "66" {
			http.Error(w, "download permission revoked", http.StatusForbidden)
			return
		}
		a.serve(w, r)
	}, false, "")
	req := httptest.NewRequest(http.MethodGet, "/clusters/cell/namespaces/shop/datasets/orders/points/20261202t210139z/download?path=/point/dump", nil)
	req.Header.Set("Authorization", "Bearer dora")
	req.Header.Set("Range", "bytes=-4")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || w.Body.String() != "download permission revoked\n" || w.Header().Get("ETag") != "" || w.Header().Get("Accept-Ranges") != "" {
		t.Fatalf("refused resume: HTTP %d, headers %v, body %q", w.Code, w.Header(), w.Body.String())
	}
}
