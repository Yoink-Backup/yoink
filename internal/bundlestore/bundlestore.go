// Package bundlestore keeps recovery bundles (runtimebundle.Bundle) in object storage, so that a person who has lost
// the cluster, its registry and its forge still gets the program and every runtime image of its procedures from the
// same kind of store as the backups. A store holds every blob once under blobs/sha256/<hex>, shared by all bundles
// and clusters, and each bundle's bundle.json, index.json and oci-layout under bundles/<cluster>/<time>/. A blob goes
// up before what names it: an image's config and layers before its manifest, every blob before the bundle files, so a
// bundle becomes visible after its dependencies are written.
//
// A store is a bucket of any backend the platform's drivers reach (Bucket). The store locks every write, by its
// bucket's default (S3 Object Lock, Azure's version-level immutability) or by its driver at the write (Google Cloud
// Storage's object retention); nothing here deletes. A blob whose lock ends within the relock window is written again,
// which locks the new version anew, so a blob stays locked for as long as bundles keep naming it. A backend that
// refuses to write an object anew while its lock runs (Google Cloud Storage) keeps it until the lock ends and has it
// written again by the next run after that.
package bundlestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/runtimebundle"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Store is one bucket that holds bundles.
type Store interface {
	// Head reports whether key exists and until when its current version is locked, zero for no lock.
	Head(ctx context.Context, key string) (exists bool, lockedUntil time.Time, err error)
	// Put writes the file at path, of size bytes and that SHA-256 (hex), as key.
	Put(ctx context.Context, key, path string, size int64, sha256Hex string) error
	// Get reads key whole, at most limit bytes.
	Get(ctx context.Context, key string, limit int64) ([]byte, error)
	// Download writes key's current version to path.
	Download(ctx context.Context, key, path string) error
	// List lists the keys below prefix.
	List(ctx context.Context, prefix string) ([]string, error)
	// String names the store in messages.
	String() string
}

// Stamp is the time layout of a bundle's directory, which sorts as it reads.
const Stamp = "20060102T150405Z"

const maxMetadata = 16 << 20

// BlobKey is the key of a blob.
func BlobKey(digest string) string { return "blobs/sha256/" + strings.TrimPrefix(digest, "sha256:") }

// Prefix is the directory of a cluster's bundle made at created.
func Prefix(cluster string, created time.Time) string {
	return "bundles/" + cluster + "/" + created.UTC().Format(Stamp) + "/"
}

// relockWithin is the relock window of a store: relock, or none for a store whose backend refuses to write an object
// anew while its lock runs (Google Cloud Storage's object retention), which keeps a blob until its lock ends and
// writes it again then.
func relockWithin(s Store, relock time.Duration) time.Duration {
	if r, ok := s.(interface{ ReplacesLocked() bool }); ok && !r.ReplacesLocked() {
		return 0
	}
	return relock
}

// Fresh says whether a store's object needs no write: it exists and, in a store that locks, stays locked beyond the
// relock window.
func Fresh(exists bool, lockedUntil, now time.Time, relock time.Duration) bool {
	return exists && (lockedUntil.IsZero() || lockedUntil.After(now.Add(relock)))
}

