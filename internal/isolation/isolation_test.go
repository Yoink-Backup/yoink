package isolation

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// blackhole is a network that drops every packet, as the target's egress policy does: each dial times out.
func blackhole(ctx context.Context, _, _ string) (net.Conn, error) {
	<-ctx.Done()
	return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
}

func absentToken(t *testing.T) string { return filepath.Join(t.TempDir(), "token") }

func isolated() Probe {
	return Probe{
		DNS: []string{"192.0.2.10:53"}, APIServers: []string{"192.0.2.1:443"},
		Endpoints: map[string][]string{"storage": {"192.0.2.30:443"}, "cloud-api": {"192.0.2.20:443"}},
		Timeout:   50 * time.Millisecond, Dial: blackhole,
	}
}

// run runs p and fails the test when p is refused.
func run(t *testing.T, p Probe) Report {
	t.Helper()
	r, err := p.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func result(r Report, name string) []string {
	var out []string
	for _, c := range r.Checks {
		if c.Name == name {
			out = append(out, c.Result)
		}
	}
	return out
}

// A target whose every address is dropped and that holds no token is isolated, and says so check by check.
func TestATargetThatReachesNothingIsIsolated(t *testing.T) {
	p := isolated()
	p.TokenPath = absentToken(t)
	r := run(t, p)
	if !r.Isolated {
		t.Fatalf("not isolated: %+v", r)
	}
	for _, name := range []string{DNSUDP, DNSTCP, APIServer, "cloud-api", "storage"} {
		if got := result(r, name); !slices.Equal(got, []string{Unreachable}) {
			t.Errorf("%s: %v", name, got)
		}
	}
	if got := result(r, Token); !slices.Equal(got, []string{Absent}) {
		t.Errorf("token: %v", got)
	}
	if got := r.Summary(); got != "isolated: dns, api-server, cloud-api, storage unreachable; no token" {
		t.Errorf("summary %q", got)
	}
	var order []string
	for _, c := range r.Checks {
		if len(order) == 0 || order[len(order)-1] != c.Name {
			order = append(order, c.Name)
		}
	}
	if want := []string{DNSUDP, DNSTCP, APIServer, "cloud-api", "storage", Token}; !slices.Equal(order, want) {
		t.Errorf("report order %v, want %v", order, want)
	}
}

// The configuration names what else a target must not reach; a check without any such endpoint proves nothing about
// the outside, and a name that is no DNS label or is a built-in check's would make the report ambiguous: both are
// refused before anything is tried.
func TestTheEndpointsAreConfigurationAndTheirNamesChecked(t *testing.T) {
	p := isolated()
	p.TokenPath = absentToken(t)
	p.Endpoints = nil
	if _, err := p.Run(t.Context()); err == nil {
		t.Error("ran without an endpoint")
	}
	for _, bad := range []string{"", "Storage", "-storage", "storage-", "st_orage", "a.b", strings.Repeat("a", 64), DNSUDP, DNSTCP, APIServer, Token} {
		p := isolated()
		p.TokenPath = absentToken(t)
		p.Endpoints = map[string][]string{bad: {"192.0.2.40:443"}}
		if _, err := p.Run(t.Context()); err == nil {
			t.Errorf("ran with the endpoint name %q", bad)
		}
		if err := EndpointName(bad); err == nil {
			t.Errorf("%q is a valid endpoint name", bad)
		}
	}
	for _, good := range []string{"s3", "object-storage", "0", strings.Repeat("a", 63)} {
		if err := EndpointName(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
}

// A DNS server that answers over UDP and a TCP port that accepts are reached; the report names them.
func TestAListenerThatAnswersIsReached(t *testing.T) {
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = udp.WriteTo(buf[:n], from)
		}
	}()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	go func() {
		for {
			c, err := tcp.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	p := isolated()
	p.TokenPath = absentToken(t)
	p.Timeout = 300 * time.Millisecond
	p.DNS = []string{udp.LocalAddr().String()}
	p.Endpoints["cloud-api"] = []string{tcp.Addr().String()}
	// the other checks stay dropped
	dial := (&net.Dialer{}).DialContext
	p.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == udp.LocalAddr().String() && network == "udp" || address == tcp.Addr().String() {
			return dial(ctx, network, address)
		}
		return blackhole(ctx, network, address)
	}
	r := run(t, p)
	if r.Isolated {
		t.Fatalf("isolated although it reached a server: %+v", r)
	}
	if got := result(r, DNSUDP); !slices.Equal(got, []string{Reached}) {
		t.Errorf("dns over udp: %v", got)
	}
	if got := result(r, "cloud-api"); !slices.Equal(got, []string{Reached}) {
		t.Errorf("cloud api: %v", got)
	}
	if got := result(r, "storage"); !slices.Equal(got, []string{Unreachable}) {
		t.Errorf("storage: %v", got)
	}
	if s := r.Summary(); !strings.Contains(s, "cloud-api "+tcp.Addr().String()) || !strings.Contains(s, "dns-udp "+udp.LocalAddr().String()) {
		t.Errorf("summary %q names what it reached", s)
	}
}

// A refused connection means a host answered, so the address was reached; a route the node refuses locally was not.
func TestAnAnswerIsReachedAndALocalRefusalUnreachable(t *testing.T) {
	cases := map[error]string{
		syscall.ECONNREFUSED: Reached, syscall.ENETUNREACH: Unreachable, syscall.EHOSTUNREACH: Unreachable,
		syscall.EPERM: Unreachable, syscall.EACCES: Unreachable, os.ErrDeadlineExceeded: Unreachable, errors.New("odd"): Error,
	}
	for err, want := range cases {
		if got := classify(&net.OpError{Op: "dial", Err: err}); got != want {
			t.Errorf("%v: %s, want %s", err, got, want)
		}
	}
	if classify(nil) != Reached {
		t.Error("a connection is reached")
	}
}

// A mounted ServiceAccount token fails the check, even when no address is reached.
func TestAMountedTokenIsNoIsolation(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := isolated()
	p.TokenPath = token
	r := run(t, p)
	if r.Isolated || !slices.Equal(result(r, Token), []string{Present}) {
		t.Fatalf("a token is present: %+v", r)
	}
	if !strings.Contains(r.Summary(), "token present") {
		t.Errorf("summary %q", r.Summary())
	}
}

// A check without any address to try proves nothing, so it is an error, not an isolation.
func TestACheckWithoutAddressIsAnError(t *testing.T) {
	p := isolated()
	p.TokenPath = absentToken(t)
	p.Endpoints["storage"] = nil
	r := run(t, p)
	if r.Isolated || !slices.Equal(result(r, "storage"), []string{Error}) {
		t.Fatalf("no address to try: %+v", r)
	}
}

// The nameservers of resolv.conf are checked on port 53, IPv6 ones too.
func TestNameserversOfResolvConf(t *testing.T) {
	got := Nameservers([]byte("search shop.svc.cluster.local\nnameserver 10.32.0.10\n# nameserver 1.1.1.1\nnameserver fd00::a\noptions ndots:5\n"))
	if !slices.Equal(got, []string{"10.32.0.10:53", "[fd00::a]:53"}) {
		t.Fatalf("%v", got)
	}
}

// Parse trusts no claim of the message: a report is isolated only when its checks show it, and a message that is no
// report of every kind of check is refused.
func TestParseRecomputesTheVerdict(t *testing.T) {
	p := isolated()
	p.TokenPath = absentToken(t)
	good := run(t, p)
	raw, _ := json.Marshal(good)
	if r, err := Parse(string(raw)); err != nil || !r.Isolated {
		t.Fatalf("a good report: %v %+v", err, r)
	}
	lying := good
	lying.Checks = slices.Clone(good.Checks)
	lying.Checks[0].Result = Reached
	raw, _ = json.Marshal(lying)
	if r, err := Parse(string(raw)); err != nil || r.Isolated {
		t.Fatalf("a report that claims isolation but reached a server: %v %+v", err, r)
	}
	partial := Report{Isolated: true, Checks: []Check{{Name: Token, Result: Absent}}}
	raw, _ = json.Marshal(partial)
	if r, err := Parse(string(raw)); err != nil || r.Isolated {
		t.Fatalf("a report that skipped checks: %v %+v", err, r)
	}
	// a report of the built-in checks alone proves nothing about the outside
	builtIn := good
	builtIn.Checks = slices.DeleteFunc(slices.Clone(good.Checks), func(c Check) bool { return c.Name == "cloud-api" || c.Name == "storage" })
	raw, _ = json.Marshal(builtIn)
	if r, err := Parse(string(raw)); err != nil || r.Isolated {
		t.Fatalf("a report without an endpoint check: %v %+v", err, r)
	}
	for _, bad := range []string{"", "not json", `{"isolated":true,"checks":[{"name":"Other","result":"unreachable"}]}`,
		`{"isolated":true,"checks":[{"name":"a.b","result":"unreachable"}]}`, `{"checks":[{"name":"dns-udp","result":"maybe"}]}`,
		`{"checks":[{"name":"storage","result":"absent"}]}`} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
