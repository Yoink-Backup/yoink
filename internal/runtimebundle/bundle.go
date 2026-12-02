package runtimebundle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// BundleName is the file of a recovery bundle that lists what it holds, beside the OCI layout's index.json.
const BundleName = "bundle.json"

// refName is the OCI annotation that names an image of the layout's index: informational only.
const refName = "org.opencontainers.image.ref.name"

// A recovery bundle is one OCI image layout that holds every runtime image a cluster's procedures name, each by its
// pinned platform-specific manifest digest, and the yoink binary itself as a plain blob, so that a person who has the
// bundle needs neither a registry nor a forge to replay a point. bundle.json lists both; its SHA-256 is what a person
// keeps in independent recovery records.
type Bundle struct {
	// Version is the bundle format, 1.
	Version int `json:"version"`
	// Cluster names the cluster whose runtimes the bundle holds.
	Cluster string `json:"cluster"`
	// Created is when the bundle was assembled.
	Created time.Time `json:"created"`
	// Binary is the yoink executable the bundle carries.
	Binary BundleFile `json:"binary"`
	// Images are the runtime images, sorted by digest.
	Images []BundleImage `json:"images"`
}

// BundleFile is a plain file of the bundle, stored as blobs/sha256/<hex>.
type BundleFile struct {
	Platform string `json:"platform"`
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
}

// BundleImage is one runtime image of the bundle: its pinned manifest and where it was declared to come from.
type BundleImage struct {
	Digest    string `json:"digest"`
	MediaType string `json:"mediaType"`
	Size      int64  `json:"size"`
	Platform  string `json:"platform"`
	// Ref is the registry repository the image was pulled from, informational only.
	Ref string `json:"ref,omitempty"`
}

// Blob is one content-addressed file of a bundle.
type Blob struct {
	Digest string
	Size   int64
}

var binaryPlatform = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+$`)

// ValidImagePin reports whether a digest and Linux platform can identify a bundle image.
func ValidImagePin(digest, platform string) bool {
	_, err := digestHex(digest)
	return err == nil && linuxPlatform.MatchString(platform)
}

// Validate checks the bundle's fields without reading any blob.
func (b Bundle) Validate() error {
	if b.Version < 1 || b.Cluster == "" || b.Created.IsZero() {
		return errors.New("a bundle names its format version, its cluster and when it was created")
	}
	if _, err := digestHex(b.Binary.Digest); err != nil || b.Binary.Size <= 0 || !binaryPlatform.MatchString(b.Binary.Platform) {
		return errors.New("a bundle names its binary's platform, digest and size")
	}
	seen := map[string]bool{}
	for _, image := range b.Images {
		if image.Size <= 0 || !ValidImagePin(image.Digest, image.Platform) {
			return fmt.Errorf("image %s: a bundle's image names its digest, size and Linux platform", image.Digest)
		}
		if image.MediaType != ociManifest && image.MediaType != dockerManifest {
			return fmt.Errorf("image %s: unsupported manifest type %q", image.Digest, image.MediaType)
		}
		key := image.Digest + " " + image.Platform
		if seen[key] {
			return fmt.Errorf("image %s for %s is listed twice", image.Digest, image.Platform)
		}
		seen[key] = true
	}
	if !slices.IsSortedFunc(b.Images, compareImages) {
		return errors.New("a bundle lists its images sorted by digest and platform")
	}
	return nil
}

// SortedImages returns a copy in bundle record order with each digest and platform listed once.
func (b Bundle) SortedImages() []BundleImage {
	images := append([]BundleImage{}, b.Images...)
	slices.SortFunc(images, compareImages)
	return slices.CompactFunc(images, func(a, b BundleImage) bool { return compareImages(a, b) == 0 })
}

func compareImages(a, b BundleImage) int {
	if a.Digest != b.Digest {
		return strings.Compare(a.Digest, b.Digest)
	}
	return strings.Compare(a.Platform, b.Platform)
}

// ImageBlobs lists the blobs of a verified image in a layout in upload order: its config and layers first, its
// manifest last, so that a store holding the manifest holds the whole image.
func ImageBlobs(ctx context.Context, layout, digest, platform string) ([]Blob, error) {
	var blobs []Blob
	_, err := verify(ctx, layout, digest, platform, func(sum string, size int64) (io.WriteCloser, error) {
		blobs = append(blobs, Blob{Digest: "sha256:" + sum, Size: size})
		return discard{}, nil
	})
	if err != nil {
		return nil, err
	}
	// verify reads the manifest first: move it to the end
	return append(blobs[1:], blobs[0]), nil
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
func (discard) Close() error                { return nil }

// AddImage copies a verified image from a layout into the bundle directory dir (an OCI layout that may hold other
// images), checking every byte it writes, and returns its entry. A blob the bundle already holds is written again.
func AddImage(ctx context.Context, dir, layout, digest, platform, ref string) (BundleImage, error) {
	blobs := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0700); err != nil {
		return BundleImage{}, err
	}
	image, err := verify(ctx, layout, digest, platform, func(sum string, _ int64) (io.WriteCloser, error) {
		return openStagedFile(filepath.Join(blobs, sum))
	})
	if err != nil {
		return BundleImage{}, err
	}
	return BundleImage{Digest: digest, MediaType: image.manifest.MediaType, Size: *image.manifest.Size, Platform: platform, Ref: ref}, nil
}

// AddBinary copies the executable at path into the bundle directory as a blob and returns its entry.
func AddBinary(dir, path, platform string) (BundleFile, error) {
	if !binaryPlatform.MatchString(platform) {
		return BundleFile{}, fmt.Errorf("invalid binary platform %q", platform)
	}
	blobs := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0700); err != nil {
		return BundleFile{}, err
	}
	src, err := os.Open(path)
	if err != nil {
		return BundleFile{}, err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(blobs, ".binary-")
	if err != nil {
		return BundleFile{}, err
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), src)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return BundleFile{}, err
	}
	sum := fmt.Sprintf("%x", hash.Sum(nil))
	if err := os.Rename(tmp.Name(), filepath.Join(blobs, sum)); err != nil {
		return BundleFile{}, err
	}
	return BundleFile{Platform: platform, Digest: "sha256:" + sum, Size: n}, nil
}

// Newer says whether the bundle has a newer format than this program writes: it reads what it knows of it, and its
// caller warns.
func (b Bundle) Newer() bool { return b.Version > 1 }

// Index is the OCI image index of the bundle's images, each with its platform and the ref it was declared under.
func (b Bundle) Index() ([]byte, error) {
	type platform struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant,omitempty"`
	}
	type entry struct {
		MediaType   string            `json:"mediaType"`
		Digest      string            `json:"digest"`
		Size        int64             `json:"size"`
		Platform    platform          `json:"platform"`
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	index := struct {
		SchemaVersion int     `json:"schemaVersion"`
		MediaType     string  `json:"mediaType"`
		Manifests     []entry `json:"manifests"`
	}{SchemaVersion: 2, MediaType: "application/vnd.oci.image.index.v1+json", Manifests: []entry{}}
	for _, image := range b.Images {
		parts := strings.SplitN(image.Platform, "/", 3)
		p := platform{OS: parts[0], Architecture: parts[1]}
		if len(parts) == 3 {
			p.Variant = parts[2]
		}
		e := entry{MediaType: image.MediaType, Digest: image.Digest, Size: image.Size, Platform: p}
		if image.Ref != "" {
			e.Annotations = map[string]string{refName: image.Ref + "@" + image.Digest}
		}
		index.Manifests = append(index.Manifests, e)
	}
	return json.Marshal(index)
}

