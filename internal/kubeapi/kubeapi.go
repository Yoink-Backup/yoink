// Package kubeapi signs in to the Kubernetes API server of a binding of the format kubernetes-api. The binding is
// either static, the keys server, token and ca.crt, or the key kubeconfig: a kubeconfig whose current context's user is
// an exec credential plugin (client.authentication.k8s.io), such as an OIDC login, whose tokens may last minutes while a
// run lasts hours.
//
// The program's own clients (RESTConfig) take a kubeconfig's token from the plugin as client-go's exec provider does:
// cached, taken again when it expires and after a 401, and also ahead of its expiry, and they repeat a request the
// server refused with 401 with fresh tokens, within a bounded number of retries. A step in a container or in a cluster
// cannot run the person's plugin: it gets StepKeys, the static keys with the token of the moment and the key expires,
// and Keep rewrites them before the token expires for as long as the step runs. One token cache per kubeconfig serves
// all of them, so the plugin runs once per token, not once per client.
package kubeapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// Format is the binding format of a Kubernetes API, which a switchover plan's API bindings have.
const Format = "kubernetes-api"

// The keys of a binding of the format kubernetes-api.
const (
	ServerKey     = "server"
	TokenKey      = "token"
	CAKey         = "ca.crt"
	KubeconfigKey = "kubeconfig"
	// ExpiresKey is when the token of a step's keys expires (RFC 3339); only a kubeconfig's StepKeys carry it, and a
	// reader that is refused with 401 waits for a new token then.
	ExpiresKey = "expires"
)

const (
	// timeout bounds a request of the program's clients.
	timeout = 30 * time.Second
	// maxMargin is how long before a token's expiry at most the next one is taken; a third of its lifetime when
	// shorter.
	maxMargin = 2 * time.Minute
	// retryEvery is how often a plugin runs again that handed out the same token, or failed, while the cached one
	// still lasts.
	retryEvery = 5 * time.Second
	// pluginTimeout bounds one run of the plugin, an interactive sign-in included.
	pluginTimeout = 5 * time.Minute
	// forcedInterval bounds the frequency of refreshes triggered by 401 across all clients of a credential.
	forcedInterval = time.Second
	// maxUnauthorizedRetries bounds replay even when the plugin keeps handing out different refused tokens.
	maxUnauthorizedRetries = 3
)

// Refreshing tells whether a binding's keys are a kubeconfig, whose token changes while a run lasts.
func Refreshing(keys map[string]string) bool {
	return strings.TrimSpace(keys[KubeconfigKey]) != ""
}

// RESTConfig is a client configuration for a binding's keys: the static server, token and ca.crt, or the kubeconfig's
// current context, whose exec plugin's token is taken again before it expires and after a 401.
func RESTConfig(keys map[string]string) (*rest.Config, error) {
	if !Refreshing(keys) {
		cfg := &rest.Config{
			Host:            strings.TrimSpace(keys[ServerKey]),
			BearerToken:     strings.TrimSpace(keys[TokenKey]),
			TLSClientConfig: rest.TLSClientConfig{CAData: []byte(keys[CAKey])},
			Timeout:         timeout,
		}
		if cfg.Host == "" {
			return nil, errors.New("the binding names no server")
		}
		return cfg, nil
	}
	c, err := credentialOf(keys[KubeconfigKey])
	if err != nil {
		return nil, err
	}
	cfg := rest.CopyConfig(c.cfg)
	if c.exec != nil {
		cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper { return &bearer{c: c, next: rt} }
	}
	return cfg, nil
}

// StepKeys are a binding's keys as a step receives them: static keys as they are; for a kubeconfig the keys server,
// ca.crt and token, with the token valid now, and expires when it expires.
func StepKeys(ctx context.Context, keys map[string]string) (map[string]string, error) {
	if !Refreshing(keys) {
		return keys, nil
	}
	c, err := credentialOf(keys[KubeconfigKey])
	if err != nil {
		return nil, err
	}
	return c.stepKeys(ctx)
}

// ForStep are the keys a step receives of a binding of the format format, and how they are renewed while it runs (nil
// when they do not change): a Kubernetes API binding (Format) given as a kubeconfig becomes its StepKeys, which renew
// hands write again each time the token changes (Keep, warning on warn); any other binding is its keys as they are,
// a key named kubeconfig of another format included.
func ForStep(ctx context.Context, format string, keys map[string]string, warn io.Writer) (map[string]string, func(context.Context, func(map[string]string) error), error) {
	if format != Format || !Refreshing(keys) {
		return keys, nil, nil
	}
	step, err := StepKeys(ctx, keys)
	if err != nil {
		return nil, nil, err
	}
	issued := step[TokenKey]
	return step, func(ctx context.Context, write func(map[string]string) error) { Keep(ctx, keys, issued, warn, write) }, nil
}

