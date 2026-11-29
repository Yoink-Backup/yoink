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

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type site struct {
	location
	client    *s3.Client
	accessErr error
}

type storeFile struct {
	Version           int    `json:"version"`
	Endpoint          string `json:"endpoint"`
	Region            string `json:"region"`
	Bucket            string `json:"bucket"`
	Addressing        string `json:"addressing"`
	CredentialProfile string `json:"credentialProfile"`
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

func (s storeFile) urlOf(bucket string) (string, error) {
	if s.Version != 1 || !storeProfile.MatchString(s.CredentialProfile) || !signingRegion.MatchString(s.Region) {
		return "", errors.New("invalid store version, credential profile or signing region")
	}
	if len(bucket) < 3 || len(bucket) > 63 || !bucketName.MatchString(bucket) || net.ParseIP(bucket) != nil {
		return "", errors.New("invalid store bucket name")
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawPath != "" || strings.ContainsAny(s.Endpoint, "?#") {
		return "", errors.New("store endpoint must be an HTTPS origin")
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
	addresses                            func() (s3.Addresses, error)
}

func (s *storeOptions) flags(fs *flag.FlagSet) {
	fs.Var(&s.files, "store", "trusted generic S3 store profile (repeatable)")
	fs.Var(&s.buckets, "bucket", "repository as <region>/<bucket> (repeatable), at the region's --s3-endpoint")
	fs.Var(&s.objects, "object-bucket", "the objects repository of a --bucket's region, <region>/<bucket>: where the objects that runs reference lie")
	s.addresses = s3.AddressFlags(fs)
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
		objectsBase, err := s.objectsURL()
		if err != nil {
			return nil, usageError{err}
		}
		prefix := "YOINK_STORE_" + s.CredentialProfile + "_"
		creds := store.Credentials{AccessKey: e.Getenv(prefix + "ACCESS_KEY"), SecretKey: e.Getenv(prefix + "SECRET_KEY")}
		store := site{location: location{region: s.Region, bucket: s.Bucket, origin: s.Endpoint, objects: s.ObjectBucket}}
		if creds.AccessKey == "" || creds.SecretKey == "" {
			store.accessErr = fmt.Errorf("missing credentials for profile %s", s.CredentialProfile)
		} else {
			store.client = e.Client(s.Region, func(bucket string) string {
				if objectsBase != "" && bucket == s.ObjectBucket {
					return objectsBase
				}
				return base
			}, creds)
			// One named site cannot redirect an authenticated operation to another site.
			client := *store.client.HTTP
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			store.client.HTTP = &client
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
		addresses, err := opts.addresses()
		if err != nil {
			return nil, usageError{err}
		}
		for _, loc := range locations {
			if err := addresses.Require(loc.region); err != nil {
				return nil, usageError{err}
			}
		}
		creds, accessErr := e.credentials()
		for _, loc := range locations {
			s := site{location: loc, accessErr: accessErr}
			if accessErr == nil {
				s.client = e.Client(loc.region, addresses[loc.region].Bucket, creds)
			}
			sites = append(sites, s)
		}
	}
	return sites, nil
}

func (l location) String() string {
	if l.origin != "" {
		return fmt.Sprintf("%s (%s/%s)", l.origin, l.region, l.bucket)
	}
	return l.region + "/" + l.bucket
}

func (s site) list(ctx context.Context, prefix string) ([]store.Object, error) {
	if s.accessErr != nil {
		return nil, s.accessErr
	}
	return s.client.List(ctx, s.bucket, prefix)
}
