package serve

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/isolation"
)

// runIsolationCheck is the first init container of a restore test's target Pod: it tries the cluster's DNS, the API
// server and the endpoints it is given, checks that no ServiceAccount token is mounted, and writes its report to stdout
// and the termination message. It fails unless the target reached nothing and holds no token. The coordinator resolves
// the endpoints' names, since the target cannot; getenv gives the API server the kubelet names.
func runIsolationCheck(ctx context.Context, args []string, stdout io.Writer, getenv func(string) string,
	dial func(context.Context, string, string) (net.Conn, error)) error {
	var dns, apiServers list
	endpoints := endpointFlag{}
	fs := flagset.New("isolation-check", flag.ContinueOnError)
	fs.Var(&dns, "dns", "a cluster DNS server, host:port (repeatable; resolv.conf's nameservers are tried too)")
	fs.Var(&apiServers, "api-server", "a Kubernetes API server, host:port (repeatable; KUBERNETES_SERVICE_HOST:PORT is tried too)")
	fs.Var(endpoints, "endpoint", "<name>=<host:port>: an address the target must not reach, reported as the check <name> (repeatable; at least one)")
	resolvConf := fs.String("resolv-conf", "/etc/resolv.conf", "the resolver configuration whose nameservers are tried")
	token := fs.String("token", isolation.TokenPath, "the ServiceAccount token that must be absent")
	termination := fs.String("termination-log", "/dev/termination-log", "where the report goes as the container's termination message")
	timeout := fs.Duration("timeout", 2*time.Second, "how long each attempt waits")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		return err
	}
	if len(endpoints) == 0 || fs.NArg() != 0 || *timeout <= 0 {
		return errors.New("isolation-check needs at least one --endpoint <name>=<host:port> and a positive --timeout")
	}
	if conf, err := os.ReadFile(*resolvConf); err == nil {
		dns = append(dns, isolation.Nameservers(conf)...)
	}
	if host, port := getenv("KUBERNETES_SERVICE_HOST"), getenv("KUBERNETES_SERVICE_PORT"); host != "" && port != "" {
		apiServers = append(apiServers, net.JoinHostPort(host, port))
	}
	report, err := isolation.Probe{
		DNS: dns, APIServers: apiServers, Endpoints: endpoints, TokenPath: *token, Timeout: *timeout, Dial: dial,
	}.Run(ctx)
	if err != nil {
		return err
	}
	out, err := json.Marshal(report)
	if err != nil {
		return err
	}
	if len(out) > reportLimit {
		return errors.New("the isolation report exceeds the termination message limit")
	}
	if err := os.WriteFile(*termination, out, 0o644); err != nil {
		return fmt.Errorf("write the termination message: %w", err)
	}
	if _, err := fmt.Fprintln(stdout, string(out)); err != nil {
		return err
	}
	if !report.Isolated {
		return errors.New(report.Summary())
	}
	return nil
}

// endpointFlag collects --endpoint <name>=<host:port> by name.
type endpointFlag map[string][]string

func (e endpointFlag) String() string { return fmt.Sprint(map[string][]string(e)) }

func (e endpointFlag) Set(v string) error {
	name, address, ok := strings.Cut(v, "=")
	if !ok {
		return fmt.Errorf("%q is no <name>=<host:port>", v)
	}
	if err := isolation.EndpointName(name); err != nil {
		return err
	}
	if _, _, err := net.SplitHostPort(address); err != nil {
		return fmt.Errorf("%q is no <name>=<host:port>: %w", v, err)
	}
	e[name] = append(e[name], address)
	return nil
}
