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
	"slices"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// PullImage writes the requested platform image to an empty OCI layout directory.
type PullImage func(ctx context.Context, registry, digest, platform, dest string) error

type imageSource struct {
	Registry       string `json:"registry"`
	RecoveryBundle *bool  `json:"recoveryBundle"`
}
type runtimeImage struct {
	Digest   string        `json:"digest"`
	Platform string        `json:"platform"`
	Sources  []imageSource `json:"sources"`
}

var registrySource = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*|\[[a-f0-9:]+\])(:[0-9]+)?(/[a-z0-9]+(([.]|_{1,2}|-+)[a-z0-9]+)*)+$`)
var linuxPlatform = regexp.MustCompile(`^linux/[a-z0-9]+(/[a-z0-9][a-z0-9._-]*)?$`)

// declaredImage is the image of a frozen runtime that tool names: its own when tool is empty, else the image of its tool of
// that name.
func declaredImage(raw []byte, pin, tool string) (runtimeImage, error) {
	var decl struct {
		APIVersion, Kind string
		Metadata         struct {
			Name, Namespace, UID string
			Generation           int64
		}
		Spec struct {
			Image runtimeImage
			Tools []struct {
				Name  string
				Image runtimeImage
			}
		}
	}
	if len(raw) > 1<<20 || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != pin {
		return runtimeImage{}, errors.New("frozen runtime size or digest mismatch")
	}
	if err := json.Unmarshal(raw, &decl); err != nil {
		return runtimeImage{}, err
	}
	meta := decl.Metadata
	if !api.FrozenAPIVersion(decl.APIVersion) || meta.Name == "" || meta.UID == "" || meta.Generation < 1 || !(decl.Kind == "BackupRuntime" && meta.Namespace != "" || decl.Kind == "ClusterBackupRuntime" && meta.Namespace == "") {
		return runtimeImage{}, errors.New("expected a frozen namespaced or shared backup runtime")
	}
	image := decl.Spec.Image
	if tool != "" {
		i := slices.IndexFunc(decl.Spec.Tools, func(t struct {
			Name  string
			Image runtimeImage
		}) bool {
			return t.Name == tool
		})
		if i < 0 {
			return runtimeImage{}, fmt.Errorf("the runtime declares no tool %q", tool)
		}
		image = decl.Spec.Tools[i].Image
	}
	if _, err := digestHex(image.Digest); err != nil {
		return image, err
	}
	if !linuxPlatform.MatchString(image.Platform) || len(image.Sources) == 0 || len(image.Sources) > 16 {
		return image, errors.New("invalid runtime platform or source count")
	}
	bundles := 0
	for _, s := range image.Sources {
		if s.RecoveryBundle != nil {
			if !*s.RecoveryBundle || s.Registry != "" {
				return image, errors.New("invalid retained image source")
			}
			bundles++
		} else if len(s.Registry) > 512 || !registrySource.MatchString(s.Registry) {
			return image, errors.New("invalid registry repository in runtime declaration")
		}
	}
	if bundles != 1 {
		return image, errors.New("a runtime needs exactly one retained bundle source")
	}
	return image, nil
}

// Materialize tries the approved declaration's sources in order and returns a private, verified OCI layout: of the
// runtime's image, or of the image of its tool named tool. pull fetches one repository by the supplied digest into an
// empty private directory. It never executes the image.
func Materialize(ctx context.Context, raw []byte, pin, tool string, media []string, parent string, timeout time.Duration, pull PullImage, diagnostics io.Writer) (string, error) {
	image, err := declaredImage(raw, pin, tool)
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
		attempt, cancel := context.WithTimeout(ctx, timeout)
		path, err := stageRegistry(attempt, source.Registry, image, parent, pull)
		cancel()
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

func stageRegistry(ctx context.Context, registry string, image runtimeImage, parent string, pull PullImage) (path string, err error) {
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
