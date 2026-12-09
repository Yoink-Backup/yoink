package offline

import (
	"flag"
	"slices"
	"testing"
)

// TestAPositionalAfterABooleanOption: a boolean option takes no value, so the argument after it is the positional one.
func TestAPositionalAfterABooleanOption(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		want string
		rest []string
	}{
		{"after a boolean option", []string{"--verify-only", "shop/orders", "--at", "latest"}, "shop/orders", []string{"--verify-only", "--at", "latest"}},
		{"after a single-dash boolean option", []string{"-verify-only", "shop/orders"}, "shop/orders", []string{"-verify-only"}},
		{"after an option and its value", []string{"--at", "latest", "shop/orders"}, "shop/orders", []string{"--at", "latest"}},
		{"after an option with its value attached", []string{"--at=latest", "shop/orders"}, "shop/orders", []string{"--at=latest"}},
		{"before the options", []string{"shop/orders", "--verify-only"}, "shop/orders", []string{"--verify-only"}},
		{"after an unknown option, which keeps the next argument", []string{"--unknown", "x", "shop/orders"}, "shop/orders", []string{"--unknown", "x"}},
		{"after the end of the options", []string{"--verify-only", "--", "shop/orders"}, "shop/orders", []string{"--verify-only"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fs := flag.NewFlagSet("restore", flag.ContinueOnError)
			fs.Bool("verify-only", false, "")
			fs.String("at", "latest", "")
			got, rest := positional(fs, c.args)
			if got != c.want || !slices.Equal(rest, c.rest) {
				t.Fatalf("positional(%q) = %q, %q; want %q, %q", c.args, got, rest, c.want, c.rest)
			}
		})
	}
}