// Keep hands write a kubeconfig binding's StepKeys each time its token changes, until ctx ends: a step's files or
// Secret, so that a step that outlives a token goes on with the next. A static binding's keys never change, and Keep
// returns at once. issued is the token originally handed to this step. Failed renewals are reported to warn and retried.
func Keep(ctx context.Context, keys map[string]string, issued string, warn io.Writer, write func(map[string]string) error) {
	if !Refreshing(keys) {
		return
	}
	c, err := credentialOf(keys[KubeconfigKey])
	if err != nil {
		fmt.Fprintf(warn, "the binding's token is not renewed: %v\n", err)
		return
	}
	if c.exec == nil {
		return
	}
	for ctx.Err() == nil {
		current, err := c.stepKeys(ctx)
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(warn, "the binding's token is not renewed: %v\n", err)
			}
		} else if current[TokenKey] != issued {
			if err := write(current); err != nil {
				fmt.Fprintf(warn, "the binding's renewed token is not handed on: %v\n", err)
			} else {
				issued = current[TokenKey]
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.wait()):
		}
	}
}

// credential is a kubeconfig's sign-in: its client configuration, and for an exec plugin the token cache.
type credential struct {
	cfg    *rest.Config
	server string
	ca     []byte
	exec   *clientcmdapi.ExecConfig

	mu          sync.Mutex
	token       string
	expiry      time.Time // zero: the token does not expire
	refreshAt   time.Time // when the next token is taken, ahead of the expiry
	retryAt     time.Time // when a plugin that handed out the same token or failed runs again
	forcedAt    time.Time // when a 401 last made the plugin run
	forcedToken string    // the refused token that triggered that run
}

var (
	credentialsMu sync.Mutex
	credentials   = map[[sha256.Size]byte]*credential{}
)

// credentialOf is the one credential of a kubeconfig, whose token cache every client and step of the program share.
func credentialOf(kubeconfig string) (*credential, error) {
	sum := sha256.Sum256([]byte(kubeconfig))
	credentialsMu.Lock()
	defer credentialsMu.Unlock()
	if c, ok := credentials[sum]; ok {
		return c, nil
	}
	c, err := parse([]byte(kubeconfig))
	if err != nil {
		return nil, err
	}
	credentials[sum] = c
	return c, nil
}

func parse(kubeconfig []byte) (*credential, error) {
	raw, err := clientcmd.Load(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("the binding's kubeconfig: %w", err)
	}
	cfg, err := clientcmd.NewDefaultClientConfig(*raw, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("the binding's kubeconfig: %w", err)
	}
	cfg.Timeout = timeout
	c := &credential{cfg: cfg, server: strings.TrimSpace(cfg.Host), ca: cfg.CAData}
	if len(c.ca) == 0 && cfg.CAFile != "" {
		if c.ca, err = os.ReadFile(cfg.CAFile); err != nil {
			return nil, fmt.Errorf("the binding's kubeconfig: %w", err)
		}
	}
	if cfg.ExecProvider != nil {
		c.exec = cfg.ExecProvider
		// the credential takes the plugin's tokens itself, so that the program's clients and its steps share them
		cfg.ExecProvider = nil
	}
	return c, nil
}

// stepKeys are the static keys of the credential's token now.
func (c *credential) stepKeys(ctx context.Context) (map[string]string, error) {
	if c.server == "" {
		return nil, errors.New("the binding's kubeconfig names no server")
	}
	keys := map[string]string{ServerKey: c.server, CAKey: string(c.ca)}
	if c.exec == nil {
		if c.cfg.BearerToken == "" {
			return nil, errors.New("the binding's kubeconfig signs in with neither an exec plugin nor a token, which a step cannot use")
		}
		keys[TokenKey] = c.cfg.BearerToken
		return keys, nil
	}
	token, expiry, err := c.current(ctx, "")
	if err != nil {
		return nil, err
	}
	keys[TokenKey] = token
	if !expiry.IsZero() {
		keys[ExpiresKey] = expiry.UTC().Format(time.RFC3339)
	}
	return keys, nil
}

// current is the cached token while it is valid and not due, else the plugin's. A refused token forces renewal;
// another valid cached token can be used instead. Forced plugin calls share a cooldown across clients.
func (c *credential) current(ctx context.Context, refused string) (string, time.Time, error) {
	return c.currentWith(ctx, refused, time.Now, c.run, waitForRefresh)
}

