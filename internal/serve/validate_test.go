package serve

import (
	"context"
	"testing"
)

// Validate runs a command line as far as the command's own checks of its arguments go, without a cluster, keys or
// files: what the command refuses at start, it refuses, and a line it takes passes.
func TestValidateRefusesWhatACommandRefusesAtStart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		line  []string
		valid bool
	}{
		{"enrollment", []string{"enrollment", "--cluster=c"}, true},
		{"enrollment without its cluster", []string{"enrollment"}, false},
		{"restore-admission", []string{"restore-admission", "--cluster=c", "--cert=/c", "--key=/k"}, true},
		{"restore-admission without its key", []string{"restore-admission", "--cluster=c", "--cert=/c"}, false},
		{"coordinator", []string{"coordinator", "--cluster=c", "--journal=j", "--image=r@sha256:" + sixtyFour, "--isolation-probe=api=example.com:443"}, true},
		{"coordinator without a probe", []string{"coordinator", "--cluster=c", "--journal=j", "--image=r@sha256:" + sixtyFour}, false},
		{"copier", []string{"copier", "--config=/nowhere/platform.json"}, true},
		{"reader", []string{"reader", "--config=/nowhere/platform.json"}, true},
		{"archive-drill", []string{"archive-drill", "--broker=http://b"}, true},
		{"archive-drill without its broker", []string{"archive-drill"}, false},
		{"point-files", []string{"point-files", "--broker=http://b", "--data-set=ns/n", "--state=/s", "--to=/t"}, true},
		{"point-record without its result", []string{"point-record", "--broker=http://b", "--data-set=ns/n", "--state=/s"}, false},
		{"web", []string{"web"}, true},
		{"web with a fleet and a cluster", []string{"web", "--fleet=/f", "--cluster=c"}, false},
		{"an unknown flag", []string{"enrollment", "--cluster=c", "--colour=blue"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel() // a command that reaches out before its checks end fails
			err := Validate(ctx, tc.line)
			if (err == nil) != tc.valid {
				t.Fatalf("Validate(%v) = %v, want valid %v", tc.line, err, tc.valid)
			}
		})
	}
}

// Every command a deployment runs validates its command line; one that does not is refused, not passed.
func TestValidateRefusesACommandThatDoesNotValidate(t *testing.T) {
	if err := Validate(t.Context(), []string{"install", "/tmp/x"}); err == nil {
		t.Fatal("a command without a validation passed")
	}
}

const sixtyFour = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// The archive API and the broker refuse a line that misses what they require, as a build that newly requires a flag
// refuses the deployment of an older chart.
func TestValidateRefusesARequiredFlagAServerMisses(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	api := []string{"api", "--bucket=logs", "--region=region-a", "--s3-endpoint=region-a=https://s3.example.com", "--identity-seed=/s",
		"--cluster=c", "--points=site-a=points", "--catalog-key-dir=/c", "--log-key-dir=/l"}
	if err := Validate(ctx, append(api, "--site=site-a=region-a")); err != nil {
		t.Fatalf("a complete line was refused: %v", err)
	}
	if err := Validate(ctx, api); err == nil {
		t.Fatal("the archive API took repositories without their site's region")
	}
}

func TestValidateRefusesABrokerWithoutItsEscrow(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Validate(ctx, []string{"broker", "--cluster=c", "--region=region-a", "--backup-bucket=b", "--record-bucket=r", "--object-bucket=o"}); err == nil {
		t.Fatal("a broker without its escrow recipient passed")
	}
}