// Write sorts the bundle's images and writes bundle.json, index.json and oci-layout into dir, whose blobs it must
// already hold, and returns the SHA-256 of bundle.json.
func Write(dir string, b Bundle) (string, error) {
	b.Images = b.SortedImages()
	if err := b.Validate(); err != nil {
		return "", err
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	index, err := b.Index()
	if err != nil {
		return "", err
	}
	for name, data := range map[string][]byte{BundleName: raw, "index.json": index, "oci-layout": []byte(layoutMarker)} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), nil
}

// ReadBundle reads and validates a bundle.json, and checks it against want, the SHA-256 from independent recovery
// records, unless want is empty. It returns the bundle and the file's SHA-256.
func ReadBundle(raw []byte, want string) (Bundle, string, error) {
	got := fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	if want != "" && got != want {
		return Bundle{}, got, fmt.Errorf("bundle.json is %s, not the recorded %s", got, want)
	}
	var b Bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return Bundle{}, got, fmt.Errorf("bundle.json: %w", err)
	}
	if b.Version == 1 {
		// format 1 is read strictly; a newer format, which this program reads as far as it knows it, is the caller's
		// warning (Bundle.Newer), never a refusal
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(new(Bundle)); err != nil {
			return Bundle{}, got, fmt.Errorf("bundle.json: %w", err)
		}
	}
	return b, got, b.Validate()
}

// VerifyBundle checks a bundle directory: bundle.json against want (unless empty), the binary's bytes, and every
// image's manifest, config and layers. It returns the bundle and the SHA-256 of its bundle.json.
func VerifyBundle(ctx context.Context, dir, want string) (Bundle, string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, BundleName))
	if err != nil {
		return Bundle{}, "", err
	}
	b, digest, err := ReadBundle(raw, want)
	if err != nil {
		return b, digest, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return b, digest, err
	}
	defer root.Close()
	size := b.Binary.Size
	if _, err := readBlob(ctx, root, descriptor{Digest: b.Binary.Digest, Size: &size}, false, nil); err != nil {
		return b, digest, fmt.Errorf("binary: %w", err)
	}
	for _, image := range b.Images {
		got, err := verify(ctx, dir, image.Digest, image.Platform, nil)
		if err != nil {
			return b, digest, fmt.Errorf("image %s: %w", image.Digest, err)
		}
		if got.manifest.MediaType != image.MediaType || *got.manifest.Size != image.Size {
			return b, digest, fmt.Errorf("image %s: its manifest's type or size differs from bundle.json", image.Digest)
		}
	}
	return b, digest, nil
}
