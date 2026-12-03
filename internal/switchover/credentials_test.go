package switchover

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/kubeapi/kubeapitest"
	"github.com/Yoink-Backup/yoink/internal/replay"
)

// tokenLifetime is how long the fake plugin's tokens last: each step below outlives several.
const tokenLifetime = time.Second

const refreshPlan = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupRuntime
metadata: {name: shell}
spec:
  image:
    platform: linux/amd64
    digest: sha256:0000000000000000000000000000000000000000000000000000000000000002
    sources: [{registry: docker.io/library/busybox}]
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBindingFormat
metadata: {name: kubernetes-api}
spec: {}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: poll}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  parameters:
    for: {type: string}
  bindings:
    api: {formatRef: kubernetes-api}
  run: {exec: [/poll, '$(parameters.for)']}
  idempotent: true
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverPlan
metadata: {name: refresh}
spec:
  mode: fresh
  source: {cluster: a, apiBinding: sourceApi}
  target: {cluster: b, apiBinding: targetApi}
  repositories: [{site: s, bucket: region-a/b}]
  bindings:
    - {name: sourceApi, formatRef: kubernetes-api}
    - {name: targetApi, formatRef: kubernetes-api}
  phases:
    provision:
      steps:
        - {name: long, type: action, actionRef: poll, with: {for: "3"}, bind: {api: targetApi}}
        - {name: later, type: action, actionRef: poll, with: {for: "2"}, bind: {api: targetApi}, when: sourceReachable}
