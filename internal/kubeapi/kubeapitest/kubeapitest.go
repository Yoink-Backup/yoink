// Package kubeapitest is a Kubernetes API server whose tokens expire and an exec credential plugin that hands out a
// new short-lived token on every call, for the tests of what signs in with a kubeconfig binding of the format
// kubernetes-api. The plugin is the test binary itself: a test package's TestMain calls Main.
package kubeapitest

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The plugin's environment: the directory it counts its calls in, and how long its tokens last in milliseconds.
const (
	dirEnv      = "YOINK_TEST_EXEC_PLUGIN_DIR"
	lifetimeEnv = "YOINK_TEST_EXEC_PLUGIN_LIFETIME_MS"
	// stdinEnv has the plugin record its KUBERNETES_EXEC_INFO and what it read on its standard input
	stdinEnv = "YOINK_TEST_EXEC_PLUGIN_STDIN"
)

// Main runs the test binary as the exec credential plugin when a kubeconfig of Kubeconfig started it, and the tests
// otherwise.
func Main(m interface{ Run() int }) {
	if dir := os.Getenv(dirEnv); dir != "" {
		os.Exit(plugin(dir))
	}
	os.Exit(m.Run())
}

// plugin writes an ExecCredential of client.authentication.k8s.io/v1 with the token tok-<call>-<expiry in Unix ms>.
func plugin(dir string) int {
	lifetime, err := strconv.Atoi(os.Getenv(lifetimeEnv))
	if err != nil {
		fmt.Fprintln(os.Stderr, "no lifetime")
		return 1
	}
	if !strings.Contains(os.Getenv("KUBERNETES_EXEC_INFO"), `"kind":"ExecCredential"`) {
		fmt.Fprintln(os.Stderr, "no KUBERNETES_EXEC_INFO")
		return 1
	}
	n := 1
	for ; ; n++ {
		f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("call-%d", n)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			break
		}
		if !os.IsExist(err) {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if os.Getenv(stdinEnv) != "" {
		// what an OIDC login prints before it opens a browser
		fmt.Fprint(os.Stderr, "signed in")
		read, _ := io.ReadAll(os.Stdin)
		for name, content := range map[string]string{"info": os.Getenv("KUBERNETES_EXEC_INFO"), "stdin": string(read)} {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d", name, n)), []byte(content), 0o600); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
	}
	expiry := time.Now().Add(time.Duration(lifetime) * time.Millisecond)
	out := map[string]any{
		"apiVersion": "client.authentication.k8s.io/v1", "kind": "ExecCredential",
		"status": map[string]any{
			"token":               fmt.Sprintf("tok-%d-%d", n, expiry.UnixMilli()),
			"expirationTimestamp": expiry.UTC().Format(time.RFC3339Nano),
		},
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		return 1
	}
	return 0
}

// Server is an API server that accepts a plugin token until its expiry, and answers 401 after it.
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	accepted map[string]int
	rejected int
	// Handle answers an accepted request; nil answers /readyz and /version only.
	Handle http.HandlerFunc
}

// NewServer starts a TLS API server, stopped with the test.
func NewServer(t *testing.T) *Server {
	t.Helper()
	s := &Server{accepted: map[string]int{}}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !Valid(token, time.Now()) {
		s.mu.Lock()
		s.rejected++
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"Unauthorized","reason":"Unauthorized","code":401}`))
		return
	}
	s.mu.Lock()
	s.accepted[token]++
	s.mu.Unlock()
	if s.Handle != nil {
		s.Handle(w, r)
		return
	}
	switch r.URL.Path {
	case "/readyz":
		_, _ = w.Write([]byte("ok"))
	case "/version":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"37","gitVersion":"v1.37.0"}`))
	default:
		http.NotFound(w, r)
	}
}

// Valid tells whether a plugin token has not expired at now.
func Valid(token string, now time.Time) bool {
	parts := strings.Split(token, "-")
	if len(parts) != 3 || parts[0] != "tok" {
		return false
	}
	ms, err := strconv.ParseInt(parts[2], 10, 64)
	return err == nil && now.Before(time.UnixMilli(ms))
}

// Tokens are the distinct tokens the server accepted; Rejected how many requests it refused.
func (s *Server) Tokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.accepted)
}

// Rejected is how many requests the server refused.
func (s *Server) Rejected() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejected
}

// CA is the server's certificate in PEM.
func (s *Server) CA() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
}

// Kubeconfig is a kubeconfig for the server whose user is the plugin, handing out tokens that last lifetime.
func (s *Server) Kubeconfig(t *testing.T, lifetime time.Duration) string {
	t.Helper()
	return s.kubeconfig(t, lifetime, t.TempDir(), "Never", "")
}

// InteractiveKubeconfig is a Kubeconfig whose plugin may use the terminal when there is one (interactiveMode
// IfAvailable), as an OIDC login's does, and records in dir, for its nth call, the KUBERNETES_EXEC_INFO it got
// (info-<n>) and what it read on its standard input (stdin-<n>).
func (s *Server) InteractiveKubeconfig(t *testing.T, lifetime time.Duration, dir string) string {
	t.Helper()
	return s.kubeconfig(t, lifetime, dir, "IfAvailable", "1")
}

func (s *Server) kubeconfig(t *testing.T, lifetime time.Duration, dir, mode, stdin string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ca := strings.TrimSpace(string(s.CA()))
	return fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: test
clusters:
  - name: test
    cluster:
      server: %s
      certificate-authority-data: %s
contexts:
  - name: test
    context: {cluster: test, user: person}
users:
  - name: person
    user:
      exec:
        apiVersion: client.authentication.k8s.io/v1
        command: %s
        interactiveMode: %s
        env:
          - {name: %s, value: %q}
          - {name: %s, value: "%d"}
          - {name: %s, value: %q}
          # the race detector's default sleeps a second before a test binary exits, longer than a token lasts
          - {name: GORACE, value: atexit_sleep_ms=0}
`, s.URL, b64(ca), self, mode, dirEnv, dir, lifetimeEnv, lifetime.Milliseconds(), stdinEnv, stdin)
}

// Binding is a binding directory holding only the key kubeconfig.
func (s *Server) Binding(t *testing.T, lifetime time.Duration) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubeconfig"), []byte(s.Kubeconfig(t, lifetime)), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// Patience is how long a test waits for the renewals it expects. The plugin is the test binary run again, which takes
// from milliseconds to over a second to start on a busy machine (the race detector, parallel packages): as long as a
// short token lasts. A test therefore waits for a number of renewals, never counts the renewals of a fixed time.
const Patience = time.Minute

// Until waits until done holds, looking every 20 ms, and fails the test naming what it waited for after Patience.
func Until(t testing.TB, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(Patience); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited %s for %s", Patience, what)
		}
	}
}
