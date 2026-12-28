package archiveserver

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/spf13/pflag"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/server/options"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/validate"
)

// Run is the in-cluster command `yoink api`: the archive API server, authenticated and authorized by the cluster's API server
// (delegation: the front proxy's client certificate, TokenReview and SubjectAccessReview), keeping its logs in one
// bucket of any driver at --log-site with the key in --log-key-dir/<log site> and decrypting them with the age identity derived from the
// seed in --identity-seed, and reading the cluster's recovery points from the repositories of --points with the
// read-only catalog identity's key in --catalog-key-dir, which is never the log bucket's, and serving downloads of
// their files through the broker at --broker, which alone decrypts them (download.go). Both keys are read from their
// files at every use, so a rotated key needs no restart. Asked for help, it returns flag.ErrHelp.
//
// The API server's own options add their flags to a pflag set; the command parses them with the set of
// internal/flagset, which takes the same values, so `yoink check-deployment` checks a deployment's arguments with exactly
// the flags the command parses.
//
// When ctx ends, the server fails /readyz and keeps serving for --stop-delay (stopDelay by default) before it stops
// listening (the API server library's shutdown delay), so the endpoints drop it first and a rollout refuses no request.
func Run(ctx context.Context, args []string, stopDelay time.Duration) error {
	fs := pflag.NewFlagSet("api", pflag.ContinueOnError)
	secure := options.NewSecureServingOptions().WithLoopback()
	secure.BindPort = 8443
	authn := options.NewDelegatingAuthenticationOptions()
	authz := options.NewDelegatingAuthorizationOptions()
	secure.AddFlags(fs)
	authn.AddFlags(fs)
	authz.AddFlags(fs)
	bucket := fs.String("bucket", "", "the cluster's log bucket")
	region := fs.String("region", "", "the bucket's region")
	endpoints := fs.StringArray("region-endpoint", nil, "<region>=<base URL>: the object storage of a region, of the log bucket's and of every repository's (repeatable)")
	pathStyle := fs.Bool("s3-path-style", false, "address buckets by path (<base URL>/<bucket>) instead of by host name (<bucket>.<host>)")
	drivers := fs.StringArray("driver", nil, "<site>=<driver>: the backend of a site's repositories, "+strings.Join(backend.Drivers, ", ")+" (default s3; repeatable)")
	accountKeys := fs.StringArray("account-key", nil, "<site>: an azureBlob site whose catalog key is the storage account's key instead of a client identity (repeatable)")
	logKeyDir := fs.String("log-key-dir", "", "the log bucket's key: a directory <site> (--log-site's) with its key files")
	logSite := fs.String("log-site", "", "the log bucket's site, whose --driver reaches it (default: --region, a site named like its region); the bucket lies in --region")
	seedFile := fs.String("identity-seed", "", "the file of the seed the logs' age identity is derived from: at least 32 random characters")
	cluster := fs.String("cluster", "", "the cluster's name, the first part of its points' keys in the repositories")
	pointRepos := fs.StringArray("points", nil, "a repository of the cluster's points, <site>=<bucket>; once per site")
	objectRepos := fs.StringArray("objects", nil, "the objects repository of a site of --points, <site>=<bucket>: where the objects that points reference lie; without it such a point's copy there is Unverified")
	siteRegions := fs.StringArray("site", nil, "<site>=<region>: the region of a site of --points, whose --region-endpoint serves its repositories (repeatable; default: the region named like the site)")
	catalogKeyDir := fs.String("catalog-key-dir", "", "the catalog identity's keys, which may only list and read the repositories: per site of --points a directory <site> with the files access_key and secret_key")
	stop := fs.Duration("stop-delay", stopDelay, "how long the server keeps taking requests, its readiness failing, after it is told to stop and before it drains")
	brokerURL := fs.String("broker", "", "the broker's address, which decrypts the points' files for their downloads (recoverypoints/download); empty serves no download")
	brokerToken := fs.String("broker-token-file", "/var/run/secrets/backup-broker/token", "the server's projected ServiceAccount token for the broker (audience backup-broker)")
	selfSigned := fs.StringSlice("self-signed-for", nil, "a lab's: serve a self-signed certificate for these names instead of --tls-cert-file")
	parsed := flagset.New("api", flag.ContinueOnError)
	fs.VisitAll(func(f *pflag.Flag) { parsed.Var(f.Value, f.Name, f.Usage) })
	if err := flagset.Parse(parsed, args, os.Stdout); err != nil {
		return err
	}
	if parsed.NArg() > 0 {
		return fmt.Errorf("yoink api takes no arguments: %v", parsed.Args())
	}
	switch {
	case *bucket == "":
		return errors.New("yoink api needs --bucket")
	case *region == "":
		return errors.New("yoink api needs --region")
	case *seedFile == "":
		return errors.New("yoink api needs --identity-seed")
	case *logKeyDir == "":
		return errors.New("yoink api needs --log-key-dir")
	case *cluster == "":
		return errors.New("yoink api needs --cluster")
	}
	repos, err := parseRepositories(*pointRepos, *objectRepos)
	if err != nil {
		return err
	}
	regionOf, err := parseSites(*siteRegions, repos)
	if err != nil {
		return err
	}
	addresses, err := s3.ParseAddresses(*endpoints, *pathStyle)
	if err != nil {
		return err
	}
	if *logSite == "" {
		*logSite = *region
	}
	if _, ok := regionOf[*logSite]; !ok {
		regionOf[*logSite] = *region
	}
	regions := []string{*region}
	for _, r := range repos {
		regions = append(regions, regionOf[r.Site])
	}
	if err := addresses.Require(regions...); err != nil {
		return err
	}
	if *catalogKeyDir == "" {
		return errors.New("yoink api needs --catalog-key-dir")
	}
	backends, err := parseBackends(*drivers, *accountKeys, addresses, regionOf)
	if err != nil {
		return err
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	logKey, err := config.Key(*logKeyDir, *logSite)
	if err != nil {
		return fmt.Errorf("the log bucket's key: %w", err)
	}
	for _, r := range repos {
		catalogKey, err := config.Key(*catalogKeyDir, r.Site)
		if err != nil {
			return fmt.Errorf("the catalog identity's key: %w", err)
		}
		if sameIdentity(catalogKey, logKey) {
			return errors.New("the catalog identity of --catalog-key-dir must be another identity than the log bucket's")
		}
	}
	identity, err := readSeedIdentity(*seedFile)
	if err != nil {
		return err
	}
	if len(*selfSigned) > 0 {
		if secure.ServerCert.CertKey.CertFile != "" {
			return errors.New("--self-signed-for and --tls-cert-file exclude each other")
		}
		secure.ServerCert.CertDirectory = os.TempDir()
		if err := secure.MaybeDefaultWithSelfSignedCerts((*selfSigned)[0], *selfSigned, nil); err != nil {
			return err
		}
	} else if secure.ServerCert.CertKey.CertFile == "" {
		return errors.New("yoink api serves the certificate of --tls-cert-file and --tls-private-key-file")
	}
	if errs := append(append(secure.Validate(), authn.Validate()...), authz.Validate()...); len(errs) > 0 {
		return errors.Join(errs...)
	}
	generic := genericapiserver.NewRecommendedConfig(Codecs)
	generic.ShutdownDelayDuration = *stop
	if err := secure.ApplyTo(&generic.SecureServing, &generic.LoopbackClientConfig); err != nil {
		return err
	}
	if err := authn.ApplyTo(&generic.Authentication, generic.SecureServing, nil); err != nil {
		return err
	}
	if err := authz.ApplyTo(&generic.Authorization); err != nil {
		return err
	}
	kube, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(kube)
	if err != nil {
		return err
	}
	points := &archive.Points{Cluster: *cluster, Repositories: repos, DataSets: clusterDataSets{dyn},
		Open: keyStores(addresses, regionOf, backends, *catalogKeyDir)}
	store := logStore(keyStores(addresses, regionOf, backends, *logKeyDir), *logSite, *bucket, identity)
	c := Config{Store: store, Points: points}
	if *brokerURL != "" {
		// no overall timeout: a download streams for as long as its range takes, within the API server's request timeout
		c.Downloads = &broker.Client{URL: *brokerURL, TokenFile: *brokerToken, HTTP: &http.Client{}}
	}
	server, err := NewServer(generic, c)
	if err != nil {
		return err
	}
	return server.PrepareRun().RunWithContext(ctx)
}

// keyStores opens the buckets of an identity whose keys lie in dir, per site a directory <site> with its key files
// (config.Key): a site of backends by its driver, every other one as an S3 bucket at the site's region. It reads the
// site's key again at every use, so a rotated key needs no restart.
func keyStores(addresses s3.Addresses, regionOf map[string]string, backends map[string]backend.Spec, dir string) func(site, bucket string) (store.Store, error) {
	return func(site, bucket string) (store.Store, error) {
		key, err := config.Key(dir, site)
		if err != nil {
			return nil, err
		}
		if spec, ok := backends[site]; ok {
			spec.Bucket = bucket
			return backend.Open(spec, key)
		}
		c, err := addresses.Client(regionOf[site], key)
		if err != nil {
			return nil, err
		}
		return c.Bucket(bucket), nil
	}
}

// parseSites reads --site <site>=<region>; a site of the repositories that no --site names lies in the region named
// like it.
func parseSites(values []string, repos []archive.Repository) (map[string]string, error) {
	out := map[string]string{}
	for _, v := range values {
		site, region, ok := strings.Cut(v, "=")
		if !ok || site == "" || region == "" {
			return nil, fmt.Errorf("--site takes <site>=<region>, not %q", v)
		}
		if _, twice := out[site]; twice {
			return nil, fmt.Errorf("--site names the site %s twice", site)
		}
		out[site] = region
	}
	for _, r := range repos {
		if out[r.Site] == "" {
			out[r.Site] = r.Site
		}
	}
	return out, nil
}

// logStore is the store of the log bucket at its site, opened by the site's driver with the site's key, read again at
// every request.
func logStore(open func(site, bucket string) (store.Store, error), site, bucket string, identity *age.X25519Identity) archive.Store {
	return archive.Store{Identity: identity, Open: func() (store.Store, error) { return open(site, bucket) }}
}

// sameIdentity says whether two keys are one identity's: the same access key or the same client.
func sameIdentity(a, b store.Credentials) bool {
	return (a.AccessKey != "" && a.AccessKey == b.AccessKey) || (a.Client != "" && a.Client == b.Client && a.Tenant == b.Tenant)
}

// readSeedIdentity derives the log store's age identity from the seed in a file, its line end left out.
func readSeedIdentity(file string) (*age.X25519Identity, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	seed := bytes.TrimRight(raw, "\r\n")
	if len(seed) < repository.MasterBytes {
		return nil, fmt.Errorf("the identity seed in %s holds %d bytes, fewer than %d", file, len(seed), repository.MasterBytes)
	}
	// the label of the derivation, which every kept log is encrypted with, stays the one it was made with
	return repository.DerivedIdentity(seed, "yoink-api log store v1", "")
}

// parseRepositories reads the repositories of --points, <site>=<bucket>, one per site.
func parseRepositories(values, objects []string) ([]archive.Repository, error) {
	if len(values) == 0 {
		return nil, errors.New("yoink api needs --points <site>=<bucket> for each repository of the cluster's points")
	}
	var out []archive.Repository
	seen := map[string]bool{}
	for _, v := range values {
		site, bucket, ok := strings.Cut(v, "=")
		if !ok || site == "" || bucket == "" {
			return nil, fmt.Errorf("--points takes <site>=<bucket>, not %q", v)
		}
		if seen[site] {
			return nil, fmt.Errorf("--points names the site %s twice", site)
		}
		seen[site] = true
		out = append(out, archive.Repository{Site: site, Bucket: bucket})
	}
	for _, v := range objects {
		site, bucket, ok := strings.Cut(v, "=")
		i := slices.IndexFunc(out, func(r archive.Repository) bool { return r.Site == site })
		switch {
		case !ok || site == "" || bucket == "":
			return nil, fmt.Errorf("--objects takes <site>=<bucket>, not %q", v)
		case i < 0:
			return nil, fmt.Errorf("--objects names the site %s, which --points does not", site)
		case out[i].Objects != "":
			return nil, fmt.Errorf("--objects names the site %s twice", site)
		}
		out[i].Objects = bucket
	}
	return out, nil
}

// clusterDataSets asks the cluster's API server, with the server's own ServiceAccount, for a namespace's DataSet.
type clusterDataSets struct{ client dynamic.Interface }

// DataSet says whether the DataSet exists and its UID; an answer other than NotFound is an error.
func (c clusterDataSets) DataSet(ctx context.Context, namespace, name string) (string, bool, error) {
	ds, err := c.client.Resource(api.DataSets).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(ds.GetUID()), true, nil
}

// parseBackends reads --driver <site>=<driver> and --account-key <site>: the sites whose repositories another driver
// than s3 reaches, at the endpoint of the site's region.
func parseBackends(drivers, accountKeys []string, addresses s3.Addresses, regionOf map[string]string) (map[string]backend.Spec, error) {
	out := map[string]backend.Spec{}
	named := map[string]bool{}
	for _, v := range drivers {
		site, driver, ok := strings.Cut(v, "=")
		if !ok || site == "" || !slices.Contains(backend.Drivers, driver) {
			return nil, fmt.Errorf("--driver takes <site>=<driver> of %s, not %q", strings.Join(backend.Drivers, ", "), v)
		}
		if named[site] {
			return nil, fmt.Errorf("--driver names the site %s twice", site)
		}
		named[site] = true
		if driver == s3.Driver {
			continue
		}
		a, ok := addresses[regionOf[site]]
		if !ok {
			return nil, fmt.Errorf("--driver %s: no endpoint of the site's region", site)
		}
		out[site] = backend.Spec{Driver: driver, Endpoint: a.Base(), Region: regionOf[site]}
	}
	for _, site := range accountKeys {
		spec, ok := out[site]
		if !ok {
			return nil, fmt.Errorf("--account-key %s: no --driver of another backend than s3 names the site", site)
		}
		spec.AccountKey = true
		out[site] = spec
	}
	return out, nil
}
