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
        - {name: long, type: action, actionRef: poll, with: {for: 3s}, bind: {api: targetApi}}
        - {name: later, type: action, actionRef: poll, with: {for: 2s}, bind: {api: targetApi}, when: sourceReachable}
`

// pollEngine runs /poll as a step that reads its binding as the procedures' Python readers do: the token file again
// for every request, and on a 401 of a binding with the key expires, the token file again until it changes. It asks
// the API server every 50 ms for as long as its argument says and fails on any request refused for good.
type pollEngine struct {
	fakeEngine
	mu     sync.Mutex
	tokens map[string]bool
}

func (p *pollEngine) Run(ctx context.Context, c replay.Container, _ io.Reader, stdout, _ io.Writer) (int, error) {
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
	length, err := time.ParseDuration(c.Args[0])
	if err != nil {
		return 1, err
	}
	ask := func(token string) (int, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, read("server")+"/readyz", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	for end := time.Now().Add(length); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		token := read("token")
		code, err := ask(token)
		if err != nil {
			return 1, err
		}
		if code == http.StatusUnauthorized && read("expires") != "" {
			for wait := time.Now().Add(5 * time.Second); read("token") == token && time.Now().Before(wait); {
				time.Sleep(20 * time.Millisecond)
			}
			token = read("token")
			if code, err = ask(token); err != nil {
				return 1, err
			}
		}
		if code != http.StatusOK {
			fmt.Fprintf(stdout, "the API server answered %d\n", code)
			return 1, nil
		}
		p.mu.Lock()
		p.tokens[token] = true
		p.mu.Unlock()
	}
	return 0, nil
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
		o.Bind = map[string]string{"targetApi": binding, "sourceApi": binding}
	})
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	j, _ := ReadJournal(e.Dir())
	if j.Outcome != Succeeded || j.Phases[0].Steps[1].State == "skipped" {
		t.Fatalf("the run: %s, the second step %+v", j.Outcome, j.Phases[0].Steps[1])
	}
	if len(f.tokens) < 4 {
		t.Fatalf("the steps signed in with %d tokens over 5 s of tokens lasting %s", len(f.tokens), tokenLifetime)
	}
}

// A step in a cluster gets the binding as server, ca.crt, token and expires in its Secret, never the kubeconfig, and
// the run renews the token in the Secret while the Pod runs.
func TestAStepInAClusterGetsItsTokenRenewedInItsSecret(t *testing.T) {
	srv := kubeapitest.NewServer(t)
	binding := srv.Binding(t, tokenLifetime)
	plan := strings.Replace(refreshPlan, "        - {name: later, type: action, actionRef: poll, with: {for: 2s}, bind: {api: targetApi}, when: sourceReachable}\n",
		"        - {name: there, type: action, actionRef: poll, with: {for: 1s}, bind: {api: targetApi}, where: target, namespace: checks}\n", 1)
	plan = strings.Replace(plan, "with: {for: 3s}", "with: {for: 0s}", 1)
	b := engineBundle(t, plan)
	client := fake.NewClientset()
	var created time.Time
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
	client.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		created = time.Now()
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
		if time.Since(created) > 3*time.Second {
			pod.Status.Phase = core.PodSucceeded
		}
		return true, pod, nil
	})
	f := &pollEngine{tokens: map[string]bool{}}
	e := open(t, b, t.TempDir(), &f.fakeEngine, &person{}, func(o *Options) {
		o.Engine = f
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
		t.Fatalf("the Secret held %d tokens over the Pod's 3 s", len(tokens))
	}
}
