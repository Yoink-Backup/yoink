// Package runtimebundle verifies the content-addressed bytes needed to load a pinned
// Linux procedure image from a recovered OCI layout without contacting a registry.
package runtimebundle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxMetadata     = 16 << 20
	ociManifest     = "application/vnd.oci.image.manifest.v1+json"
	dockerManifest  = "application/vnd.docker.distribution.manifest.v2+json"
	dockerGzipLayer = "application/vnd.docker.image.rootfs.diff.tar.gzip"
)

// ImageManifestType resolves the optional mediaType of a platform-specific image manifest.
func ImageManifestType(declared string) string {
	if declared == "" {
		return ociManifest
	}
	return declared
}

type descriptor struct {
	Digest    string `json:"digest"`
	MediaType string `json:"mediaType"`
	Size      *int64 `json:"size"`
}

type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	ArtifactType  string       `json:"artifactType"`
	Config        descriptor   `json:"config"`
	Layers        []descriptor `json:"layers"`
}

type verifiedImage struct {
	manifest descriptor
	layers   int
}

// ImagePlatform is the platform named by an OCI or Docker image configuration.
type ImagePlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant"`
}

// Matches reports whether the image can supply the requested Linux platform, including an optional variant.
func (p ImagePlatform) Matches(platform string) bool {
	base := p.OS + "/" + p.Architecture
	return p.OS == "linux" && p.Architecture != "" && (platform == base || (p.Variant != "" && platform == base+"/"+p.Variant))
}

