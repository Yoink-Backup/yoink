package serve

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
)

// This in-cluster acquisition command runs in the trusted registry tool image. The
// offline reader only scans retained OCI layouts and never starts a registry client.
func materializeRuntime(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	fs := flagset.New("materialize-runtime", flag.ContinueOnError)
	fs.SetOutput(diagnostics)
	file := fs.String("runtime", "", "frozen BackupRuntime or ClusterBackupRuntime JSON")
	pin := fs.String("digest", "", "independently pinned SHA-256 of those exact JSON bytes")
	parent := fs.String("stage-in", "", "private parent directory for the verified image layout")
	tool := fs.String("tool", "", "the runtime's tool whose image to stage instead of the runtime's own")
	timeout := fs.Duration("source-timeout", 10*time.Minute, "maximum time to acquire and verify one source")
	var media list
	fs.Var(&media, "bundle", "retained OCI layout (repeatable in fallback order)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *file == "" || *pin == "" || *parent == "" {
		return errors.New("materialize-runtime requires --runtime, --digest and --stage-in")
	}
	f, err := os.Open(*file)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return err
	}
	path, err := runtimebundle.Materialize(ctx, raw, *pin, *tool, media, *parent, *timeout, pullRegistry, diagnostics)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, path); err != nil {
		return errors.Join(err, os.RemoveAll(path))
	}
	return nil
}

func pullRegistry(ctx context.Context, registry, digest, platform, dest string) error {
	host, repo, _ := strings.Cut(registry, "/")
	u, err := url.Parse("https://" + host)
	if err != nil {
		return errors.New("invalid registry authority")
	}
	hostname := u.Hostname()
	// crane automatically selects cleartext for private IPs and loopback-like names.
	// Do not expose a reader credential on that transport. A TLS DNS name can resolve privately.
	ip := net.ParseIP(hostname)
	if hostname == "localhost" || strings.HasSuffix(hostname, ".localhost") || strings.Contains(hostname, "127.0.0.1") || strings.Contains(hostname, "::1") || ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
		return errors.New("registry client selects HTTP for this address; use a TLS DNS name")
	}
	if !strings.ContainsAny(host, ".:") {
		// A single-label hostname otherwise looks like a Docker Hub namespace to crane.
		host += ":443"
	}
	ref := host + "/" + repo + "@" + digest
	cmd := exec.CommandContext(ctx, "crane", "pull", "--format=oci", "--platform", platform, ref, dest)
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Registry error bodies and credential helper output may contain signed URLs.
		return fmt.Errorf("registry pull failed: %w", err)
	}
	return nil
}
