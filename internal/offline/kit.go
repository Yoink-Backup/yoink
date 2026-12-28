package offline

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/dsse"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

const kitPurpose = "application/vnd.yoink.recovery-kit.v1+json"

type kitFile struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Digest string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Keep the host isolator's ELF loader and libraries independent of the VMM's.
func (f kitFile) directory() string {
	if f.Role == "host-isolator" || f.Role == "host-isolator-library" {
		return "isolation"
	}
	return "boot"
}

type recoveryKit struct {
	Version  int       `json:"version"`
	Platform string    `json:"platform"`
	Files    []kitFile `json:"files"`
	Runtimes []string  `json:"runtimes"`
}

type kitOptions struct {
	archives           bool
	envelope, platform string
	keys, media        stringList
}

func (k *kitOptions) flags(fs *flag.FlagSet) {
	fs.BoolVar(&k.archives, "kit-archives", false, "stage each kit runtime as an OCI archive for guest import")
	fs.StringVar(&k.envelope, "kit", "", "signed boot and procedure runtime inventory")
	fs.StringVar(&k.platform, "kit-platform", "", "expected offline execution OS/architecture")
	fs.Var(&k.keys, "kit-key", "independently provisioned execution-authority public key (repeatable)")
	fs.Var(&k.media, "kit-media", "local OCI layout holding boot blobs and runtime images (repeatable, in fallback order)")
}

var kitName = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,126}$")
var kitDigest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

func (opts kitOptions) read(expected string, kitKeys []ed25519.PublicKey) (*recoveryKit, []byte, error) {
	if expected == "" {
		if opts.archives || opts.envelope != "" || opts.platform != "" || len(opts.keys)+len(opts.media) > 0 {
			return nil, nil, errors.New("requested set has no signed recovery kit binding")
		}
		return nil, nil, nil
	}
	if opts.envelope == "" || len(opts.keys) == 0 || len(opts.media) == 0 || len(opts.media) > 32 || opts.platform == "" {
		return nil, nil, errors.New("this set requires the signed recovery kit, independent keys, platform and local media")
	}
	raw, err := dsse.ReadWithKeys(opts.envelope, kitPurpose, kitKeys)
	if err != nil {
		return nil, nil, err
	}
	if expected != fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) {
		return nil, nil, errors.New("recovery kit differs from the selected set")
	}
	var kit recoveryKit
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&kit); err != nil {
		return nil, nil, err
	}
	if d.Decode(new(any)) != io.EOF || kit.Version != 1 || kit.Platform != opts.platform || (kit.Platform != "linux/amd64" && kit.Platform != "linux/arm64") ||
		len(kit.Files) > 128 || len(kit.Runtimes) == 0 || len(kit.Runtimes) > 64 {
		return nil, nil, errors.New("unsupported recovery kit platform, version or contents")
	}
	names := map[string]bool{}
	roles := map[string]int{}
	for _, f := range kit.Files {
		switch f.Role {
		case "launcher", "kernel", "guest-rootfs", "guest-executor", "launcher-library", "host-isolator", "host-isolator-library":
		default:
			return nil, nil, errors.New("unknown recovery kit file role")
		}
		if !kitName.MatchString(f.Name) || !filepath.IsLocal(f.Name) || strings.HasSuffix(f.Name, ".") || names[filepath.Join(f.directory(), f.Name)] || !kitDigest.MatchString(f.Digest) || f.Size < 1 || f.Size > 16<<30 {
			return nil, nil, errors.New("invalid or duplicate recovery kit file")
		}
		names[filepath.Join(f.directory(), f.Name)] = true
		roles[f.Role]++
	}
	if roles["host-isolator-library"] > 0 && roles["host-isolator"] == 0 {
		return nil, nil, errors.New("host isolation libraries require a host-isolator")
	}
	if roles["host-isolator"] > 1 {
		return nil, nil, errors.New("expected at most one host-isolator in recovery kit")
	}
	for _, required := range []string{"launcher", "kernel", "guest-rootfs", "guest-executor"} {
		if roles[required] != 1 {
			return nil, nil, fmt.Errorf("expected exactly one %s in recovery kit", required)
		}
	}
	images := map[string]bool{}
	for _, pin := range kit.Runtimes {
		if !kitDigest.MatchString(pin) || images[pin] {
			return nil, nil, errors.New("invalid or duplicate kit runtime digest")
		}
		images[pin] = true
	}
	return &kit, raw, nil
}

// Each fallback must produce the signed bytes before the data and kit are published together.
func (k *recoveryKit) stage(ctx context.Context, dir string, options kitOptions, raw []byte, diagnostics io.Writer) error {
	for _, f := range k.Files {
		directory := filepath.Join(dir, f.directory())
		if err := os.MkdirAll(directory, 0700); err != nil {
			return err
		}
		var last error
		for i, src := range options.media {
			if err := ctx.Err(); err != nil {
				return err
			}
			last = runtimebundle.StageFile(ctx, src, f.Digest, f.Size, filepath.Join(directory, f.Name))
			if last == nil {
				break
			}
			terminal.Warn(diagnostics, "recovery kit media %d failed for %s: %v", i+1, f.Name, last)
		}
		if last != nil {
			return fmt.Errorf("stage %s: %w", f.Name, last)
		}
	}
	images := filepath.Join(dir, "images")
	if err := os.Mkdir(images, 0700); err != nil {
		return err
	}
	stage := runtimebundle.Stage
	if options.archives {
		stage = runtimebundle.StageArchive
	}
	for _, pin := range k.Runtimes {
		var last error
		var path string
		for i, src := range options.media {
			if err := ctx.Err(); err != nil {
				return err
			}
			path, last = stage(ctx, src, pin, k.Platform, images)
			if last == nil {
				break
			}
			terminal.Warn(diagnostics, "recovery kit media %d failed for %s: %v", i+1, pin, last)
		}
		if last != nil {
			return fmt.Errorf("stage runtime %s: %w", pin, last)
		}
		if err := os.Rename(path, filepath.Join(images, strings.TrimPrefix(pin, "sha256:"))); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "inventory.json"), raw, 0600)
}
