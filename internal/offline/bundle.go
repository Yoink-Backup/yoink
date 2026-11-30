package offline

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
)

// verifyBundle checks a recovery bundle directory (runtimebundle.VerifyBundle): its bundle.json against the SHA-256
// a person recorded, the binary and every image.
func (e *Env) verifyBundle(ctx context.Context, args []string) error {
	fs := flagset.New("verify-bundle", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	dir := fs.String("bundle", "", "the recovery bundle's directory")
	digest := fs.String("digest", "", "the SHA-256 of its bundle.json from independent recovery records")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *dir == "" {
		return usageError{errors.New("verify-bundle needs --bundle")}
	}
	b, got, err := runtimebundle.VerifyBundle(ctx, *dir, *digest)
	if err != nil {
		return err
	}
	e.reportBundle(b, got, *digest)
	return nil
}

func (e *Env) reportBundle(b runtimebundle.Bundle, digest, recorded string) {
	if b.Newer() {
		fmt.Fprintf(e.Err, "warning: the bundle has format %d, newer than this program writes; it checked what it knows of it\n", b.Version)
	}
	if recorded == "" {
		fmt.Fprintf(e.Err, "warning: no --digest given: compare %s with your recovery records\n", digest)
	}
	fmt.Fprintf(e.Out, "verified bundle %s of cluster %s, created %s: binary %s %s (%d bytes), %d images\n",
		digest, b.Cluster, b.Created.Format("2006-01-02T15:04:05Z"), b.Binary.Platform, b.Binary.Digest, b.Binary.Size, len(b.Images))
	for _, image := range b.Images {
		fmt.Fprintf(e.Out, "  %s %s %s\n", image.Digest, image.Platform, image.Ref)
	}
}

// fetchBundle downloads a cluster's recovery bundle from the first store that holds it into an empty directory and
// verifies it.
func (e *Env) fetchBundle(ctx context.Context, args []string) error {
	fs := flagset.New("fetch-bundle", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	var stores storeOptions
	stores.flags(fs)
	cluster := fs.String("cluster", "", "the cluster whose newest bundle to fetch")
	prefix := fs.String("bundle", "", "the bundle's directory in the store, bundles/<cluster>/<time>/ (default: the cluster's newest)")
	digest := fs.String("digest", "", "the SHA-256 of its bundle.json from independent recovery records")
	to := fs.String("to", "", "an empty directory for the bundle")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *to == "" || (*cluster == "") == (*prefix == "") {
		return usageError{errors.New("fetch-bundle needs --to and either --cluster or --bundle")}
	}
	if entries, err := os.ReadDir(*to); err != nil || len(entries) != 0 {
		return usageError{fmt.Errorf("--to %s must be an existing empty directory", *to)}
	}
	sites, err := e.sites(stores)
	if err != nil {
		return err
	}
	var failures []error
	for _, s := range sites {
		if s.accessErr != nil {
			failures = append(failures, fmt.Errorf("%s: %w", s.location, s.accessErr))
			continue
		}
		src := bundlestore.S3{Client: s.client, Region: s.region, Bucket: s.bucket}
		dir := *prefix
		if dir == "" {
			if dir, err = bundlestore.Newest(ctx, src, *cluster); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", s.location, err))
				continue
			}
		}
		b, got, err := bundlestore.Fetch(ctx, src, dir, *to, *digest)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", s.location, err))
			if cleanErr := cleanDir(*to); cleanErr != nil {
				return errors.Join(append(failures, cleanErr)...)
			}
			continue
		}
		fmt.Fprintf(e.Err, "fetched %s from %s\n", dir, s.location)
		e.reportBundle(b, got, *digest)
		return nil
	}
	return errors.Join(append([]error{errors.New("no store supplied a bundle that verifies")}, failures...)...)
}

// cleanDir empties a directory the command filled, for the next store's attempt.
func cleanDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
