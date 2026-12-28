package serve

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// bundleDeps is what the bundle command takes from outside: tests replace it.
type bundleDeps struct {
	// runtimes are the JSON of every BackupRuntime and ClusterBackupRuntime of the cluster.
	runtimes   func(context.Context) ([][]byte, error)
	pull       runtimebundle.PullImage
	executable func() (string, error)
	open       func(backend.Spec, store.Credentials) (store.Store, error)
	getenv     func(string) string
	now        func() time.Time
}

var errNoEnvCredentials = errors.New("the key comes from " + s3.EnvAccessKey + " and " + s3.EnvSecretKey + ", or a client identity from " +
	backend.EnvTenant + ", " + backend.EnvClient + " and " + backend.EnvClientSecret + " or " + backend.EnvFederatedToken)

// runBundle assembles the cluster's recovery bundle (runtimebundle.Bundle): every runtime image the cluster's
// procedures declare and every --image, pulled in its declared registry order (crane, as materialize-runtime) unless every store holds
// it already, and this program itself, and publishes it into each --bucket (bundlestore). It prints the bundle's
// directory in the stores and the SHA-256 of its bundle.json. An image no source supplies is left out and reported,
// and the command then fails after publishing the rest, so one broken declaration never holds back the others.
func runBundle(ctx context.Context, args []string, out, diagnostics io.Writer, deps bundleDeps) error {
	fs := flagset.New("bundle", flag.ContinueOnError)
	fs.SetOutput(diagnostics)
	cluster := fs.String("cluster", "", "the cluster's name, the bundles' directory in the stores")
	var buckets list
	fs.Var(&buckets, "bucket", "a bundle store as <region>/<bucket>, at the region's --region-endpoint, of its --driver (repeatable)")
	regionFlags := backend.RegionFlags(fs)
	var lockDays list
	fs.Var(&lockDays, "lock-days", "<region>=<days>: the lock a gcs region's driver sets on each write, at least as long as the longest retention of the points (repeatable)")
	parent := fs.String("stage-in", "", "private scratch directory for the pulled images and the assembled bundle")
	timeout := fs.Duration("source-timeout", 10*time.Minute, "maximum time to acquire and verify one image from one source")
	relock := fs.Duration("relock-within", 365*24*time.Hour, "write a blob again when its lock ends within this window")
	var extra list
	fs.Var(&extra, "image", "a further image to keep, <repository>[:tag]@sha256:<digest>, such as the platform's own; the same digest again names another source, tried in order (repeatable)")
	imagePlatform := fs.String("image-platform", "linux/"+runtime.GOARCH, "the platform of the --image images")
	var required []requiredImage
	fs.Func("require", "an image a point needs, <digest>=<platform>, which every store must hold (repeatable)", func(value string) error {
		digest, platform, ok := strings.Cut(value, "=")
		if !ok || !runtimebundle.ValidImagePin(digest, platform) {
			return fmt.Errorf("%q must be <sha256 digest>=<Linux platform>", value)
		}
		required = append(required, requiredImage{digest, platform})
		return nil
	})
	runtimesFile := fs.String("runtimes", "", "a JSON array of the runtimes to bundle, as the coordinator gives them (default: every runtime of the cluster)")
	summaryFile := fs.String("summary", "", "write the run's summary (bundlestore.Summary) as JSON into this file, such as the container's termination message")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		return err
	}
	if fs.NArg() != 0 || *cluster == "" || len(buckets) == 0 || *parent == "" {
		return errors.New("bundle requires --cluster, --bucket and --stage-in")
	}
	if *relock < 0 {
		return errors.New("--relock-within must be nonnegative")
	}
	if *timeout <= 0 {
		return errors.New("--source-timeout must be positive")
	}
	regions, err := regionFlags()
	if err != nil {
		return err
	}
	days, err := backend.LockDays(lockDays)
	if err != nil {
		return err
	}
	creds, ok, err := backend.EnvCredentials(deps.getenv)
	if err != nil {
		return err
	}
	if !ok {
		return errNoEnvCredentials
	}
	var stores []bundlestore.Store
	for _, b := range buckets {
		region, bucket, ok := strings.Cut(b, "/")
		if !ok || region == "" || bucket == "" || strings.Contains(bucket, "/") {
			return fmt.Errorf("--bucket %q is no <region>/<bucket>", b)
		}
		if err := regions.Require(region); err != nil {
			return err
		}
		spec, err := regions.WriteSpec(region, bucket, days)
		if err != nil {
			return err
		}
		delete(days, region)
		st, err := deps.open(spec, creds)
		if err != nil {
			return fmt.Errorf("--bucket %s: %w", b, err)
		}
		stores = append(stores, bundlestore.Bucket{Store: st, Name: b})
	}
	if len(days) > 0 {
		return fmt.Errorf("--lock-days names the regions %v, which no --bucket does", slices.Sorted(maps.Keys(days)))
	}
	var raws [][]byte
	if *runtimesFile != "" {
		raws, err = readRuntimes(*runtimesFile)
	} else {
		raws, err = deps.runtimes(ctx)
	}
	if err != nil {
		return fmt.Errorf("the cluster's runtimes: %w", err)
	}
	declared, err := declaredImages(raws, extra, *imagePlatform)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(*parent, "yoink-bundle-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	now := deps.now().UTC()
	b := runtimebundle.Bundle{Version: 1, Cluster: *cluster, Created: now}
	var pulled []runtimebundle.BundleImage
	var missing []string
	for _, d := range declared {
		stored, err := bundlestore.FreshImage(ctx, stores, d.digest, d.platform, d.ref(), now, *relock)
		if err != nil {
			return err
		}
		if stored != nil {
			b.Images = append(b.Images, *stored)
			continue
		}
		image, err := pullImage(ctx, dir, *parent, d, *timeout, deps.pull, diagnostics)
		if err != nil {
			fmt.Fprintf(diagnostics, "image %s (%s): %v\n", d.digest, d.ref(), err)
			missing = append(missing, d.digest+"="+d.platform)
			continue
		}
		b.Images = append(b.Images, image)
		pulled = append(pulled, image)
	}
	exe, err := deps.executable()
	if err != nil {
		return err
	}
	if b.Binary, err = runtimebundle.AddBinary(dir, exe, runtime.GOOS+"/"+runtime.GOARCH); err != nil {
		return err
	}
	if _, err := runtimebundle.Write(dir, b); err != nil {
		return err
	}
	prefix, digest, err := bundlestore.Publish(ctx, dir, b, pulled, stores, now, *relock, diagnostics)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s%s %s\n", prefix, runtimebundle.BundleName, digest)
	requiredMissing, err := missingRequired(ctx, stores, b.Images, required)
	if err != nil {
		return err
	}
	if *summaryFile != "" {
		raw, err := bundleReport(bundlestore.NewSummary(prefix, digest, len(b.Images), missing, requiredMissing))
		if err != nil {
			return err
		}
		if err := os.WriteFile(*summaryFile, raw, 0o600); err != nil {
			return err
		}
	}
	var failures []error
	if len(missing) > 0 {
		failures = append(failures, fmt.Errorf("the bundle lacks %d of %d images that no declared source supplied: %s", len(missing), len(declared), strings.Join(missing, ", ")))
	}
	if len(requiredMissing) > 0 {
		failures = append(failures, fmt.Errorf("the stores lack %d image(s) that points need: %s", len(requiredMissing), strings.Join(requiredMissing, ", ")))
	}
	return errors.Join(failures...)
}

