package kubeapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/kubeapi/kubeapitest"
)

func TestMain(m *testing.M) { kubeapitest.Main(m) }

func kubeconfigKeys(t *testing.T, srv *kubeapitest.Server, lifetime time.Duration) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(srv.Binding(t, lifetime), KubeconfigKey))
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{KubeconfigKey: string(raw)}
}

// The program's clients of a kubeconfig binding keep working over many short tokens, and every client of one
// kubeconfig shares its tokens: none of their requests is refused.
func TestClientsOfAKubeconfigOutliveItsTokens(t *testing.T) {
	srv := kubeapitest.NewServer(t)
	keys := kubeconfigKeys(t, srv, 600*time.Millisecond)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			cfg, err := RESTConfig(keys)
			if err != nil {
				t.Error(err)
				return
			}
			client, err := kubernetes.NewForConfig(cfg)
			if err != nil {
				t.Error(err)
				return
			}
			for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				if _, err := client.Discovery().ServerVersion(); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if srv.Tokens() < 3 || srv.Tokens() > 6 {
		t.Fatalf("the clients signed in with %d tokens of 0.6 s over 2 s", srv.Tokens())
	}
}

// A request the server refuses with 401 is sent again once with the next token: a server whose clock runs ahead.
func TestARefusedRequestIsSentAgainWithTheNextToken(t *testing.T) {
	srv := kubeapitest.NewServer(t)
	keys := kubeconfigKeys(t, srv, time.Hour)
	cfg, err := RESTConfig(keys)
	if err != nil {
		t.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Discovery().ServerVersion(); err != nil {
		t.Fatal(err)
	}
	c, _ := credentialOf(keys[KubeconfigKey])
	c.mu.Lock()
	c.token = "tok-0-0" // a token the server holds expired, which the cache still trusts
	c.mu.Unlock()
	if _, err := client.Discovery().ServerVersion(); err != nil {
		t.Fatalf("the request refused with 401 was not sent again: %v", err)
	}
	if srv.Rejected() != 1 {
		t.Fatalf("%d requests refused", srv.Rejected())
	}
}

// A step's keys of a kubeconfig are the static form with the token's expiry; Keep hands on each new token.
func TestStepKeysAreStaticAndKeepRenewsThem(t *testing.T) {
	srv := kubeapitest.NewServer(t)
	keys := kubeconfigKeys(t, srv, 600*time.Millisecond)
	step, err := StepKeys(context.Background(), keys)
	if err != nil {
		t.Fatal(err)
	}
	if step[ServerKey] != srv.URL || strings.TrimSpace(step[CAKey]) != strings.TrimSpace(string(srv.CA())) || !kubeapitest.Valid(step[TokenKey], time.Now()) || step[ExpiresKey] == "" {
		t.Fatalf("step keys %v", step)
	}
	if _, ok := step[KubeconfigKey]; ok {
		t.Fatal("a step gets the kubeconfig")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tokens := map[string]bool{step[TokenKey]: true}
	Keep(ctx, keys, os.Stderr, func(k map[string]string) error {
		if !kubeapitest.Valid(k[TokenKey], time.Now()) {
			t.Errorf("Keep handed on an expired token")
		}
		tokens[k[TokenKey]] = true
		return nil
	})
	if len(tokens) < 3 {
		t.Fatalf("Keep handed on %d tokens of 0.6 s over 2 s", len(tokens))
	}
	static := map[string]string{ServerKey: "https://api.example.com", TokenKey: "t"}
	if got, _ := StepKeys(context.Background(), static); got[TokenKey] != "t" || len(got) != 2 {
		t.Fatalf("static step keys %v", got)
	}
	Keep(context.Background(), static, os.Stderr, func(map[string]string) error { t.Error("a static binding changed"); return nil })
}