type configuration struct {
	ImagePlatform
	RootFS struct {
		Type    string   `json:"type"`
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
}

func digestHex(digest string) (string, error) {
	sum, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(sum) != sha256.Size*2 || sum != strings.ToLower(sum) {
		return "", fmt.Errorf("invalid SHA-256 digest %q", digest)
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return "", fmt.Errorf("invalid SHA-256 digest %q", digest)
	}
	return sum, nil
}

type cancelReader struct {
	context.Context
	io.Reader
}

func (c cancelReader) Read(p []byte) (int, error) {
	if err := c.Err(); err != nil {
		return 0, err
	}
	return c.Reader.Read(p)
}

// A destination receives exactly the stream the verifier hashes, under its validated hex digest.
type blobDestination func(sum string, size int64) (io.WriteCloser, error)

func readBlob(ctx context.Context, root *os.Root, d descriptor, metadata bool, destination blobDestination) ([]byte, error) {
	sum, err := digestHex(d.Digest)
	if err != nil {
		return nil, err
	}
	f, err := root.OpenFile(filepath.Join("blobs", "sha256", sum), os.O_RDONLY|nonblock, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (d.Size != nil && *d.Size != info.Size()) {
		return nil, fmt.Errorf("blob %s has an unexpected type or size", d.Digest)
	}
	hash := sha256.New()
	var buf bytes.Buffer
	var output io.Writer = hash
	var in io.Reader = cancelReader{ctx, f}
	if d.Size != nil && *d.Size >= 0 && *d.Size < 1<<62 {
		in = io.LimitReader(in, *d.Size+1)
	}
	if metadata {
		if info.Size() > maxMetadata {
			return nil, errors.New("runtime metadata exceeds size limit")
		}
		output = io.MultiWriter(hash, &buf)
		in = io.LimitReader(in, maxMetadata+1)
	}
	// Write exactly the stream being hashed. Never reopen a verified source to copy it.
	var copyFile io.WriteCloser
	if destination != nil {
		copyFile, err = destination(sum, info.Size())
		if err != nil {
			return nil, err
		}
		output = io.MultiWriter(output, copyFile)
	}
	n, err := io.Copy(output, in)
	if copyFile != nil {
		err = errors.Join(err, copyFile.Close())
	}
	if err != nil {
		return nil, err
	}
	if n != info.Size() || hex.EncodeToString(hash.Sum(nil)) != sum {
		return nil, fmt.Errorf("blob size or digest differs from %s", d.Digest)
	}
	return buf.Bytes(), nil
}

// Verify checks a pinned OCI or Docker schema 2 image manifest, its config and every layer in a
// local content store. The caller obtains the expected digest and platform from trusted
// recovery material. The result authorizes neither execution nor a runtime publisher.
func Verify(ctx context.Context, layout, digest, platform string) (int, error) {
	image, err := verify(ctx, layout, digest, platform, nil)
	return image.layers, err
}

func verify(ctx context.Context, layout, digest, platform string, destination blobDestination) (verifiedImage, error) {
	root, err := os.OpenRoot(layout)
	if err != nil {
		return verifiedImage{}, err
	}
	defer root.Close()
	marker, err := root.OpenFile("oci-layout", os.O_RDONLY|nonblock, 0)
	if err != nil {
		return verifiedImage{}, err
	}
	defer marker.Close()
	raw, err := io.ReadAll(io.LimitReader(marker, 4097))
	if err != nil {
		return verifiedImage{}, err
	}
	var layoutVersion struct{ ImageLayoutVersion string }
	if len(raw) > 4096 || json.Unmarshal(raw, &layoutVersion) != nil || layoutVersion.ImageLayoutVersion != "1.0.0" {
		return verifiedImage{}, errors.New("unsupported OCI image layout version")
	}
	raw, err = readBlob(ctx, root, descriptor{Digest: digest}, true, destination)
	if err != nil {
		return verifiedImage{}, fmt.Errorf("manifest: %w", err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return verifiedImage{}, fmt.Errorf("manifest: %w", err)
	}
	if m.SchemaVersion != 2 || m.ArtifactType != "" || m.Layers == nil {
		return verifiedImage{}, errors.New("expected a platform-specific image manifest")
	}
	media := ImageManifestType(m.MediaType)
	var configType string
	switch media {
	case ociManifest:
		configType = "application/vnd.oci.image.config.v1+json"
	case dockerManifest:
		configType = "application/vnd.docker.container.image.v1+json"
	default:
		return verifiedImage{}, fmt.Errorf("unsupported image manifest type %q", media)
	}
	if m.Config.MediaType != configType || m.Config.Size == nil {
		return verifiedImage{}, errors.New("unexpected image config descriptor")
	}
	manifestSize := int64(len(raw))
	raw, err = readBlob(ctx, root, m.Config, true, destination)
	if err != nil {
		return verifiedImage{}, fmt.Errorf("config: %w", err)
	}
	var cfg configuration
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return verifiedImage{}, fmt.Errorf("config: %w", err)
	}
	if !cfg.Matches(platform) {
		return verifiedImage{}, fmt.Errorf("image platform %s (variant %q) does not match requested Linux platform %q", cfg.OS+"/"+cfg.Architecture, cfg.Variant, platform)
	}
	if cfg.RootFS.Type != "layers" || len(cfg.RootFS.DiffIDs) != len(m.Layers) {
		return verifiedImage{}, errors.New("config and manifest layer counts or root filesystem type disagree")
	}
	for i, layer := range m.Layers {
		if !supportedLayer(media, layer.MediaType) {
			return verifiedImage{}, fmt.Errorf("layer %d: unsupported media type %q", i, layer.MediaType)
		}
		if layer.Size == nil {
			return verifiedImage{}, fmt.Errorf("layer %d: missing size", i)
		}
		if _, err := digestHex(cfg.RootFS.DiffIDs[i]); err != nil {
			return verifiedImage{}, fmt.Errorf("layer %d: invalid config diff ID: %w", i, err)
		}
		if _, err := readBlob(ctx, root, layer, false, destination); err != nil {
			return verifiedImage{}, fmt.Errorf("layer %d: %w", i, err)
		}
	}
	return verifiedImage{manifest: descriptor{MediaType: media, Digest: digest, Size: &manifestSize}, layers: len(m.Layers)}, nil
}

func supportedLayer(manifestType, layerType string) bool {
	if manifestType == dockerManifest {
		return layerType == dockerGzipLayer
	}
	switch layerType {
	case "application/vnd.oci.image.layer.v1.tar", "application/vnd.oci.image.layer.v1.tar+gzip", "application/vnd.oci.image.layer.v1.tar+zstd":
		return true
	default:
		return false
	}
}