`

// pollEngine runs /poll as a step that reads its binding as the procedures' Python readers do: the token file again
// for every request, and on a 401 of a binding with the key expires, the token file again until it changes. It asks
// the API server every 50 ms until it signed in with as many tokens as its argument says, so that it outlives that
// many, however long the plugin takes to hand them out, and fails on any request refused for good.
type pollEngine struct {
	fakeEngine
	mu     sync.Mutex
	tokens map[string]bool
}

func (p *pollEngine) Run(ctx context.Context, c replay.Container, _ io.Reader, _, stderr io.Writer) (int, error) {
	if c.Entrypoint != "/poll" {
		return 127, fmt.Errorf("no program %s", c.Entrypoint)
	}
	var dir string
	for _, m := range c.Mounts {
		if m.Target == "/bindings/api" {
			dir = m.Source
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "kubeconfig")); err == nil {
		return 1, errors.New("the step got the kubeconfig, whose plugin it cannot run")
	}
	read := func(k string) string { b, _ := os.ReadFile(filepath.Join(dir, k)); return strings.TrimSpace(string(b)) }
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(read("ca.crt"))) {
		return 1, errors.New("no ca.crt")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	defer client.CloseIdleConnections()
	want, err := strconv.Atoi(c.Args[0])
	if err != nil {
		return 1, err
	}
	ctx, cancel := context.WithTimeout(ctx, kubeapitest.Patience)
	defer cancel()
	ask := func(token string) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, read("server")+"/readyz", nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	used := map[string]bool{}
	for len(used) < want {
		token, code, err := pollCredential(ctx, read, ask)
		if err != nil {
			return 1, fmt.Errorf("signed in with %d of %d tokens: %w", len(used), want, err)
		}
		if code != http.StatusOK {
			fmt.Fprintf(stderr, "the API server answered %d\n", code)
			return 1, nil
		}
		used[token] = true
		p.mu.Lock()
		p.tokens[token] = true
		p.mu.Unlock()
		if len(used) < want {
			select {
			case <-ctx.Done():
				return 1, fmt.Errorf("signed in with %d of %d tokens: %w", len(used), want, ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	return 0, nil
}

// pollCredential retries a 401 only with a different token of an expiring binding, within the step's deadline.
func pollCredential(ctx context.Context, read func(string) string, ask func(string) (int, error)) (string, int, error) {
	token := read("token")
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		code, err := ask(token)
		if err != nil || code != http.StatusUnauthorized || read("expires") == "" {
			return token, code, err
		}
		for {
			if err := ctx.Err(); err != nil {
				return "", 0, err
			}
			if next := read("token"); next != "" && next != token {
				token = next
				break
			}
			select {
			case <-ctx.Done():
				return "", 0, ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
}

// The first replacement may already be refused too. The server's replies advance the token file, not a clock.
func TestPollCredentialRetriesSuccessiveRenewals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expires string
		codes   []int
		want    int
		cancel  bool
	}{
		{"two renewals", "yes", []int{401, 401, 200}, 200, false},
		{"static", "", []int{401}, 401, false},
		{"forbidden", "yes", []int{403}, 403, false},
		{"canceled", "yes", []int{401}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			token, calls := "token-0", 0
			read := func(key string) string {
				if key == "expires" {
					return tc.expires
				}
				return token
			}
			ask := func(got string) (int, error) {
				if calls >= len(tc.codes) || got != fmt.Sprintf("token-%d", calls) {
					t.Fatalf("unexpected request %d", calls+1)
				}
				code := tc.codes[calls]
				calls++
				if tc.cancel {
					cancel()
				} else if code == http.StatusUnauthorized {
					token = fmt.Sprintf("token-%d", calls)
				}
				return code, nil
			}
			got, code, err := pollCredential(ctx, read, ask)
			if tc.cancel {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation, got %v", err)
				}
			} else if err != nil || code != tc.want || got != fmt.Sprintf("token-%d", len(tc.codes)-1) {
				t.Fatalf("status %d, error %v", code, err)
			}
			if calls != len(tc.codes) {
				t.Fatalf("made %d requests, want %d", calls, len(tc.codes))
			}
		})
	}
}

// A binding given as a kubeconfig whose user is an exec credential plugin serves a run that outlives its tokens: a
// step in a container gets server, ca.crt and a token the run rewrites before it expires, for as long as the step
// runs, and the probe of the source's API server signs in with a fresh one too.
func TestAKubeconfigBindingOutlivesItsShortTokens(t *testing.T) {
	srv := kubeapitest.NewServer(t)
	binding := srv.Binding(t, tokenLifetime)
	b := engineBundle(t, refreshPlan)
	f := &pollEngine{tokens: map[string]bool{}}
	e := open(t, b, t.TempDir(), &f.fakeEngine, &person{}, func(o *Options) {
		o.Engine = f
		o.Err = t.Output()
		o.Bind = map[string]string{"targetApi": binding, "sourceApi": binding}
	})
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	j, _ := ReadJournal(e.Dir())
	if j.Outcome != Succeeded || j.Phases[0].Steps[1].State == "skipped" {
		t.Fatalf("the run: %s, the second step %+v", j.Outcome, j.Phases[0].Steps[1])
	}
	// the first step outlives three tokens, the second two, the first of them the first step's last
	if len(f.tokens) < 4 {
		t.Fatalf("the steps signed in with %d tokens lasting %s", len(f.tokens), tokenLifetime)
	}
}

// A step in a cluster gets the binding as server, ca.crt, token and expires in its Secret, never the kubeconfig, and
// the run renews the token in the Secret while the Pod runs: the Pod runs until its Secret got two renewed tokens.
func TestAStepInAClusterGetsItsTokenRenewedInItsSecret(t *testing.T) {
	srv := kubeapitest.NewServer(t)
	binding := srv.Binding(t, tokenLifetime)
	later := "        - {name: later, type: action, actionRef: poll, with: {for: \"2\"}, bind: {api: targetApi}, when: sourceReachable}\n"
	if !strings.Contains(refreshPlan, later) {
		t.Fatal("the plan has no step later to replace")
	}
	plan := strings.Replace(refreshPlan, later,
		"        - {name: there, type: action, actionRef: poll, with: {for: \"1\"}, bind: {api: targetApi}, where: target, namespace: checks}\n", 1)
	plan = strings.Replace(plan, `with: {for: "3"}`, `with: {for: "0"}`, 1)
	b := engineBundle(t, plan)
	client := fake.NewClientset()
	deadline := time.Now().Add(kubeapitest.Patience)
	var mu sync.Mutex
	tokens := map[string]bool{}
	seen := func(data map[string][]byte) {
		mu.Lock()
		defer mu.Unlock()
		if tok := string(data["api.token"]); tok != "" {
			tokens[tok] = true
		}
	}
	client.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		s := a.(k8stesting.CreateAction).GetObject().(*core.Secret)
		for _, k := range []string{"api.server", "api.ca.crt", "api.token", "api.expires"} {
			if len(s.Data[k]) == 0 {
				return true, nil, fmt.Errorf("the Secret lacks %s", k)
			}
		}
		if _, ok := s.Data["api.kubeconfig"]; ok {
			return true, nil, errors.New("the Secret holds the kubeconfig")
		}
		seen(s.Data)
		return false, nil, nil
	})
	client.PrependReactor("patch", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		var patch struct {
			Data map[string][]byte `json:"data"`
		}
		if err := json.Unmarshal(a.(k8stesting.PatchAction).GetPatch(), &patch); err != nil {
			return true, nil, err
		}
		seen(patch.Data)
		return false, nil, nil
	})
	client.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		get, ok := a.(k8stesting.GetAction)
		if !ok { // the Pod's log
			return false, nil, nil
		}
		pod := &core.Pod{}
		pod.Name, pod.Namespace = get.GetName(), "checks"
		pod.Status.Phase = core.PodRunning
		mu.Lock()
		defer mu.Unlock()
		if len(tokens) >= 3 || time.Now().After(deadline) {
			pod.Status.Phase = core.PodSucceeded
		}
		return true, pod, nil
	})
	f := &pollEngine{tokens: map[string]bool{}}
	e := open(t, b, t.TempDir(), &f.fakeEngine, &person{}, func(o *Options) {
		o.Engine = f
		o.Err = t.Output()
		o.Bind = map[string]string{"targetApi": binding, "sourceApi": binding}
		o.Clusters = func(map[string]string) (kubernetes.Interface, error) { return client, nil }
		o.PollInterval = 100 * time.Millisecond
	})
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(tokens) < 3 {
		t.Fatalf("the Secret held %d tokens while its Pod ran for %s", len(tokens), kubeapitest.Patience)
	}
}
