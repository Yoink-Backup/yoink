package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/isolation"
)

func dropAll(ctx context.Context, _, _ string) (net.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type isolationRun struct {
	args             []string
	env              map[string]string
	resolvConf, term string
}

func newIsolationRun(t *testing.T) *isolationRun {
	dir := t.TempDir()
	r := &isolationRun{resolvConf: filepath.Join(dir, "resolv.conf"), term: filepath.Join(dir, "termination-log"),
		env: map[string]string{"KUBERNETES_SERVICE_HOST": "192.0.2.1", "KUBERNETES_SERVICE_PORT": "443"}}
	if err := os.WriteFile(r.resolvConf, []byte("nameserver 192.0.2.10\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.args = []string{"--endpoint", "cloud-api=192.0.2.20:443", "--endpoint", "storage=192.0.2.30:443", "--endpoint", "storage=[2001:db8::30]:443", "--dns", "192.0.2.11:53",
		"--resolv-conf", r.resolvConf, "--token", filepath.Join(dir, "token"), "--termination-log", r.term, "--timeout", "50ms"}
	return r
}

func (r *isolationRun) run(t *testing.T, dial func(context.Context, string, string) (net.Conn, error)) (isolation.Report, string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runIsolationCheck(t.Context(), r.args, &out, func(k string) string { return r.env[k] }, dial)
	message, readErr := os.ReadFile(r.term)
	if readErr != nil {
		t.Fatalf("no termination message: %v", readErr)
	}
	if strings.TrimSpace(out.String()) != string(message) {
		t.Fatalf("stdout %q and the termination message %q differ", out.String(), message)
	}
	var report isolation.Report
	if err := json.Unmarshal(message, &report); err != nil {
		t.Fatal(err)
	}
	return report, string(message), err
}

// isolation-check tries the addresses it is given, resolv.conf's nameserver and the API server the kubelet names, and
// reports them in one JSON document on stdout and in the termination message; it succeeds only when it reached none.
func TestIsolationCheckReportsEveryAddressAndPassesWhenNoneIsReached(t *testing.T) {
	r := newIsolationRun(t)
	report, message, err := r.run(t, dropAll)
	if err != nil || !report.Isolated {
		t.Fatalf("isolated target: %v %s", err, message)
	}
	var tried []string
	for _, c := range report.Checks {
		tried = append(tried, c.Name+" "+c.Address)
	}
	for _, want := range []string{"dns-udp 192.0.2.11:53", "dns-udp 192.0.2.10:53", "dns-tcp 192.0.2.10:53", "api-server 192.0.2.1:443",
		"cloud-api 192.0.2.20:443", "storage 192.0.2.30:443", "storage [2001:db8::30]:443", "service-account-token "} {
		if !slices.Contains(tried, want) {
			t.Errorf("did not try %s: %v", want, tried)
		}
	}
}

// A reachable address fails the check, and its report says which.
func TestIsolationCheckFailsWhenAnAddressIsReached(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	r := newIsolationRun(t)
	r.env["KUBERNETES_SERVICE_HOST"], r.env["KUBERNETES_SERVICE_PORT"], _ = net.SplitHostPort(ln.Addr().String())
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == ln.Addr().String() {
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}
		return dropAll(ctx, network, address)
	}
	report, message, err := r.run(t, dial)
	if err == nil || report.Isolated || !strings.Contains(message, `{"name":"api-server","address":"`+ln.Addr().String()+`","result":"reached"}`) {
		t.Fatalf("reached the API server: %v %s", err, message)
	}
}

// Without an endpoint, or with one that is no <name>=<host:port> of a valid check name, the command refuses to run
// rather than to prove isolation from nothing.
func TestIsolationCheckNeedsItsEndpoints(t *testing.T) {
	for _, args := range [][]string{
		{"--timeout", "50ms"},
		{"--endpoint", "storage"},
		{"--endpoint", "storage=192.0.2.30"},
		{"--endpoint", "=192.0.2.30:443"},
		{"--endpoint", "Storage=192.0.2.30:443"},
		{"--endpoint", "api-server=192.0.2.30:443"},
		{"--endpoint", "service-account-token=192.0.2.30:443"},
	} {
		if err := runIsolationCheck(t.Context(), args, &bytes.Buffer{}, func(string) string { return "" }, dropAll); err == nil {
			t.Errorf("ran with %q", args)
		}
	}
}

// The coordinator's targets must not reach the API server it talks to, nor the endpoints its --isolation-probe flags
// name, in the order given.
func TestTheCoordinatorsTargetsMustNotReachItsAPIServerOrItsProbes(t *testing.T) {
	probes, err := isolationProbes([]string{"cloud-api=api.provider.example:443", "storage=s3.region.example:9000", "storage=[2001:db8::30]:443"})
	if err != nil {
		t.Fatal(err)
	}
	got := targetIsolation("https://10.32.0.1:443", probes)
	want := []coordinator.Endpoint{{Name: "cloud-api", Host: "api.provider.example", Port: 443},
		{Name: "storage", Host: "s3.region.example", Port: 9000}, {Name: "storage", Host: "2001:db8::30", Port: 443}}
	if !slices.Equal(got.APIServers, []string{"10.32.0.1:443"}) || !slices.Equal(got.Endpoints, want) {
		t.Fatalf("%+v", got)
	}
	if got := targetIsolation("https://api.example", probes); !slices.Equal(got.APIServers, []string{"api.example:443"}) {
		t.Fatalf("an API server without a port is tried on 443: %+v", got.APIServers)
	}
}

// An --isolation-probe that is no <name>=<host>:<port> of a valid check name, or one given twice, is refused, and so
// is a coordinator without any: its targets' checks would prove nothing about the outside.
func TestTheCoordinatorRefusesBadOrMissingIsolationProbes(t *testing.T) {
	for _, bad := range [][]string{
		nil,
		{"storage"},
		{"storage=s3.region.example"},
		{"storage=s3.region.example:"},
		{"storage=:443"},
		{"storage=s3.region.example:https"},
		{"storage=s3.region.example:0"},
		{"storage=s3.region.example:65536"},
		{"=s3.region.example:443"},
		{"Storage=s3.region.example:443"},
		{"dns-udp=s3.region.example:443"},
		{"service-account-token=s3.region.example:443"},
		{"storage=s3.region.example:443", "storage=s3.region.example:443"},
	} {
		if got, err := isolationProbes(bad); err == nil {
			t.Errorf("%q accepted: %+v", bad, got)
		}
	}
	err := runCoordinator(t.Context(), []string{"--cluster", "c", "--journal", "j", "--image", "registry.example/i@sha256:" + strings.Repeat("a", 64)}, nil)
	if err == nil || !strings.Contains(err.Error(), "--isolation-probe") {
		t.Fatalf("a coordinator without --isolation-probe started: %v", err)
	}
}