// FreshImage reads the stored manifest and returns its bundle entry if every store holds the
// manifest, config and layers beyond the relock window. A missing or expiring blob or a different platform returns nil.
func FreshImage(ctx context.Context, stores []Store, digest, platform, ref string, now time.Time, relock time.Duration) (*runtimebundle.BundleImage, error) {
	if len(stores) == 0 {
		return nil, nil
	}
	check := func(d string) (bool, error) {
		for _, s := range stores {
			exists, until, err := s.Head(ctx, BlobKey(d))
			if err != nil {
				return false, fmt.Errorf("%s: %w", s, err)
			}
			if !Fresh(exists, until, now, relockWithin(s, relock)) {
				return false, nil
			}
		}
		return true, nil
	}
	if ok, err := check(digest); err != nil || !ok {
		return nil, err
	}
	raw, err := stores[0].Get(ctx, BlobKey(digest), maxMetadata)
	if err != nil {
		return nil, err
	}
	m, names, err := manifestBlobs(raw, digest)
	if err != nil {
		return nil, err
	}
	for _, d := range names {
		if ok, err := check(d); err != nil || !ok {
			return nil, err
		}
	}
	// The manifest digest identifies one platform-specific image. A later
	// declaration can request the same digest with a different platform.
	configDigest := names[0]
	config, err := stores[0].Get(ctx, BlobKey(configDigest), maxMetadata)
	if err != nil {
		return nil, err
	}
	if err := verifyDigest("config", configDigest, config); err != nil {
		return nil, err
	}
	var actual runtimebundle.ImagePlatform
	if err := json.Unmarshal(config, &actual); err != nil {
		return nil, fmt.Errorf("config %s: %w", configDigest, err)
	}
	if !actual.Matches(platform) {
		return nil, nil
	}
	return &runtimebundle.BundleImage{Digest: digest, MediaType: m, Size: int64(len(raw)), Platform: platform, Ref: ref}, nil
}

func verifyDigest(kind, digest string, raw []byte) error {
	if got := fmt.Sprintf("sha256:%x", sha256.Sum256(raw)); got != digest {
		return fmt.Errorf("%s %s has digest %s", kind, digest, got)
	}
	return nil
}

// manifestBlobs verifies the manifest and reads its media type and referenced blobs, config first.
func manifestBlobs(raw []byte, digest string) (string, []string, error) {
	if err := verifyDigest("manifest", digest, raw); err != nil {
		return "", nil, err
	}
	var m struct {
		MediaType string
		Config    struct{ Digest string }
		Layers    []struct{ Digest string }
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", nil, fmt.Errorf("manifest %s: %w", digest, err)
	}
	names := []string{m.Config.Digest}
	for _, layer := range m.Layers {
		names = append(names, layer.Digest)
	}
	for _, d := range names {
		sum, ok := strings.CutPrefix(d, "sha256:")
		if !ok || len(sum) != 64 || strings.Trim(sum, "0123456789abcdef") != "" {
			return "", nil, fmt.Errorf("manifest %s names an invalid blob %q", digest, d)
		}
	}
	return runtimebundle.ImageManifestType(m.MediaType), names, nil
}

// Publish writes a bundle assembled in dir into every store: the binary and the blobs of the images in pulled (those
// dir holds) that a store lacks or holds with a lock ending within relock, then the bundle's own files, unless the
// store's newest bundle of the cluster names the same binary and images and stays locked beyond relock, which it then
// keeps. It returns the bundle's directory and the SHA-256 of its bundle.json in the first store.
func Publish(ctx context.Context, dir string, b runtimebundle.Bundle, pulled []runtimebundle.BundleImage, stores []Store, now time.Time, relock time.Duration, log io.Writer) (string, string, error) {
	blobs := []runtimebundle.Blob{{Digest: b.Binary.Digest, Size: b.Binary.Size}}
	seen := map[string]bool{b.Binary.Digest: true}
	for _, image := range pulled {
		imageBlobs, err := runtimebundle.ImageBlobs(ctx, dir, image.Digest, image.Platform)
		if err != nil {
			return "", "", err
		}
		for _, blob := range imageBlobs {
			if !seen[blob.Digest] {
				seen[blob.Digest] = true
				blobs = append(blobs, blob)
			}
		}
	}
	_, ownDigest, err := fileSum(filepath.Join(dir, runtimebundle.BundleName))
	if err != nil {
		return "", "", err
	}
	b.Images = b.SortedImages()
	var firstPrefix, firstDigest string
	for _, s := range stores {
		written, kept := 0, 0
		for _, blob := range blobs {
			exists, until, err := s.Head(ctx, BlobKey(blob.Digest))
			if err != nil {
				return "", "", fmt.Errorf("%s: %w", s, err)
			}
			if Fresh(exists, until, now, relockWithin(s, relock)) {
				kept++
				continue
			}
			sum := strings.TrimPrefix(blob.Digest, "sha256:")
			if err := s.Put(ctx, BlobKey(blob.Digest), filepath.Join(dir, "blobs", "sha256", sum), blob.Size, sum); err != nil {
				return "", "", fmt.Errorf("%s: %w", s, err)
			}
			written++
		}
		prefix, digest, err := held(ctx, s, b, now, relock)
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", s, err)
		}
		if prefix == "" {
			prefix, digest = Prefix(b.Cluster, b.Created), "sha256:"+ownDigest
			for _, name := range []string{"oci-layout", "index.json", runtimebundle.BundleName} {
				file := filepath.Join(dir, name)
				size, sum, err := fileSum(file)
				if err != nil {
					return "", "", err
				}
				if err := s.Put(ctx, prefix+name, file, size, sum); err != nil {
					return "", "", fmt.Errorf("%s: %w", s, err)
				}
			}
			fmt.Fprintf(log, "%s: bundle %s written, %d blobs written, %d already held\n", s, prefix, written, kept)
		} else {
			fmt.Fprintf(log, "%s: bundle %s unchanged, %d blobs written, %d already held\n", s, prefix, written, kept)
		}
		if firstPrefix == "" {
			firstPrefix, firstDigest = prefix, digest
		}
	}
	return firstPrefix, firstDigest, nil
}