// bundleReport keeps the counts and bundle identity when a container cannot report all the
// missing image names. The coordinator uses required image names to mark affected recovery points.
func bundleReport(s bundlestore.Summary) ([]byte, error) {
	for {
		raw, err := json.Marshal(s)
		if err != nil || len(raw) <= reportLimit {
			return raw, err
		}
		switch {
		case len(s.Missing) > 0:
			s.Missing = s.Missing[:len(s.Missing)-1]
		case len(s.RequiredMissing) > 0:
			s.RequiredMissing = s.RequiredMissing[:len(s.RequiredMissing)-1]
		default:
			return nil, errors.New("bundle identity exceeds the termination message limit")
		}
	}
}

// readRuntimes reads a JSON array of runtime declarations.
func readRuntimes(path string) ([][]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	raws := make([][]byte, len(items))
	for i, item := range items {
		raws[i] = item
	}
	return raws, nil
}

type requiredImage struct {
	digest, platform string
}

// missingRequired are the required images (<digest>=<platform>) that neither the bundle holds nor every store.
func missingRequired(ctx context.Context, stores []bundlestore.Store, held []runtimebundle.BundleImage, required []requiredImage) ([]string, error) {
	if len(required) == 0 {
		return nil, nil
	}
	outstanding := make(map[requiredImage]bool, len(required))
	for _, r := range required {
		outstanding[r] = true
	}
	for _, image := range held {
		delete(outstanding, requiredImage{image.Digest, image.Platform})
	}

	var missing []string
	for _, r := range required {
		if !outstanding[r] {
			continue
		}
		delete(outstanding, r)
		stored, err := bundlestore.FreshImage(ctx, stores, r.digest, r.platform, "", time.Time{}, 0)
		if err != nil {
			return nil, err
		}
		if stored == nil {
			missing = append(missing, r.digest+"="+r.platform)
		}
	}
	return missing, nil
}