// validAt is called with c.mu held.
func (c *credential) validAt(now time.Time) bool {
	return c.token != "" && (c.expiry.IsZero() || now.Before(c.expiry))
}

// currentWith takes the clock, plugin and cooldown wait separately so the timing paths can be tested without sleeps.
func (c *credential) currentWith(ctx context.Context, refused string, clock func() time.Time,
	run func(context.Context) (string, time.Time, error), pause func(context.Context, time.Duration) error) (string, time.Time, error) {
	var now time.Time
	for {
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return "", time.Time{}, err
		}
		now = clock()
		// A different rejected token may force another refresh, but not another plugin run inside the cooldown.
		// Release the lock while waiting so other clients can use or renew the cache, then check it again.
		if refused != "" && !(c.validAt(now) && c.token != refused) && now.Before(c.forcedAt.Add(forcedInterval)) {
			if c.validAt(now) && c.token == refused && c.forcedToken == refused {
				// The plugin has already been asked for this token. Let the caller return its 401.
				token, expiry := c.token, c.expiry
				c.mu.Unlock()
				return token, expiry, nil
			}
			remaining := c.forcedAt.Add(forcedInterval).Sub(now)
			c.mu.Unlock()
			if err := pause(ctx, remaining); err != nil {
				return "", time.Time{}, err
			}
			continue
		}
		break
	}
	defer c.mu.Unlock()
	if refused != "" {
		if c.validAt(now) && c.token != refused {
			return c.token, c.expiry, nil
		}
		c.forcedAt, c.forcedToken = now, refused
	} else if c.validAt(now) && (c.expiry.IsZero() || now.Before(c.refreshAt) || now.Before(c.retryAt)) {
		return c.token, c.expiry, nil
	}

	token, expiry, err := run(ctx)
	// The plugin may have taken longer than the old token's remaining lifetime, or even the new one's.
	now = clock()
	if ctx.Err() != nil {
		return "", time.Time{}, ctx.Err()
	}
	if err == nil && (token == "" || !expiry.IsZero() && !now.Before(expiry)) {
		err = errors.New("the exec plugin handed out no usable token")
	}
	if err != nil {
		if c.validAt(now) {
			c.retryAt = now.Add(retryEvery)
			return c.token, c.expiry, nil
		}
		return "", time.Time{}, err
	}
	// Even when the token is unchanged, its expiry may have been extended by the plugin.
	unchanged := token == c.token
	c.token, c.expiry, c.retryAt, c.refreshAt = token, expiry, time.Time{}, time.Time{}
	if !expiry.IsZero() {
		c.refreshAt = expiry.Add(-min(expiry.Sub(now)/3, maxMargin))
	}
	if unchanged {
		c.retryAt = now.Add(retryEvery)
	}
	return c.token, c.expiry, nil
}

func waitForRefresh(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// wait is how long Keep sleeps until the token may change: until it is due, at most a second.
func (c *credential) wait() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.refreshAt
	if c.retryAt.After(next) {
		next = c.retryAt
	}
	return min(max(time.Until(next), 50*time.Millisecond), time.Second)
}

// pluginErr is where a plugin's standard error goes: the program's; the tests read it.
var pluginErr io.Writer = os.Stderr

// prefixed writes each line to w behind prefix, a last line without its end at flush.
type prefixed struct {
	prefix string
	w      io.Writer
	line   []byte
}

func (p *prefixed) Write(b []byte) (int, error) {
	p.line = append(p.line, b...)
	for {
		i := bytes.IndexByte(p.line, '\n')
		if i < 0 {
			return len(b), nil
		}
		if _, err := fmt.Fprintf(p.w, "%s%s\n", p.prefix, p.line[:i]); err != nil {
			return len(b), err
		}
		p.line = p.line[i+1:]
	}
}

func (p *prefixed) flush() {
	if len(p.line) > 0 {
		fmt.Fprintf(p.w, "%s%s\n", p.prefix, p.line)
		p.line = nil
	}
}

// execCredential is the plugin's answer, of client.authentication.k8s.io/v1 or v1beta1.
type execCredential struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Status     *struct {
		Token                 string     `json:"token"`
		ExpirationTimestamp   *time.Time `json:"expirationTimestamp"`
		ClientCertificateData string     `json:"clientCertificateData"`
	} `json:"status"`
}