// held is the directory and bundle.json SHA-256 of the store's newest bundle of b's cluster when it names b's binary
// and images and stays locked beyond relock, "" when the store needs a new one.
func held(ctx context.Context, s Store, b runtimebundle.Bundle, now time.Time, relock time.Duration) (string, string, error) {
	prefix, err := Newest(ctx, s, b.Cluster)
	if err != nil {
		return "", "", nil // none yet, or none readable: write one
	}
	exists, until, err := s.Head(ctx, prefix+runtimebundle.BundleName)
	if err != nil || !Fresh(exists, until, now, relockWithin(s, relock)) {
		return "", "", err
	}
	raw, err := s.Get(ctx, prefix+runtimebundle.BundleName, maxMetadata)
	if err != nil {
		return "", "", err
	}
	newest, digest, err := runtimebundle.ReadBundle(raw, "")
	if err != nil || newest.Binary != b.Binary || !slices.Equal(newest.Images, b.Images) {
		return "", "", nil
	}
	return prefix, digest, nil
}

func fileSum(file string) (int64, string, error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, hex.EncodeToString(h.Sum(nil)), err
}

// Newest is the directory of a cluster's newest bundle in a store.
func Newest(ctx context.Context, s Store, cluster string) (string, error) {
	root := "bundles/" + cluster + "/"
	keys, err := s.List(ctx, root)
	if err != nil {
		return "", err
	}
	var newest string
	for _, key := range keys {
		dir, ok := strings.CutSuffix(key, "/"+runtimebundle.BundleName)
		if !ok || dir <= newest {
			continue
		}
		stamp, ok := strings.CutPrefix(dir, root)
		if !ok || len(stamp) != len(Stamp) {
			continue
		}
		if _, err := time.Parse(Stamp, stamp); err == nil {
			newest = dir
		}
	}
	if newest == "" {
		return "", fmt.Errorf("%s holds no bundle of cluster %s", s, cluster)
	}
	return newest + "/", nil
}

