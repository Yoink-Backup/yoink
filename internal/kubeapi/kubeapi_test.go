package kubeapi

import (
	"bytes"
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

// The program's clients of one kubeconfig share its tokens: three clients that sign in at once run the plugin once.
func TestClientsOfAKubeconfigShareItsToken(t *testing.T) {
	srv := kubeapitest.NewServer(t)
	keys := kubeconfigKeys(t, srv, time.Hour)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			cfg, err := RESTConfig(keys)
			if err == nil {
				var client kubernetes.Interface
				if client, err = kubernetes.NewForConfig(cfg); err == nil {
					_, err = client.Discovery().ServerVersion()
				}
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if srv.Tokens() != 1 {
		t.Fatalf("three clients signed in with %d tokens", srv.Tokens())
	}
}

// The program's clients of a kubeconfig binding keep working over many short tokens: none of their requests is
// refused while the plugin hands out three.
func TestClientsOfAKubeconfigOutliveItsTokens(t *testing.T) {
	srv := kubeapitest.NewServer(t)
	keys := kubeconfigKeys(t, srv, 600*time.Millisecond)
	done := make(chan struct{})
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
			for {
				if _, err := client.Discovery().ServerVersion(); err != nil {
					t.Error(err)
					return
				}
				select {
				case <-done:
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		})
	}
	kubeapitest.Until(t, "three tokens of 0.6 s", func() bool { return srv.Tokens() >= 3 })
	close(done)
	wg.Wait()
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
	// Keep runs until it handed on two tokens after the first, however long the plugin takes to hand them out
	ctx, cancel := context.WithTimeout(context.Background(), kubeapitest.Patience)
	defer cancel()
	tokens := map[string]bool{step[TokenKey]: true}
	Keep(ctx, keys, step[TokenKey], os.Stderr, func(k map[string]string) error {
		if !kubeapitest.Valid(k[TokenKey], time.Now()) {
			t.Errorf("Keep handed on an expired token")
		}
		if tokens[k[TokenKey]] = true; len(tokens) >= 3 {
			cancel()
		}
		return nil
	})
	if len(tokens) < 3 {
		t.Fatalf("Keep handed on %d tokens of 0.6 s in %s", len(tokens), kubeapitest.Patience)
	}
	static := map[string]string{ServerKey: "https://api.example.com", TokenKey: "t"}
	if got, _ := StepKeys(context.Background(), static); got[TokenKey] != "t" || len(got) != 2 {
		t.Fatalf("static step keys %v", got)
	}
	Keep(context.Background(), static, static[TokenKey], os.Stderr, func(map[string]string) error { t.Error("a static binding changed"); return nil })
}

// A kubeconfig's plugin never shares the terminal with the program: a token is taken while a step runs or a
// confirmation waits, so a plugin that read the terminal would take the person's answer, and its own prompts would
// interleave with the program's. It runs as not interactive, with no standard input, even when it may use the
// terminal; a plugin that always needs the terminal is refused with what to do. Its standard error, such as a
// sign-in URL, reaches the person marked as the plugin's.
func TestAPluginNeverGetsTheTerminal(t *testing.T) {
	stdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString("the person's answer to a confirmation\n"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = stdin })

	srv := kubeapitest.NewServer(t)
	dir := t.TempDir()
	keys := map[string]string{KubeconfigKey: srv.InteractiveKubeconfig(t, time.Minute, dir)}
	var stderr bytes.Buffer
	pluginErr = &stderr
	t.Cleanup(func() { pluginErr = os.Stderr })
	if _, err := StepKeys(context.Background(), keys); err != nil {
		t.Fatal(err)
	}
	if want := "exec plugin " + filepath.Base(os.Args[0]) + ": signed in\n"; stderr.String() != want {
		t.Errorf("the plugin's standard error %q, want %q", stderr.String(), want)
	}
	info, err := os.ReadFile(filepath.Join(dir, "info-1"))
	if err != nil {
		t.Fatal(err)
	}
	read, _ := os.ReadFile(filepath.Join(dir, "stdin-1"))
	if !strings.Contains(string(info), `"interactive":false`) || len(read) != 0 {
		t.Fatalf("the plugin got %s and read %q", info, read)
	}
	always := map[string]string{KubeconfigKey: strings.Replace(srv.InteractiveKubeconfig(t, time.Minute, t.TempDir()), "interactiveMode: IfAvailable", "interactiveMode: Always", 1)}
	if _, err := StepKeys(context.Background(), always); err == nil || !strings.Contains(err.Error(), "needs the terminal, which the program's own output uses") {
		t.Fatalf("a plugin that always needs the terminal: %v", err)
	}
}

func TestStepReceivesTokenRenewedBetweenPreparationAndStartup(t *testing.T) {
	keys := kubeconfigKeys(t, kubeapitest.NewServer(t), time.Hour)
	step, renew, err := ForStep(t.Context(), Format, keys, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	// A second client of the same kubeconfig refreshes the credential before the step starts.
	c, err := credentialOf(keys[KubeconfigKey])
	if err != nil {
		t.Fatal(err)
	}
	want, _, err := c.current(t.Context(), step[TokenKey])
	if err != nil || want == step[TokenKey] {
		t.Fatalf("shared credential did not rotate: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var published string
	renew(ctx, func(next map[string]string) error {
		published = next[TokenKey]
		cancel()
		return nil
	})
	if published != want {
		t.Fatal("step missed the credential obtained before its renewal loop started")
	}
}
