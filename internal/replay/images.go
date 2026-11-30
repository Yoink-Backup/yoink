package replay

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
)

// RuntimeImage is what a replay reads of a runtime declaration's image.
type RuntimeImage struct {
	Digest   string `json:"digest"`
	Platform string `json:"platform"`
	Sources  []struct {
		Registry string `json:"registry"`
	} `json:"sources"`
}

// image is the engine's reference of the runtime image with digest, which a step or service runs (ResolveImage).
func (r *run) image(ctx context.Context, digest string) (string, error) {
	if ref, ok := r.images[digest]; ok {
		return ref, nil
	}
	var decl *RuntimeImage
	for _, rt := range r.runtimes {
		var spec struct {
			Image RuntimeImage `json:"image"`
		}
		if rt == nil || api.Decode(rt.Object, &spec, "spec") != nil || spec.Image.Digest != digest {
			continue
		}
		decl = &spec.Image
		break
	}
	if decl == nil {
		return "", fmt.Errorf("no runtime declares the image %s", digest)
	}
	ref, err := ResolveImage(ctx, r.o.Engine, r.o.Bundles, filepath.Join(r.dir, "images"), r.o.Out, *decl)
	if err != nil {
		return "", err
	}
	r.images[digest] = ref
	return ref, nil
}

// ResolveImage is the engine's reference of a runtime's image: first a verified copy from the retained recovery
// bundle (each of bundles in order, through runtimebundle.StageArchive as `--offline stage-runtime --format
// oci-archive` stages it, in a scratch directory below dir), then a pull from each registry the runtime declares, by
// digest, which the engine checks.
func ResolveImage(ctx context.Context, engine Engine, bundles []string, dir string, out io.Writer, decl RuntimeImage) (string, error) {
	digest := decl.Digest
	var tried []string
	for i, layout := range bundles {
		ref, err := loadBundle(ctx, engine, layout, dir, decl)
		if err == nil {
			fmt.Fprintf(out, "image %s from the recovery bundle %d, verified\n", digest, i+1)
			return ref, nil
		}
		tried = append(tried, fmt.Sprintf("bundle %s: %v", layout, err))
		fmt.Fprintf(out, "image %s is not in the recovery bundle %d: %v\n", digest, i+1, err)
	}
	for _, s := range decl.Sources {
		if s.Registry == "" {
			continue
		}
		ref := s.Registry + "@" + digest
		if err := engine.Pull(ctx, ref); err != nil {
			tried = append(tried, fmt.Sprintf("registry %s: %v", s.Registry, err))
			continue
		}
		fmt.Fprintf(out, "image %s from %s\n", digest, s.Registry)
		return ref, nil
	}
	if len(tried) == 0 {
		return "", fmt.Errorf("the image %s has only the recovery bundle as its source: name it with --bundle", digest)
	}
	return "", fmt.Errorf("no source supplied the image %s: %s", digest, strings.Join(tried, "; "))
}

// loadBundle stages a verified copy of the image from one bundle layout (runtimebundle.Stage, as
// `--offline stage-runtime` does) and loads it into the engine as an archive that holds both the OCI layout and
// docker's manifest.json, which docker's own loader reads and podman's takes alike.
func loadBundle(ctx context.Context, engine Engine, layout, dir string, decl RuntimeImage) (string, error) {
	staged, err := runtimebundle.Stage(ctx, layout, decl.Digest, decl.Platform, dir)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staged)
	config, archive, err := imageArchive(staged, decl.Digest)
	if err != nil {
		return "", err
	}
	defer os.Remove(archive)
	return engine.Load(ctx, archive, decl.Digest, config)
}

// imageArchive writes image.tar of a staged layout beside it: the layout's files and docker's manifest.json, which
// names the configuration and the layers by their blobs. It returns the configuration's digest and the archive.
func imageArchive(staged, digest string) (string, string, error) {
	hex, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || strings.ContainsAny(hex, "/.") {
		return "", "", fmt.Errorf("invalid digest %q", digest)
	}
	raw, err := os.ReadFile(filepath.Join(staged, "blobs", "sha256", hex))
	if err != nil {
		return "", "", err
	}
	if digestOf(raw) != digest {
		return "", "", errors.New("the staged manifest differs from its digest")
	}
	var m struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.Config.Digest == "" {
		return "", "", errors.New("the manifest names no configuration")
	}
	blob := func(d string) string { return "blobs/sha256/" + strings.TrimPrefix(d, "sha256:") }
	entry := struct {
		Config   string
		RepoTags []string
		Layers   []string
	}{Config: blob(m.Config.Digest), RepoTags: []string{}}
	for _, l := range m.Layers {
		entry.Layers = append(entry.Layers, blob(l.Digest))
	}
	manifest, err := json.Marshal([]any{entry})
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(filepath.Dir(staged), filepath.Base(staged)+".tar")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", "", err
	}
	tw := tar.NewWriter(f)
	add := func(name string, body io.Reader, size int64) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: size, Mode: 0o444, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := io.Copy(tw, body)
		return err
	}
	err = filepath.WalkDir(staged, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(staged, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		return add(filepath.ToSlash(rel), in, info.Size())
	})
	if err == nil {
		err = add("manifest.json", bytes.NewReader(manifest), int64(len(manifest)))
	}
	if err = errors.Join(err, tw.Close(), f.Close()); err != nil {
		_ = os.Remove(path)
		return "", "", err
	}
	return m.Config.Digest, path, nil
}