// Fetch downloads the bundle in a store's directory prefix into the empty directory dir and verifies it against want,
// the SHA-256 of its bundle.json from independent records (unless empty). It returns the verified bundle and that
// SHA-256.
func Fetch(ctx context.Context, s Store, prefix, dir, want string) (runtimebundle.Bundle, string, error) {
	if !strings.HasPrefix(prefix, "bundles/") || !strings.HasSuffix(prefix, "/") || strings.Contains(prefix, "..") {
		return runtimebundle.Bundle{}, "", fmt.Errorf("%q is no bundle directory (bundles/<cluster>/<time>/)", prefix)
	}
	raw, err := s.Get(ctx, prefix+runtimebundle.BundleName, maxMetadata)
	if err != nil {
		return runtimebundle.Bundle{}, "", err
	}
	b, digest, err := runtimebundle.ReadBundle(raw, want)
	if err != nil {
		return b, digest, err
	}
	blobs := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0700); err != nil {
		return b, digest, err
	}
	for _, name := range []string{"oci-layout", "index.json"} {
		if err := s.Download(ctx, prefix+name, filepath.Join(dir, name)); err != nil {
			return b, digest, err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, runtimebundle.BundleName), raw, 0600); err != nil {
		return b, digest, err
	}
	get := func(d string) error {
		target := filepath.Join(blobs, strings.TrimPrefix(d, "sha256:"))
		if _, err := os.Stat(target); err == nil {
			return nil
		}
		return s.Download(ctx, BlobKey(d), target)
	}
	if err := get(b.Binary.Digest); err != nil {
		return b, digest, err
	}
	for _, image := range b.Images {
		if err := get(image.Digest); err != nil {
			return b, digest, err
		}
		m, err := os.ReadFile(filepath.Join(blobs, strings.TrimPrefix(image.Digest, "sha256:")))
		if err != nil {
			return b, digest, err
		}
		_, names, err := manifestBlobs(m, image.Digest)
		if err != nil {
			return b, digest, err
		}
		for _, d := range names {
			if err := get(d); err != nil {
				return b, digest, err
			}
		}
	}
	verified, got, err := runtimebundle.VerifyBundle(ctx, dir, digest)
	if err != nil {
		return verified, got, errors.Join(errors.New("the fetched bundle does not verify"), err)
	}
	return verified, got, nil
}

// Summary is what a bundle run reports for the platform to record: the bundle it published or kept, how many images it
// holds, the declared images no source supplied (Missing) and the images points need that a store lacks
// (RequiredMissing), each as <digest>=<platform>. Each list holds at most
// MaxListed entries, and the counts say how many there were.
type Summary struct {
	Prefix               string   `json:"prefix"`
	Digest               string   `json:"digest"`
	Images               int      `json:"images"`
	Missing              []string `json:"missing,omitempty"`
	MissingCount         int      `json:"missingCount,omitempty"`
	RequiredMissing      []string `json:"requiredMissing,omitempty"`
	RequiredMissingCount int      `json:"requiredMissingCount,omitempty"`
}

// MaxListed is how many entries a Summary lists of each kind.
const MaxListed = 24

// NewSummary is a Summary of the lists, cut to MaxListed entries each.
func NewSummary(prefix, digest string, images int, missing, requiredMissing []string) Summary {
	cut := func(l []string) []string { return l[:min(len(l), MaxListed)] }
	return Summary{Prefix: prefix, Digest: digest, Images: images, Missing: cut(missing), MissingCount: len(missing),
		RequiredMissing: cut(requiredMissing), RequiredMissingCount: len(requiredMissing)}
}

// State is what the coordinator records of the cluster's bundle in the ConfigMap StateName of its journal, under the
// key state.json: the input of the last run it started, its Job, and the summary of the last run that ended.
type State struct {
	Input string `json:"input,omitempty"`
	Job   string `json:"job,omitempty"`
	// JobNamespace locates the active Job across configuration changes.
	JobNamespace string `json:"jobNamespace,omitempty"`
	// Starting reserves this attempt until its Job and runtime plan exist.
	Starting    bool         `json:"starting,omitempty"`
	StartedAt   *metav1.Time `json:"startedAt,omitempty"`
	EndedAt     *metav1.Time `json:"endedAt,omitempty"`
	Succeeded   bool         `json:"succeeded"`
	SucceededAt *metav1.Time `json:"succeededAt,omitempty"`
	Message     string       `json:"message,omitempty"`
	Summary     *Summary     `json:"summary,omitempty"`
	// Needed are the images the points of each data set (<namespace>/<name>) froze that the stores lack.
	Needed map[string][]string `json:"needed,omitempty"`
}

// StateName is the ConfigMap of the journal that holds the bundle's State.
const StateName = "yoink-recovery-bundle"