// run runs the plugin as client-go runs it, its arguments and environment and KUBERNETES_EXEC_INFO, but never on the
// terminal: the program takes tokens while a step runs or a confirmation waits for the person's answer, so a plugin
// that read the terminal would take that answer, and its prompts would interleave with the program's. It runs as not
// interactive with no standard input, and its standard error, such as a sign-in URL, on the program's, each line
// marked as the plugin's. A plugin whose kubeconfig says it always needs the terminal is refused.
func (c *credential) run(ctx context.Context) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, pluginTimeout)
	defer cancel()
	if c.exec.InteractiveMode == clientcmdapi.AlwaysExecInteractiveMode {
		return "", time.Time{}, fmt.Errorf("the exec plugin %s needs the terminal, which a switchover's prompts use: "+
			"set its interactiveMode to IfAvailable or Never and have it sign in without the terminal (a browser or a device code), "+
			"or give the binding as a token", c.exec.Command)
	}
	spec := map[string]any{"interactive": false}
	if c.exec.ProvideClusterInfo {
		spec["cluster"] = map[string]any{"server": c.server, "certificate-authority-data": c.ca}
	}
	info, err := json.Marshal(map[string]any{"apiVersion": c.exec.APIVersion, "kind": "ExecCredential", "spec": spec})
	if err != nil {
		return "", time.Time{}, err
	}
	cmd := exec.CommandContext(ctx, c.exec.Command, c.exec.Args...)
	cmd.Env = os.Environ()
	for _, e := range c.exec.Env {
		cmd.Env = append(cmd.Env, e.Name+"="+e.Value)
	}
	cmd.Env = append(cmd.Env, "KUBERNETES_EXEC_INFO="+string(info))
	var out bytes.Buffer
	stderr := &prefixed{prefix: "exec plugin " + filepath.Base(c.exec.Command) + ": ", w: pluginErr}
	defer stderr.flush()
	cmd.Stdout, cmd.Stderr = &out, stderr
	if err := cmd.Run(); err != nil {
		return "", time.Time{}, fmt.Errorf("the exec plugin %s: %w", c.exec.Command, err)
	}
	var cred execCredential
	if err := json.Unmarshal(out.Bytes(), &cred); err != nil {
		return "", time.Time{}, fmt.Errorf("the exec plugin %s wrote no ExecCredential: %w", c.exec.Command, err)
	}
	switch {
	case cred.Kind != "ExecCredential" || cred.APIVersion != c.exec.APIVersion:
		return "", time.Time{}, fmt.Errorf("the exec plugin %s wrote %s %s, not an ExecCredential of %s", c.exec.Command, cred.APIVersion, cred.Kind, c.exec.APIVersion)
	case cred.Status == nil || cred.Status.Token == "" && cred.Status.ClientCertificateData != "":
		return "", time.Time{}, fmt.Errorf("the exec plugin %s hands out a client certificate, not a token, which steps cannot use", c.exec.Command)
	case cred.Status.Token == "":
		return "", time.Time{}, fmt.Errorf("the exec plugin %s handed out no token", c.exec.Command)
	}
	var expiry time.Time
	if cred.Status.ExpirationTimestamp != nil {
		expiry = *cred.Status.ExpirationTimestamp
	}
	return cred.Status.Token, expiry, nil
}

// bearer signs a request in with the credential's token. It repeats a request refused with 401 only with a token
// not yet tried for that request, within maxUnauthorizedRetries and the request's context, if its body is replayable.
type bearer struct {
	c interface {
		current(context.Context, string) (string, time.Time, error)
	}
	next http.RoundTripper
}

func (b *bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	token, _, err := b.c.current(ctx, "")
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	attempt := req.Clone(ctx)
	tried := map[string]bool{token: true}
	for retries := 0; ; retries++ {
		attempt.Header.Set("Authorization", "Bearer "+token)
		resp, err := b.next.RoundTrip(attempt)
		if err != nil || resp.StatusCode != http.StatusUnauthorized || retries == maxUnauthorizedRetries ||
			(req.Body != nil && req.Body != http.NoBody && req.GetBody == nil) {
			return resp, err
		}
		fresh, _, err := b.c.current(ctx, token)
		if ctx.Err() != nil {
			_ = resp.Body.Close()
			return nil, ctx.Err()
		}
		if err != nil || fresh == "" || tried[fresh] {
			// Preserve the server's 401 and its body if renewal cannot make progress.
			return resp, nil
		}
		_ = resp.Body.Close()
		attempt = req.Clone(ctx)
		if req.Body != nil && req.Body != http.NoBody {
			if attempt.Body, err = req.GetBody(); err != nil {
				return nil, err
			}
		}
		token = fresh
		tried[token] = true
	}
}
