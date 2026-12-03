package offline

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
	"strings"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A bucket data set's run restores offline as its index and its objects: each object under its key in the
// directory <run>.objects (numbered by index order when paths collide), decrypted and checked against its size and SHA-256, so a person puts them back with their own
// tools. A part is found by its key, not by the version the index names: those are the first region's, and the second
// region's copy has its own. Check the key's retained versions against the encrypted part's evidence,
// including when a delete marker hides the part or another version holds different bytes. Keys stay out of the output: they may be data.

// verifyIndexedPayload decodes the index while Fetch checks it. Read referenced
// objects only after the complete index has passed its plaintext checksum.
func verifyIndexedPayload(ctx context.Context, get repository.Getter, sites pointSites, m *repository.Manifest, id *age.X25519Identity) error {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, get, m, w, id)
		_ = w.CloseWithError(err)
		done <- err
	}()
	index, err := readObjectIndex(r, m)
	_ = r.CloseWithError(err)
	if err = errors.Join(err, <-done); err != nil {
		return err
	}
	if _, err := needsNumberedPaths(index.Objects); err != nil {
		return err
	}
	for _, object := range index.Objects {
		if err := writeObject(ctx, sites, m.DataSet, object, io.Discard, id); err != nil {
			return keyless(err)
		}
	}
	return nil
}

func readObjectIndex(r io.Reader, m *repository.Manifest) (*repository.BucketIndex, error) {
	decoder := json.NewDecoder(r)
	var index *repository.BucketIndex
	if err := decoder.Decode(&index); err != nil {
		return nil, fmt.Errorf("the index: %w", err)
	}
	if index == nil || index.Bucket == "" {
		return nil, errors.New("the object index lacks a source bucket")
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("the index: %w", err)
		}
		return nil, errors.New("the object index has trailing data")
	}
	if err := checkIndexParts(index.Objects, m); err != nil {
		return nil, err
	}
	return index, nil
}

// Every part belongs to its indexed object. If the manifest declares shared
// references, the encrypted index must account for the exact same set.
func checkIndexParts(objects []repository.BucketObject, m *repository.Manifest) error {
	counts := make(map[string]int, len(objects))
	for _, object := range objects {
		if len(object.Parts) == 0 || !repository.IsObjectPartName(object.Parts[0].Name) {
			return errors.New("invalid object ID or empty part list in index")
		}
		for i, part := range object.Parts {
			if part.Name != repository.ObjectPartName(object.ID, i) {
				return errors.New("indexed part differs from its object or ordinal")
			}
		}
		if previous, ok := counts[object.ID]; ok && previous != len(object.Parts) {
			return errors.New("inconsistent part counts for shared object")
		}
		counts[object.ID] = len(object.Parts)
	}
	if m.References != nil || m.ReferencePartCounts != nil {
		if len(counts) != len(m.References) {
			return errors.New("object index differs from manifest references")
		}
		for i, ref := range m.References {
			count, ok := counts[ref]
			if !ok || (m.ReferencePartCounts != nil && count != m.ReferencePartCounts[i]) {
				return errors.New("object index differs from manifest references")
			}
			delete(counts, ref)
		}
	}
	return nil
}

// fetchObjects writes the objects indexed at indexPath into a new directory. It removes the directory on failure.
func fetchObjects(ctx context.Context, sites pointSites, m *repository.Manifest, indexPath, dir string, id *age.X25519Identity) (count int, numbered bool, err error) {
	f, err := os.Open(indexPath)
	if err != nil {
		return 0, false, err
	}
	index, err := readObjectIndex(f, m)
	if err = errors.Join(err, f.Close()); err != nil {
		return 0, false, err
	}
	return writeIndexedObjects(ctx, sites, m.DataSet, index.Objects, dir, id)
}

// writeIndexedObjects writes objects into the new directory dir, each under its key, or numbered in index order when
// keys collide on disk or exceed the filename limit. It removes the directory on failure.
func writeIndexedObjects(ctx context.Context, sites pointSites, ds repository.DataSet, objects []repository.BucketObject, dir string, id *age.X25519Identity) (count int, numbered bool, err error) {
	numbered, err = needsNumberedPaths(objects)
	if err != nil {
		return 0, false, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return 0, false, err
	}
	for i, o := range objects {
		name, directory := indexedObjectPath(o, i, numbered)
		path := filepath.Join(dir, name)
		if directory {
			if err = writeObject(ctx, sites, ds, o, io.Discard, id); err == nil {
				err = os.MkdirAll(path, 0o700)
			}
		} else if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			err = fetchFile(ctx, path, func(w io.Writer) error { return writeObject(ctx, sites, ds, o, w, id) })
		}
		if err != nil {
			_ = os.RemoveAll(dir)
			return 0, false, fmt.Errorf("object %s: %w", o.ID, keyless(err))
		}
	}
	return len(objects), numbered, nil
}

