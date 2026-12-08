package offline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/azblob"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// site is one repository reached through its driver: the repository's store, its objects repository's (nil when it
// was not named) and the repository's base URL, as a signed scope names it.
type site struct {
	location
	repo, objectStore store.Store
	url               string
	accessErr         error
}

type storeFile struct {
	Version int `json:"version"`
	// Driver is the backend's driver, s3 when empty: every driver of backend.Drivers.
	Driver            string `json:"driver,omitempty"`
	Endpoint          string `json:"endpoint"`
	Region            string `json:"region"`
	Bucket            string `json:"bucket"`
	Addressing        string `json:"addressing,omitempty"`
	CredentialProfile string `json:"credentialProfile"`
	// AccountKey says that an azureBlob profile's key is the storage account's key instead of a client identity.
	AccountKey bool `json:"accountKey,omitempty"`
	// ObjectBucket is the objects repository beside Bucket on the same endpoint and with the same credentials, where
	// the objects that runs reference lie; empty when the site holds none.
	ObjectBucket string `json:"objectBucket,omitempty"`
}

var storeProfile = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
var signingRegion = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var bucketName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

func readStore(path string) (storeFile, error) {
	var s storeFile
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	const limit = 16 << 10
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return s, err
	}
	if len(data) > limit {
		return s, errors.New("store profile exceeds size limit")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return s, err
	}
	if d.Decode(new(any)) != io.EOF {
		return s, errors.New("expected exactly one store profile")
	}
	return s, nil
}

func (s storeFile) bucketURL() (string, error) { return s.urlOf(s.Bucket) }

// objectsURL is the base URL of the store's objects repository, "" when it names none.
func (s storeFile) objectsURL() (string, error) {
	if s.ObjectBucket == "" {
		return "", nil
	}
	if s.ObjectBucket == s.Bucket {
		return "", errors.New("the store's objects repository must be another bucket")
	}
	return s.urlOf(s.ObjectBucket)
}

func (s storeFile) driver() string {
	if s.Driver == "" {
		return s3.Driver
	}
	return s.Driver
}

// spec is the backend.Spec of a bucket of the profile's store.
func (s storeFile) spec(bucket string) backend.Spec {
	return backend.Spec{Driver: s.driver(), Endpoint: s.Endpoint, Region: s.Region, PathStyle: s.Addressing == "path", Bucket: bucket, AccountKey: s.AccountKey}
}

