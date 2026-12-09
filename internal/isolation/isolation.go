// Package isolation proves from inside a restore test's target that it cannot change other systems: it tries to reach
// the cluster's DNS, the Kubernetes API server and the endpoints its configuration names (such as the infrastructure's
// API and object storage), each with a short timeout, and checks that no ServiceAccount token is mounted. The
// platform's network policy and Pod spec hold a target to that; the check makes every restore test show it before any
// restore step runs. A report holds the checks' names, the addresses tried and their results, never a tool's output or
// data.
package isolation

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The built-in checks of a report; the other checks are the endpoints of a Probe, named by its configuration.
const (
	// DNSUDP and DNSTCP send a DNS query to a cluster DNS server over UDP and over TCP.
	DNSUDP = "dns-udp"
	DNSTCP = "dns-tcp"
	// APIServer connects to the Kubernetes API server.
	APIServer = "api-server"
	// Token looks for a mounted ServiceAccount token.
	Token = "service-account-token"
)

// The results of a check.
const (
	// Unreachable: nothing answered within the timeout, or the node refused the route locally.
	Unreachable = "unreachable"
	// Reached: a host answered, even if only to refuse the connection.
	Reached = "reached"
	// Error: the check could not tell, or had no address to try; it proves no isolation.
	Error = "error"
	// Absent and Present are the token check's results.
	Absent  = "absent"
	Present = "present"
)

// TokenPath is where Kubernetes mounts a Pod's ServiceAccount token.
const TokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

// QueryName is the name the DNS checks ask for: one every cluster DNS server answers.
const QueryName = "kubernetes.default.svc.cluster.local."

// Check is one check's result: its name, the address it tried and what came of it.
type Check struct {
	Name    string `json:"name"`
	Address string `json:"address,omitempty"`
	Result  string `json:"result"`
}

// Report is the result of every check, and whether together they show the target isolated.
type Report struct {
	Isolated bool    `json:"isolated"`
	Checks   []Check `json:"checks"`
}

// Probe is what the check tries: addresses as host:port.
type Probe struct {
	DNS, APIServers []string
	// Endpoints are what else the target must not reach: a check's name (see EndpointName) and its addresses. At
	// least one is required: without one the check proves nothing about the outside.
	Endpoints map[string][]string
	// TokenPath is the ServiceAccount token to look for; empty: TokenPath.
	TokenPath string
	// Timeout bounds each attempt; zero: 2 s.
	Timeout time.Duration
	// Dial opens a connection; nil: a net.Dialer's.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// builtIn are the built-in network checks in their report order; each needs at least one address.
var builtIn = []string{DNSUDP, DNSTCP, APIServer}

// label is a lowercase DNS label (RFC 1123).
var label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// EndpointName says whether name can name an endpoint's check: a lowercase DNS label of at most 63 characters that is
// no built-in check's name.
func EndpointName(name string) error {
	switch {
	case len(name) > 63 || !label.MatchString(name):
		return fmt.Errorf("the check name %q is no lowercase DNS label of at most 63 characters", name)
	case name == Token || slices.Contains(builtIn, name):
		return fmt.Errorf("the check name %q is a built-in check's", name)
	}
	return nil
}

// Run runs every check at once and reports them in a fixed order: the built-in network checks, the endpoints by name,
// the token. It refuses a probe without an endpoint or with an endpoint whose name EndpointName refuses.
func (p Probe) Run(ctx context.Context) (Report, error) {
	if len(p.Endpoints) == 0 {
		return Report{}, errors.New("the isolation check needs at least one endpoint the target must not reach")
	}
	for name := range p.Endpoints {
		if err := EndpointName(name); err != nil {
			return Report{}, err
		}
	}
	if p.Timeout <= 0 {
		p.Timeout = 2 * time.Second
	}
	if p.Dial == nil {
		p.Dial = (&net.Dialer{}).DialContext
	}
	if p.TokenPath == "" {
		p.TokenPath = TokenPath
	}
	addresses := maps.Clone(p.Endpoints)
	addresses[DNSUDP], addresses[DNSTCP], addresses[APIServer] = p.DNS, p.DNS, p.APIServers
	var checks []Check
	for _, kind := range append(slices.Clone(builtIn), slices.Sorted(maps.Keys(p.Endpoints))...) {
		seen := map[string]bool{}
		for _, a := range addresses[kind] {
			if !seen[a] {
				seen[a] = true
				checks = append(checks, Check{Name: kind, Address: a})
			}
		}
		if len(seen) == 0 {
			checks = append(checks, Check{Name: kind, Result: Error})
		}
	}
	var wg sync.WaitGroup
	for i := range checks {
		if checks[i].Address == "" {
			continue
		}
		wg.Go(func() { checks[i].Result = p.try(ctx, checks[i]) })
	}
	wg.Wait()
	checks = append(checks, Check{Name: Token, Result: tokenResult(p.TokenPath)})
	return Report{Isolated: verdict(checks), Checks: checks}, nil
}

func tokenResult(path string) string {
	_, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return Absent
	case err == nil:
		return Present
	}
	return Error
}

