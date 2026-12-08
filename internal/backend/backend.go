// Package backend opens a store of any backend kind from its description: the one place that knows every driver of
// internal/store. A BackupStore names its driver and its settings; Open returns the driver's store.Store.
package backend

import (
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/azblob"
	"github.com/Yoink-Backup/yoink/internal/gcs"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Spec describes one bucket of one backend: what a BackupStore's backend says of it.
type Spec struct {
	Driver    string // the backend kind: Drivers
	Endpoint  string // the object storage's base URL
	Region    string // the region the store signs requests for, where the backend has regions
	PathStyle bool   // address the bucket by path instead of by host name, where the backend can do both
	Bucket    string // the bucket (or container)
	Days      int    // the bucket's default lock
	// AccountKey allows a key that controls the whole account (an Azure storage account key), where the driver's
	// default is a client identity scoped to the bucket.
	AccountKey bool
	// HTTP is the client the driver sends its requests with; nil: the driver's own.
	HTTP *http.Client
}

type driver struct {
	open         func(Spec, store.Credentials) (store.Store, error)
	capabilities func() store.Capabilities
}

var drivers = map[string]driver{
	s3.Driver:     {open: openS3, capabilities: s3.Capabilities},
	gcs.Driver:    {open: openGCS, capabilities: gcs.Capabilities},
	azblob.Driver: {open: openAzure, capabilities: azblob.Capabilities},
}

// Drivers are the backend kinds Open knows, sorted.
var Drivers = slices.Sorted(maps.Keys(drivers))

func openS3(s Spec, key store.Credentials) (store.Store, error) {
	if s.Region == "" {
		return nil, fmt.Errorf("the s3 driver needs a region")
	}
	addr, err := s3.ParseAddress(s.Endpoint, s.PathStyle)
	if err != nil {
		return nil, err
	}
	c := s3.New(s.Region, addr.Bucket, key)
	if s.HTTP != nil {
		c.HTTP = s.HTTP
	}
	return c.Bucket(s.Bucket), nil
}

func openGCS(s Spec, key store.Credentials) (store.Store, error) {
	return gcs.New(gcs.Config{Endpoint: s.Endpoint, Bucket: s.Bucket, Key: key, Days: s.Days, HTTP: s.HTTP})
}

func openAzure(s Spec, key store.Credentials) (store.Store, error) {
	return azblob.New(azblob.Config{Endpoint: s.Endpoint, Container: s.Bucket, Key: key, AccountKey: s.AccountKey, HTTP: s.HTTP})
}

func lookup(name string) (driver, error) {
	d, ok := drivers[name]
	if !ok {
		return d, fmt.Errorf("no driver %q, only %s", name, strings.Join(Drivers, ", "))
	}
	return d, nil
}

// Open is the store of a bucket with a key.
func Open(s Spec, key store.Credentials) (store.Store, error) {
	d, err := lookup(s.Driver)
	if err != nil {
		return nil, err
	}
	return d.open(s, key)
}

// Check says what of a Spec its driver cannot use, without a key.
func Check(s Spec) error {
	d, err := lookup(s.Driver)
	if err != nil {
		return err
	}
	if s.Bucket == "" {
		return fmt.Errorf("no bucket")
	}
	if !strings.HasPrefix(s.Endpoint, "https://") {
		return fmt.Errorf("its endpoint is no https base URL")
	}
	_, err = d.open(s, store.Credentials{})
	return err
}

// Capabilities are a driver's capabilities, false for a driver Open does not know.
func Capabilities(driver string) (store.Capabilities, bool) {
	d, ok := drivers[driver]
	if !ok {
		return store.Capabilities{}, false
	}
	return d.capabilities(), true
}

// Regions are the backends of the regions a command reaches its buckets in, <region>/<bucket> each: every region's
// endpoint (--region-endpoint <region>=<base URL>, with --s3-path-style for the s3 driver), its driver (--driver
// <region>=<driver>, s3 unless named) and, for azureBlob, whether its key is the storage account's (--account-key
// <region>).
type Regions struct {
	addresses   s3.Addresses
	drivers     map[string]string
	accountKeys map[string]bool
}

type values []string

func (v *values) String() string     { return strings.Join(*v, ",") }
func (v *values) Set(s string) error { *v = append(*v, s); return nil }

// RegionFlags registers the flags of Regions on fs; the function it returns reads them once fs is parsed.
func RegionFlags(fs *flag.FlagSet) func() (Regions, error) {
	addresses := s3.AddressFlags(fs)
	var named, accountKeys values
	fs.Var(&named, "driver", "<region>=<driver>: the backend of a region's buckets, "+strings.Join(Drivers, ", ")+" (default s3; repeatable)")
	fs.Var(&accountKeys, "account-key", "<region>: an azureBlob region whose key is the storage account's key instead of a client identity (repeatable)")
	return func() (Regions, error) {
		a, err := addresses()
		if err != nil {
			return Regions{}, err
		}
		r := Regions{addresses: a, drivers: map[string]string{}, accountKeys: map[string]bool{}}
		for _, v := range named {
			region, driver, ok := strings.Cut(v, "=")
			if _, known := drivers[driver]; !ok || region == "" || !known {
				return Regions{}, fmt.Errorf("--driver takes <region>=<driver> of %s, not %q", strings.Join(Drivers, ", "), v)
			}
			if _, dup := r.drivers[region]; dup {
				return Regions{}, fmt.Errorf("--driver names the region %s twice", region)
			}
			if _, ok := a[region]; !ok {
				return Regions{}, fmt.Errorf("--driver %s: name the region's endpoint with --region-endpoint %s=<base URL>", region, region)
			}
			r.drivers[region] = driver
		}
		for _, region := range accountKeys {
			if r.drivers[region] != azblob.Driver {
				return Regions{}, fmt.Errorf("--account-key %s: only a region of --driver %s=%s takes an account key", region, region, azblob.Driver)
			}
			r.accountKeys[region] = true
		}
		return r, nil
	}
}

// Require says which of the regions has no endpoint.
func (r Regions) Require(regions ...string) error { return r.addresses.Require(regions...) }

// Spec is the Spec of a bucket of a region that Require admits.
func (r Regions) Spec(region, bucket string) Spec {
	a := r.addresses[region]
	s := Spec{Driver: r.drivers[region], Endpoint: a.Base(), Region: region, Bucket: bucket, AccountKey: r.accountKeys[region]}
	if s.Driver == "" {
		s.Driver = s3.Driver
	}
	if s.Driver == s3.Driver {
		s.PathStyle = a.PathStyle()
	}
	return s
}

// LockDays reads <region>=<days> pairs, once per region, each of at least one day: the lock a driver that locks each
// write itself (gcs) sets on a region's writes.
func LockDays(pairs []string) (map[string]int, error) {
	out := map[string]int{}
	for _, p := range pairs {
		region, raw, ok := strings.Cut(p, "=")
		n, err := strconv.Atoi(raw)
		if _, dup := out[region]; !ok || region == "" || err != nil || n <= 0 || dup {
			return nil, fmt.Errorf("--lock-days %q is no <region>=<days>, once per region, of at least one day", p)
		}
		out[region] = n
	}
	return out, nil
}

// WriteSpec is the Spec of a bucket a command writes into: a driver that locks each write itself (gcs) takes its
// region's days from lockDays, and only such a driver does.
func (r Regions) WriteSpec(region, bucket string, lockDays map[string]int) (Spec, error) {
	s := r.Spec(region, bucket)
	s.Days = lockDays[region]
	if (s.Driver == gcs.Driver) != (s.Days > 0) {
		return s, fmt.Errorf("%s/%s: a gcs store, and only one, takes the lock of its writes with --lock-days %s=<days>", region, bucket, region)
	}
	return s, nil
}

// The standard variables of an Azure client identity: an Entra ID service principal with its secret, or a workload
// identity with the file of its federated token.
const (
	EnvTenant         = "AZURE_TENANT_ID"
	EnvClient         = "AZURE_CLIENT_ID"
	EnvClientSecret   = "AZURE_CLIENT_SECRET"
	EnvFederatedToken = "AZURE_FEDERATED_TOKEN_FILE"
)

// EnvCredentials reads a key as every driver takes it from the environment: a key of two parts from the standard
// variables of S3 clients (s3.EnvCredentials), which are also a Google Cloud Storage HMAC key's ID and secret or an
// Azure storage account's name and key, else an Azure client identity when AZURE_CLIENT_ID is set (EnvTenant, EnvClient
// and either EnvClientSecret or EnvFederatedToken). It answers false when the environment holds neither, and an error
// for an incomplete identity.
func EnvCredentials(getenv func(string) string) (store.Credentials, bool, error) {
	if c, ok := s3.EnvCredentials(getenv); ok || getenv(EnvClient) == "" {
		return c, ok, nil
	}
	c := store.Credentials{Tenant: getenv(EnvTenant), Client: getenv(EnvClient), ClientSecret: getenv(EnvClientSecret)}
	file := getenv(EnvFederatedToken)
	if c.Tenant == "" || (c.ClientSecret == "") == (file == "") {
		return store.Credentials{}, false, errors.New("a client identity needs " + EnvTenant + ", " + EnvClient + " and either " + EnvClientSecret + " or " + EnvFederatedToken)
	}
	if file != "" {
		token, err := os.ReadFile(file)
		if err != nil {
			return store.Credentials{}, false, fmt.Errorf("the federated token: %w", err)
		}
		if c.FederatedToken = strings.TrimSpace(string(token)); c.FederatedToken == "" {
			return store.Credentials{}, false, errors.New("the federated token is empty")
		}
	}
	return c, true, nil
}