func (s storeFile) urlOf(bucket string) (string, error) {
	if s.Version != 1 || !storeProfile.MatchString(s.CredentialProfile) || !signingRegion.MatchString(s.Region) {
		return "", errors.New("invalid store version, credential profile or signing region")
	}
	if _, ok := backend.Capabilities(s.driver()); !ok {
		return "", fmt.Errorf("store driver must be one of %s", strings.Join(backend.Drivers, ", "))
	}
	if s.AccountKey && s.driver() != azblob.Driver {
		return "", errors.New("only an azureBlob store takes accountKey")
	}
	if len(bucket) < 3 || len(bucket) > 63 || !bucketName.MatchString(bucket) || net.ParseIP(bucket) != nil {
		return "", errors.New("invalid store bucket name")
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawPath != "" || strings.ContainsAny(s.Endpoint, "?#") {
		return "", errors.New("store endpoint must be an HTTPS origin")
	}
	if s.driver() != s3.Driver {
		// the container or bucket below the account's or the service's endpoint
		if s.Addressing != "" {
			return "", errors.New("only an s3 store takes an addressing")
		}
		u.Path = "/" + bucket
		return u.String(), nil
	}
	switch s.Addressing {
	case "path":
		u.Path = "/" + bucket
	case "virtualHosted":
		if net.ParseIP(u.Hostname()) != nil {
			return "", errors.New("virtual hosted addressing requires a DNS endpoint")
		}
		u.Host = bucket + "." + u.Host
		u.Path = ""
	default:
		return "", errors.New("store addressing must be path or virtualHosted")
	}
	return u.String(), nil
}

type storeOptions struct {
	buckets, objects, files, keys        stringList
	inventory, inventoryDigest, dataSite string
	regions                              func() (backend.Regions, error)
}

func (s *storeOptions) flags(fs *flag.FlagSet) {
	fs.Var(&s.files, "store", "trusted store profile of any driver (repeatable)")
	fs.Var(&s.buckets, "bucket", "repository as <region>/<bucket> (repeatable), at the region's --region-endpoint, of its --driver")
	fs.Var(&s.objects, "object-bucket", "the objects repository of a --bucket's region, <region>/<bucket>: where the objects that runs reference lie")
	s.regions = backend.RegionFlags(fs)
	fs.Func("inventory", "DSSE-signed recovery site inventory", func(path string) error {
		if s.inventory != "" || path == "" {
			return errors.New("supply exactly one nonempty recovery inventory")
		}
		s.inventory = path
		return nil
	})
	fs.Func("inventory-digest", "independently retained SHA-256 of the exact signed site inventory payload", func(pin string) error {
		if s.inventoryDigest != "" || !kitDigest.MatchString(pin) {
			return errors.New("supply exactly one inventory payload SHA-256")
		}
		s.inventoryDigest = pin
		return nil
	})
	fs.Var(&s.keys, "inventory-key", "independently trusted inventory-signing public key (repeatable)")
}

// A site qualification has an explicit scope so an empty or repeated flag cannot broaden it.
func (s *storeOptions) dataSiteFlag(fs *flag.FlagSet) {
	fs.Func("data-site", "read every data object from this signed inventory site alone", func(name string) error {
		if s.dataSite != "" || !signingRegion.MatchString(name) {
			return errors.New("supply one nonempty inventory site ID")
		}
		s.dataSite = name
		return nil
	})
}

func (s storeOptions) present() bool { return len(s.buckets)+len(s.files) > 0 || s.inventory != "" }

func (e *Env) sites(opts storeOptions) ([]site, error) {
	if !opts.present() {
		return nil, usageError{errors.New("name a recovery inventory, --bucket or --store")}
	}
	if opts.dataSite != "" && opts.inventory == "" {
		return nil, usageError{errors.New("--data-site requires a signed inventory")}
	}
	var profiles []storeFile
	if opts.inventory != "" {
		if len(opts.buckets)+len(opts.files) > 0 {
			return nil, usageError{errors.New("use a signed inventory on its own")}
		}
		inventory, err := readInventory(opts.inventory, opts.inventoryDigest, opts.keys)
		if err != nil {
			return nil, usageError{err}
		}
		fmt.Fprintf(e.Err, "Recovery inventory issued %s, %d active and retired sites. Payload %s.\n", inventory.IssuedAt.Format(time.RFC3339), len(inventory.Sites), inventory.PayloadDigest)
		for _, site := range inventory.Sites {
			if opts.dataSite == "" || site.ID == opts.dataSite {
				profiles = append(profiles, site.Store)
			}
		}
		if opts.dataSite != "" {
			if len(profiles) == 0 {
				return nil, usageError{fmt.Errorf("site %q is absent from the signed inventory", opts.dataSite)}
			}
			fmt.Fprintf(e.Err, "Reading point data only from inventory site %s.\n", opts.dataSite)
		}
	} else if len(opts.keys) > 0 || opts.inventoryDigest != "" {
		return nil, usageError{errors.New("inventory trust keys and digest require --inventory")}
	}
	for _, path := range opts.files {
		s, err := readStore(path)
		if err != nil {
			return nil, usageError{fmt.Errorf("store profile %s: %w", path, err)}
		}
		profiles = append(profiles, s)
	}
	var sites []site
	for _, s := range profiles {
		base, err := s.bucketURL()
		if err != nil {
			return nil, usageError{err}
		}
		if _, err := s.objectsURL(); err != nil {
			return nil, usageError{err}
		}
		store := site{location: location{region: s.Region, bucket: s.Bucket, origin: s.Endpoint, objects: s.ObjectBucket}, url: base}
		creds, ok, err := profileCredentials(e.Getenv, s.CredentialProfile)
		switch {
		case err != nil:
			store.accessErr = fmt.Errorf("credentials of profile %s: %w", s.CredentialProfile, err)
		case !ok:
			store.accessErr = fmt.Errorf("missing credentials for profile %s", s.CredentialProfile)
		default:
			// One named site cannot redirect an authenticated operation to another site.
			store.accessErr = e.open(&store, s.spec(s.Bucket), s.spec(s.ObjectBucket), creds, noRedirects)
		}
		sites = append(sites, store)
	}
	if len(opts.objects) > 0 && len(opts.buckets) == 0 {
		return nil, usageError{errors.New("--object-bucket goes with --bucket; a store profile or inventory site names its objectBucket")}
	}
	if len(opts.buckets) > 0 {
		locations, err := parseLocations(opts.buckets, opts.objects)
		if err != nil {
			return nil, usageError{err}
		}
		regions, err := opts.regions()
		if err != nil {
			return nil, usageError{err}
		}
		for _, loc := range locations {
			if err := regions.Require(loc.region); err != nil {
				return nil, usageError{err}
			}
		}
		creds, accessErr := e.credentials()
		for _, loc := range locations {
			s := site{location: loc, accessErr: accessErr}
			spec := regions.Spec(loc.region, loc.bucket)
			s.url = specURL(spec)
			if accessErr == nil {
				s.accessErr = e.open(&s, spec, regions.Spec(loc.region, loc.objects), creds, nil)
			}
			sites = append(sites, s)
		}
	}
	return sites, nil
}

// noRedirects is the HTTP client of a store profile's site, which follows no redirect.
var noRedirects = &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// open opens a site's repository and, when objects names a bucket, its objects repository, through their driver.
func (e *Env) open(s *site, repo, objects backend.Spec, creds store.Credentials, client *http.Client) error {
	open := e.Open
	if open == nil {
		open = backend.Open
	}
	repo.HTTP, objects.HTTP = client, client
	var err error
	if s.repo, err = open(repo, creds); err != nil {
		return err
	}
	if objects.Bucket != "" {
		s.objectStore, err = open(objects, creds)
	}
	return err
}

// specURL is a bucket's base URL: an s3 bucket's as its addressing names it, another driver's below its endpoint.
func specURL(spec backend.Spec) string {
	if spec.Driver == s3.Driver {
		if a, err := s3.ParseAddress(spec.Endpoint, spec.PathStyle); err == nil {
			return a.Bucket(spec.Bucket)
		}
	}
	return strings.TrimSuffix(spec.Endpoint, "/") + "/" + spec.Bucket
}

// profileCredentials reads a store profile's key from YOINK_STORE_<profile>_ACCESS_KEY and _SECRET_KEY, or its client
// identity from _TENANT_ID, _CLIENT_ID and _CLIENT_SECRET or _FEDERATED_TOKEN_FILE, as backend.EnvCredentials reads the
// standard variables.
func profileCredentials(getenv func(string) string, profile string) (store.Credentials, bool, error) {
	names := map[string]string{s3.EnvAccessKey: "ACCESS_KEY", s3.EnvSecretKey: "SECRET_KEY", backend.EnvTenant: "TENANT_ID",
		backend.EnvClient: "CLIENT_ID", backend.EnvClientSecret: "CLIENT_SECRET", backend.EnvFederatedToken: "FEDERATED_TOKEN_FILE"}
	return backend.EnvCredentials(func(name string) string {
		if suffix, ok := names[name]; ok {
			return getenv("YOINK_STORE_" + profile + "_" + suffix)
		}
		return ""
	})
}

func (l location) String() string {
	if l.origin != "" {
		return fmt.Sprintf("%s (%s/%s)", l.origin, l.region, l.bucket)
	}
	return l.region + "/" + l.bucket
}

// s3Bucket is the S3 bucket of a site for a command that reads what only S3 answers: a version's legal hold through
// GetObjectLegalHold and the recall of S3's archive storage classes through RestoreObject.
func (s site) s3Bucket(command string) (*s3.Bucket, error) {
	b, ok := s.repo.(*s3.Bucket)
	if !ok {
		return nil, fmt.Errorf("%s reads S3 Object Lock legal holds and S3 archive recalls; site %s is of driver %s", command, s.location, s.repo.Capabilities().Driver)
	}
	return b, nil
}

func (s site) list(ctx context.Context, prefix string) ([]store.Object, error) {
	if s.accessErr != nil {
		return nil, s.accessErr
	}
	return s.repo.List(ctx, prefix)
}