// indexedObjectPath is the relative filename or directory marker used for an object on disk.
func indexedObjectPath(o repository.BucketObject, i int, numbered bool) (name string, directory bool) {
	if numbered {
		return fmt.Sprintf("%08d", i+1), false
	}
	return filepath.FromSlash(o.Key), strings.HasSuffix(o.Key, "/") && o.Size == 0
}

// needsNumberedPaths detects keys that cannot be represented together as ordinary filesystem paths.
func needsNumberedPaths(objects []repository.BucketObject) (bool, error) {
	seen := map[string]bool{} // each object's path, true for an empty directory marker
	var numbered bool
	for _, o := range objects {
		path := filepath.FromSlash(strings.TrimSuffix(o.Key, "/"))
		if !filepath.IsLocal(path) {
			return false, fmt.Errorf("object %s has a key that is no path inside the directory: nothing was written", o.ID)
		}
		path = filepath.Clean(path)
		for component := range strings.SplitSeq(path, string(filepath.Separator)) {
			// Common filesystems limit each filename to 255 bytes. Measure the original spelling.
			if len(component) > 255 {
				numbered = true
				break
			}
		}
		path = strings.ToLower(path) // remain distinct on a case-insensitive file system
		if _, exists := seen[path]; exists || path == "." {
			numbered = true
		}
		seen[path] = strings.HasSuffix(o.Key, "/") && o.Size == 0
	}
	for path := range seen {
		for parent := filepath.Dir(path); parent != "."; parent = filepath.Dir(parent) {
			if directory, exists := seen[parent]; exists && !directory {
				return true, nil
			}
		}
	}
	return numbered, nil
}

// writeObject decrypts and checks every indexed part, including parts for empty objects.
func writeObject(ctx context.Context, sites pointSites, ds repository.DataSet, o repository.BucketObject, w io.Writer, id *age.X25519Identity) error {
	reader := objectPartReader{sites: sites}
	whole, size := sha256.New(), int64(0)
	for _, p := range o.Parts {
		key, err := ds.ObjectPartKey(p.Name)
		if err != nil {
			return err
		}
		sealed, err := reader.read(ctx, key, p.Size, p.SHA256)
		if err != nil {
			return err
		}
		plain, err := repository.Open(sealed, id)
		if err != nil {
			return err
		}
		whole.Write(plain)
		size += int64(len(plain))
		if _, err := w.Write(plain); err != nil {
			return err
		}
	}
	if size != o.Size || hex.EncodeToString(whole.Sum(nil)) != o.SHA256 {
		return errors.New("it does not match its size and SHA-256")
	}
	return nil
}

var (
	errArchivedCandidate = errors.New("same-size candidate is archived; its contents remain unverified")
	errPendingCandidate  = errors.New("same-size candidate recall is pending; its contents remain unverified")
)

// retainedVersion matches site-local version IDs using the captured length and ciphertext or manifest checksum.
func retainedVersion(ctx context.Context, client *s3.Client, bucket, key string, size int64, checksum string) ([]byte, error) {
	if size <= 0 || size > repository.PartSize+(1<<20) {
		return nil, errors.New("invalid stored part size")
	}
	versions, err := client.ListVersions(ctx, bucket, key)
	if err != nil {
		return nil, err
	}
	var readErr, archived error
	for _, v := range versions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if v.Key != key || v.DeleteMarker || v.VersionID == "" || v.Size != size {
			continue
		}
		data, err := client.GetVersion(ctx, bucket, key, v.VersionID, size)
		if err != nil {
			readErr = err
			var storageErr *store.Error
			if errors.As(err, &storageErr) && storageErr.Code == "InvalidObjectState" && v.VersionID != "null" {
				// A length match alone cannot authenticate the ciphertext. Observe the candidate without
				// requesting recall, then keep searching for a readable, checksum-matching version.
				state, probeErr := client.RecallVersion(ctx, bucket, key, v.VersionID, 0)
				if probeErr == nil {
					switch state.State {
					case "pending":
						archived = errPendingCandidate
					case "archived":
						archived = errArchivedCandidate
					}
				}
			}
			continue
		}
		if int64(len(data)) == size && store.Checksum(data) == checksum {
			return data, nil
		}
	}
	return nil, errors.Join(errors.New("no readable version matches the indexed part"), archived, readErr)
}

// keyless is store.Keyless that also drops a path error's path, which names the object's key.
func keyless(err error) error {
	var p *os.PathError
	if errors.As(err, &p) {
		return fmt.Errorf("%s: %w", p.Op, p.Err)
	}
	clean := store.Keyless(err)
	for _, state := range []error{errPendingCandidate, errArchivedCandidate} {
		if errors.Is(err, state) && !errors.Is(clean, state) {
			clean = errors.Join(clean, state)
		}
	}
	return clean
}
