package runtimebundle

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// PullImage writes the requested platform image to an empty OCI layout directory.
type PullImage func(ctx context.Context, registry, digest, platform, dest string) error

type imageSource struct {
	Registry       string `json:"registry"`
	RecoveryBundle *bool  `json:"recoveryBundle"`
}

// ImageDeclaration names a runtime image pin and its ordered recovery sources.
type ImageDeclaration struct {
	Digest   string        `json:"digest"`
	Platform string        `json:"platform"`
	Sources  []imageSource `json:"sources"`
}

var registrySource = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*|\[[a-f0-9:]+\])(:[0-9]+)?(/[a-z0-9]+(([.]|_{1,2}|-+)[a-z0-9]+)*)+$`)
var linuxPlatform = regexp.MustCompile(`^linux/[a-z0-9]+(/[a-z0-9][a-z0-9._-]*)?$`)

// ValidRegistryRepository reports whether a repository can supply a pinned runtime image.
func ValidRegistryRepository(name string) bool {
	return len(name) <= 512 && registrySource.MatchString(name)
}

func declaredImage(raw []byte, pin string) (ImageDeclaration, error) {
	var decl struct {
		APIVersion, Kind string
		Metadata         struct {
			Name, Namespace, UID string
			Generation           int64
		}
		Spec struct{ Image ImageDeclaration }
	}
	if len(raw) > 1<<20 || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != pin {
		return ImageDeclaration{}, errors.New("frozen runtime size or digest mismatch")
	}
	if err := json.Unmarshal(raw, &decl); err != nil {
		return ImageDeclaration{}, err
	}
	meta := decl.Metadata
	if !api.FrozenAPIVersion(decl.APIVersion) || meta.Name == "" || meta.UID == "" || meta.Generation < 1 || !(decl.Kind == "BackupRuntime" && meta.Namespace != "" || decl.Kind == "ClusterBackupRuntime" && meta.Namespace == "") {
		return ImageDeclaration{}, errors.New("expected a frozen namespaced or shared backup runtime")
	}
	return decl.Spec.Image, decl.Spec.Image.Validate()
}

// Validate checks the runtime image pin and its ordered sources for bundling and recovery.
func (image ImageDeclaration) Validate() error {
	if _, err := digestHex(image.Digest); err != nil {
		return err
	}
	if !linuxPlatform.MatchString(image.Platform) || len(image.Sources) == 0 || len(image.Sources) > 16 {
		return errors.New("invalid runtime platform or source count")
	}
	bundles := 0
	for _, s := range image.Sources {
		if s.RecoveryBundle != nil {
			if !*s.RecoveryBundle || s.Registry != "" {
				return errors.New("invalid retained image source")
			}
			bundles++
		} else if !ValidRegistryRepository(s.Registry) {
			return errors.New("invalid registry repository in runtime declaration")
		}
	}
	if bundles != 1 {
		return errors.New("a runtime needs exactly one retained bundle source")
	}
	return nil
}

// Materialize tries the approved declaration's sources in order and returns a private, verified OCI layout.
// pull fetches one repository by the supplied digest into an empty private directory. It never executes the image.
func Materialize(ctx context.Context, raw []byte, pin string, media []string, parent string, timeout time.Duration, pull PullImage, diagnostics io.Writer) (string, error) {
	image, err := declaredImage(raw, pin)
	if err != nil {
		return "", err
	}
	if timeout <= 0 {
		return "", errors.New("source timeout must be positive")
	}
	for i, source := range image.Sources {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if source.RecoveryBundle != nil {
			if len(media) == 0 {
				fmt.Fprintf(diagnostics, "runtime source %d: no retained media supplied\n", i+1)
			}
			for j, layout := range media {
				attempt, cancel := context.WithTimeout(ctx, timeout)
				path, err := Stage(attempt, layout, image.Digest, image.Platform, parent)
				cancel()
				if err == nil {
					fmt.Fprintf(diagnostics, "verified runtime source %d, retained medium %d\n", i+1, j+1)
					return path, nil
				}
				fmt.Fprintf(diagnostics, "runtime source %d, retained medium %d: %v\n", i+1, j+1, err)
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
			}
			continue
		}
		path, err := pullVerified(ctx, source.Registry, image.Digest, image.Platform, parent, timeout, pull)
		if err == nil {
			fmt.Fprintf(diagnostics, "verified runtime source %d, registry %s\n", i+1, source.Registry)
			return path, nil
		}
		fmt.Fprintf(diagnostics, "runtime source %d, registry %s: %v\n", i+1, source.Registry, err)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return "", errors.New("no declared source supplied the complete pinned runtime")
}

// MaterializeImage pulls a pinned image from the registries in order (pull, which never executes it) and returns a
// private, verified OCI layout of the first complete copy.
func MaterializeImage(ctx context.Context, digest, platform string, registries []string, parent string, timeout time.Duration, pull PullImage, diagnostics io.Writer) (string, error) {
	if _, err := digestHex(digest); err != nil {
		return "", err
	}
	if !linuxPlatform.MatchString(platform) || timeout <= 0 {
		return "", errors.New("invalid platform or source timeout")
	}
	for i, registry := range registries {
		if !ValidRegistryRepository(registry) {
			return "", fmt.Errorf("invalid registry repository %q", registry)
		}
		path, err := pullVerified(ctx, registry, digest, platform, parent, timeout, pull)
		if err == nil {
			fmt.Fprintf(diagnostics, "verified image %s from source %d, registry %s\n", digest, i+1, registry)
			return path, nil
		}
		fmt.Fprintf(diagnostics, "image %s, source %d, registry %s: %v\n", digest, i+1, registry, err)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
	return "", fmt.Errorf("no registry supplied the complete pinned image %s", digest)
}

func pullVerified(ctx context.Context, registry, digest, platform, parent string, timeout time.Duration, pull PullImage) (string, error) {
	attempt, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return stageRegistry(attempt, registry, ImageDeclaration{Digest: digest, Platform: platform}, parent, pull)
}

func stageRegistry(ctx context.Context, registry string, image ImageDeclaration, parent string, pull PullImage) (path string, err error) {
	work, err := os.MkdirTemp(parent, "yoink-pull-")
	if err != nil {
		return "", err
	}
	defer func() {
		if cleanup := os.RemoveAll(work); cleanup != nil {
			if path != "" {
				cleanup = errors.Join(cleanup, os.RemoveAll(path))
				path = ""
			}
			err = errors.Join(err, cleanup)
		}
	}()
	if err = pull(ctx, registry, image.Digest, image.Platform, work); err != nil {
		return "", err
	}
	return Stage(ctx, work, image.Digest, image.Platform, parent)
}
