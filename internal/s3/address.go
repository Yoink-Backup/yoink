package s3

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Address is an S3-compatible object storage's base URL, such as https://s3.region-a.example.com, and how a bucket is
// addressed below it: by a host name of its own, https://<bucket>.s3.region-a.example.com (virtual-hosted, S3's
// default), or by path, https://s3.region-a.example.com/<bucket>. The program knows no store of its own: every address
// comes from its configuration.
type Address struct {
	base      string
	host      string
	port      string
	pathStyle bool
}

// ParseAddress reads a store's base URL: http or https, a host, no user, path, query or fragment.
func ParseAddress(raw string, pathStyle bool) (Address, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return Address{}, fmt.Errorf("%q is no object storage's base URL, such as https://s3.region-a.example.com", raw)
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
	} else if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return Address{}, fmt.Errorf("object storage port %q must be between 1 and 65535", port)
	}
	return Address{base: u.Scheme + "://" + u.Host, host: u.Hostname(), port: port, pathStyle: pathStyle}, nil
}

// Bucket is the base URL of a bucket at this address, the Endpoint of a Client.
func (a Address) Bucket(bucket string) string {
	if a.pathStyle {
		return a.base + "/" + bucket
	}
	scheme, host, _ := strings.Cut(a.base, "://")
	return scheme + "://" + bucket + "." + host
}

// Base is the address's base URL, scheme and host.
func (a Address) Base() string { return a.base }

// Host is the address's host name, without its port: a network policy admits it and, unless buckets are addressed by
// path, the names below it.
func (a Address) Host() string { return a.host }

// Port is the address's TCP port, the scheme's when the URL names none.
func (a Address) Port() string { return a.port }

// PathStyle says whether buckets are addressed by path.
func (a Address) PathStyle() bool { return a.pathStyle }

// Addresses are the stores of the regions a command acts in, by region.
type Addresses map[string]Address

// Client is a client of a region's store with a key; a region without an address is refused, never guessed.
func (a Addresses) Client(region string, creds store.Credentials) (*Client, error) {
	addr, ok := a[region]
	if !ok {
		return nil, fmt.Errorf("no object storage for region %q: name it with --s3-endpoint %s=<base URL>", region, region)
	}
	return New(region, addr.Bucket, creds), nil
}

// Require says which of the regions has no address.
func (a Addresses) Require(regions ...string) error {
	var missing []string
	for _, r := range regions {
		if _, ok := a[r]; !ok && !slices.Contains(missing, r) {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("no object storage for region %s: name it with --s3-endpoint <region>=<base URL>", strings.Join(missing, ", "))
	}
	return nil
}

// ParseAddresses reads <region>=<base URL> pairs, one region each.
func ParseAddresses(pairs []string, pathStyle bool) (Addresses, error) {
	out := Addresses{}
	for _, p := range pairs {
		region, raw, ok := strings.Cut(p, "=")
		if !ok || region == "" {
			return nil, fmt.Errorf("--s3-endpoint %q is no <region>=<base URL>", p)
		}
		if _, dup := out[region]; dup {
			return nil, fmt.Errorf("--s3-endpoint names region %q twice", region)
		}
		addr, err := ParseAddress(raw, pathStyle)
		if err != nil {
			return nil, fmt.Errorf("--s3-endpoint %s: %w", region, err)
		}
		out[region] = addr
	}
	return out, nil
}

// Regions are the regions with an address, sorted.
func (a Addresses) Regions() []string {
	out := make([]string, 0, len(a))
	for r := range a {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

type pairs []string

func (p *pairs) String() string     { return strings.Join(*p, ",") }
func (p *pairs) Set(v string) error { *p = append(*p, v); return nil }

// AddressFlags registers --s3-endpoint <region>=<base URL> (repeatable) and --s3-path-style on fs; the function it
// returns reads them once fs is parsed.
func AddressFlags(fs *flag.FlagSet) func() (Addresses, error) {
	var raw pairs
	fs.Var(&raw, "s3-endpoint", "<region>=<base URL>: the object storage of a region, e.g. region-a=https://s3.region-a.example.com (repeatable)")
	pathStyle := fs.Bool("s3-path-style", false, "address buckets by path (<base URL>/<bucket>) instead of by host name (<bucket>.<host>)")
	return func() (Addresses, error) { return ParseAddresses(raw, *pathStyle) }
}

// EnvCredentials reads a key from the standard variables of S3 clients, AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY;
// false when either is empty.
func EnvCredentials(getenv func(string) string) (store.Credentials, bool) {
	c := store.Credentials{AccessKey: getenv(EnvAccessKey), SecretKey: getenv(EnvSecretKey)}
	return c, c.AccessKey != "" && c.SecretKey != ""
}

// The standard variables of an S3 client's key.
const (
	EnvAccessKey = "AWS_ACCESS_KEY_ID"
	EnvSecretKey = "AWS_SECRET_ACCESS_KEY"
)

// ErrNoEnvCredentials says that the standard variables hold no key.
var ErrNoEnvCredentials = errors.New("the key comes from " + EnvAccessKey + " and " + EnvSecretKey)