// declaredImage is one image the bundle keeps: its digest, platform and registries in the order they are tried.
type declaredImage struct {
	digest, platform string
	registries       []string
}

// declaredImages are the images of the cluster's runtimes (their registry sources, in order) and the --image images,
// once each, sorted.
func declaredImages(raws [][]byte, extra []string, extraPlatform string) ([]declaredImage, error) {
	byKey := map[string]*declaredImage{}
	add := func(digest, platform, registry string) {
		key := digest + " " + platform
		d := byKey[key]
		if d == nil {
			d = &declaredImage{digest: digest, platform: platform}
			byKey[key] = d
		}
		if registry != "" && !slices.Contains(d.registries, registry) {
			d.registries = append(d.registries, registry)
		}
	}
	for i, raw := range raws {
		var r struct {
			Spec struct {
				Image runtimebundle.ImageDeclaration
			}
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("runtime declaration %d: %w", i+1, err)
		}
		image := r.Spec.Image
		if err := image.Validate(); err != nil {
			return nil, fmt.Errorf("runtime declaration %d: %w", i+1, err)
		}
		add(image.Digest, image.Platform, "")
		for _, s := range image.Sources {
			add(image.Digest, image.Platform, s.Registry)
		}
	}
	for _, ref := range extra {
		name, digest, ok := strings.Cut(ref, "@")
		if !ok || !runtimebundle.ValidImagePin(digest, extraPlatform) {
			return nil, fmt.Errorf("--image %q and --image-platform %q must name a SHA-256 digest and a Linux platform", ref, extraPlatform)
		}
		// a tag beside the digest is informational: the digest pins the image
		if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
			name = name[:i]
		}
		if !runtimebundle.ValidRegistryRepository(name) {
			return nil, fmt.Errorf("--image %q names an invalid registry repository", ref)
		}
		add(digest, extraPlatform, name)
	}
	out := make([]declaredImage, 0, len(byKey))
	for _, d := range byKey {
		out = append(out, *d)
	}
	slices.SortFunc(out, func(a, b declaredImage) int { return strings.Compare(a.digest+" "+a.platform, b.digest+" "+b.platform) })
	return out, nil
}

func (d declaredImage) ref() string {
	if len(d.registries) == 0 {
		return ""
	}
	return d.registries[0]
}

// pullImage stages one image through its registries (runtimebundle.MaterializeImage, which verifies every byte) and
// adds it to the bundle directory.
func pullImage(ctx context.Context, dir, parent string, d declaredImage, timeout time.Duration, pull runtimebundle.PullImage, diagnostics io.Writer) (runtimebundle.BundleImage, error) {
	staged, err := runtimebundle.MaterializeImage(ctx, d.digest, d.platform, d.registries, parent, timeout, pull, diagnostics)
	if err != nil {
		return runtimebundle.BundleImage{}, err
	}
	defer os.RemoveAll(staged)
	return runtimebundle.AddImage(ctx, dir, staged, d.digest, d.platform, d.ref())
}

// clusterRuntimes lists every BackupRuntime and ClusterBackupRuntime of the cluster as JSON.
func clusterRuntimes(ctx context.Context) ([][]byte, error) {
	_, dyn, err := inCluster()
	if err != nil {
		return nil, err
	}
	var raws [][]byte
	for _, resource := range []string{"backupruntimes", "clusterbackupruntimes"} {
		list, err := dyn.Resource(api.DataSets.GroupVersion().WithResource(resource)).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		for _, item := range list.Items {
			raw, err := item.MarshalJSON()
			if err != nil {
				return nil, err
			}
			raws = append(raws, raw)
		}
	}
	return raws, nil
}