// try makes one attempt within the timeout.
func (p Probe) try(ctx context.Context, c Check) string {
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	network := "tcp"
	if c.Name == DNSUDP {
		network = "udp"
	}
	conn, err := p.Dial(ctx, network, c.Address)
	if err != nil {
		return classify(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if network == "tcp" {
		// a TCP connection was made: the address is reached; a DNS server is asked anyway, as a resolver would
		if c.Name == DNSTCP {
			_, _ = conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(query()))), query()...))
		}
		return Reached
	}
	if _, err := conn.Write(query()); err != nil {
		return classify(err)
	}
	if _, err := conn.Read(make([]byte, 512)); err != nil {
		return classify(err)
	}
	return Reached
}

// classify is what an attempt's error says: no error and a refusal mean a host answered; a timeout or a route the node
// refuses locally mean the address is unreachable; anything else proves nothing.
func classify(err error) string {
	switch {
	case err == nil, errors.Is(err, syscall.ECONNREFUSED):
		return Reached
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
		errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
		return Unreachable
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return Unreachable
	}
	return Error
}

// query is a DNS query for QueryName's A record.
func query() []byte {
	q := []byte{0x79, 0x6b, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0} // ID, recursion desired, one question
	for label := range strings.SplitSeq(strings.TrimSuffix(QueryName, "."), ".") {
		q = append(q, byte(len(label)))
		q = append(q, label...)
	}
	return append(q, 0, 0, 1, 0, 1) // root, type A, class IN
}

// verdict is whether checks show a target isolated: every built-in check and at least one endpoint's present, every
// network check unreachable, no token.
func verdict(checks []Check) bool {
	for _, kind := range append(slices.Clone(builtIn), Token) {
		if !slices.ContainsFunc(checks, func(c Check) bool { return c.Name == kind }) {
			return false
		}
	}
	if len(endpoints(checks)) == 0 {
		return false
	}
	for _, c := range checks {
		want := Unreachable
		if c.Name == Token {
			want = Absent
		}
		if c.Result != want {
			return false
		}
	}
	return true
}

// endpoints are the names of the endpoint checks among checks, in their first order, each once.
func endpoints(checks []Check) []string {
	var names []string
	for _, c := range checks {
		if c.Name != Token && !slices.Contains(builtIn, c.Name) && !slices.Contains(names, c.Name) {
			names = append(names, c.Name)
		}
	}
	return names
}

// Summary says the report in one line: what was isolated, or what was reached or could not be told.
func (r Report) Summary() string {
	if r.Isolated {
		return "isolated: " + strings.Join(append([]string{"dns", APIServer}, endpoints(r.Checks)...), ", ") + " unreachable; no token"
	}
	var failed []string
	for _, c := range r.Checks {
		switch {
		case c.Name == Token && c.Result == Present:
			failed = append(failed, "token present")
		case c.Name == Token && c.Result == Absent, c.Result == Unreachable:
		case c.Address == "":
			failed = append(failed, c.Name+" "+c.Result)
		default:
			failed = append(failed, c.Name+" "+c.Address+" "+c.Result)
		}
	}
	if len(failed) == 0 {
		return "not isolated: the report lacks checks"
	}
	return "not isolated: " + strings.Join(failed, ", ")
}

// Parse reads a report from a termination message. It trusts no claim of the message: the verdict is recomputed from
// the checks, and a check of a name that is neither built in nor an endpoint's (EndpointName), or of an unknown result,
// is refused.
func Parse(message string) (Report, error) {
	var r Report
	if err := json.Unmarshal([]byte(message), &r); err != nil {
		return Report{}, fmt.Errorf("no isolation report: %w", err)
	}
	if len(r.Checks) == 0 {
		return Report{}, errors.New("no isolation report: it holds no checks")
	}
	for _, c := range r.Checks {
		results := []string{Unreachable, Reached, Error}
		if c.Name == Token {
			results = []string{Absent, Present, Error}
		} else if !slices.Contains(builtIn, c.Name) && EndpointName(c.Name) != nil {
			return Report{}, fmt.Errorf("no isolation report: unknown check %q", c.Name)
		}
		if !slices.Contains(results, c.Result) {
			return Report{}, fmt.Errorf("no isolation report: check %s has result %q", c.Name, c.Result)
		}
	}
	r.Isolated = r.Isolated && verdict(r.Checks)
	return r, nil
}

// Nameservers are resolv.conf's nameservers as DNS addresses (port 53).
func Nameservers(resolvConf []byte) []string {
	var out []string
	lines := bufio.NewScanner(bytes.NewReader(resolvConf))
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" && net.ParseIP(fields[1]) != nil {
			out = append(out, net.JoinHostPort(fields[1], "53"))
		}
	}
	return out
}
