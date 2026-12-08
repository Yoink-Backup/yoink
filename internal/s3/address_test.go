package s3_test

import (
	"flag"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A store's address names its buckets as S3 does by default, by host name, or by path when the store asks for it.
func TestAnAddressNamesABucketByHostOrByPath(t *testing.T) {
	virtual, err := s3.ParseAddress("https://s3.region-a.example.com/", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := virtual.Bucket("points"); got != "https://points.s3.region-a.example.com" {
		t.Errorf("virtual-hosted: %s", got)
	}
	path, err := s3.ParseAddress("http://store.example.com:9000", true)
	if err != nil {
		t.Fatal(err)
	}
	if got := path.Bucket("points"); got != "http://store.example.com:9000/points" {
		t.Errorf("path-style: %s", got)
	}
	if virtual.Host() != "s3.region-a.example.com" || path.Host() != "store.example.com" {
		t.Errorf("hosts %q, %q", virtual.Host(), path.Host())
	}
	if virtual.Port() != "443" || path.Port() != "9000" {
		t.Errorf("ports %q, %q", virtual.Port(), path.Port())
	}
}

func TestEndpointPortsAreUsableTCPDestinations(t *testing.T) {
	for _, tc := range []struct{ endpoint, port string }{
		{"http://store.example.com", "80"},
		{"https://store.example.com:1", "1"},
		{"https://[2001:db8::1]:65535", "65535"},
		{"https://store.example.com:0", ""},
		{"https://[2001:db8::1]:65536", ""},
		{"https://store.example.com:999999999999999999999", ""},
	} {
		addresses, err := s3.ParseAddresses([]string{"region-a=" + tc.endpoint}, true)
		if tc.port == "" {
			if err == nil || !strings.Contains(err.Error(), "region-a") || !strings.Contains(err.Error(), "port") {
				t.Errorf("%s: expected a port error for region-a, got %v", tc.endpoint, err)
			}
			continue
		}
		if err != nil || addresses["region-a"].Port() != tc.port {
			t.Errorf("%s: got port %q, error %v", tc.endpoint, addresses["region-a"].Port(), err)
		}
	}
}

func TestAnAddressIsABaseURLAndNothingElse(t *testing.T) {
	for _, raw := range []string{"", "s3.example.com", "ftp://s3.example.com", "https://", "https://s3.example.com/prefix",
		"https://s3.example.com?x=1", "https://s3.example.com#f", "https://user@s3.example.com"} {
		if _, err := s3.ParseAddress(raw, false); err == nil {
			t.Errorf("%q was taken as an address", raw)
		}
	}
}

// The flags name each region's store; a client of a region nobody named is refused, never given a guessed address.
func TestTheFlagsNameEachRegionsStore(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	addresses := s3.AddressFlags(fs)
	if err := fs.Parse([]string{"--region-endpoint", "region-a=https://s3.region-a.example.com",
		"--region-endpoint", "region-b=https://s3.region-b.example.com", "--s3-path-style"}); err != nil {
		t.Fatal(err)
	}
	got, err := addresses()
	if err != nil {
		t.Fatal(err)
	}
	c, err := got.Client("region-b", store.Credentials{AccessKey: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Region != "region-b" || c.ObjectURL("b", "k") != "https://s3.region-b.example.com/b/k" {
		t.Errorf("client of region-b: %s %s", c.Region, c.ObjectURL("b", "k"))
	}
	if _, err := got.Client("region-c", store.Credentials{}); err == nil || !strings.Contains(err.Error(), "--region-endpoint") {
		t.Errorf("a client of an unnamed region: %v", err)
	}
	if err := got.Require("region-a", "region-c"); err == nil || !strings.Contains(err.Error(), "region-c") {
		t.Errorf("Require of an unnamed region: %v", err)
	}
}

func TestAFlagThatIsNoRegionAndAddressIsRefused(t *testing.T) {
	for _, args := range [][]string{
		{"--region-endpoint", "https://s3.example.com"},
		{"--region-endpoint", "=https://s3.example.com"},
		{"--region-endpoint", "region-a=s3.example.com"},
		{"--region-endpoint", "region-a=https://a.example.com", "--region-endpoint", "region-a=https://b.example.com"},
	} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		addresses := s3.AddressFlags(fs)
		if err := fs.Parse(args); err != nil {
			continue
		}
		if _, err := addresses(); err == nil {
			t.Errorf("%v was taken", args)
		}
	}
}

// The key of a command run by a person comes from the standard variables of S3 clients.
func TestTheKeyComesFromTheStandardVariables(t *testing.T) {
	env := map[string]string{"AWS_ACCESS_KEY_ID": "access", "AWS_SECRET_ACCESS_KEY": "secret"}
	c, ok := s3.EnvCredentials(func(k string) string { return env[k] })
	if !ok || c.AccessKey != "access" || c.SecretKey != "secret" {
		t.Fatalf("%v %v", c, ok)
	}
	if _, ok := s3.EnvCredentials(func(string) string { return "" }); ok {
		t.Fatal("no key was taken as one")
	}
}
