package offline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A point's chunks restore offline from the objects repository of a copy's region: a part is found by its key, not by
// the version the index names: those are the first region's, and the second region's copy has its own. The key's
// retained versions are checked against the encrypted part's evidence, including when a delete marker hides the part
// or another version holds different bytes.

// Every part belongs to its indexed object. If the manifest declares shared
// references, the encrypted index must account for the exact same set.
func checkIndexParts(objects []repository.StoredObject, m *repository.Manifest) error {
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

// writeObject decrypts and checks every indexed part, including parts for empty objects.
func writeObject(ctx context.Context, sites pointSites, ds repository.DataSet, o repository.StoredObject, w io.Writer, id *age.X25519Identity) error {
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
func retainedVersion(ctx context.Context, st store.Store, key string, size int64, checksum string) ([]byte, error) {
	if size <= 0 || size > repository.PartSize+(1<<20) {
		return nil, errors.New("invalid stored part size")
	}
	versions, err := st.ListVersions(ctx, key)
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
		data, err := st.Get(ctx, key, v.VersionID, "", size)
		if err != nil {
			readErr = err
			var storageErr *store.Error
			recall, ok := st.(*s3.Bucket) // only S3's archive storage classes keep a version unreadable until its recall
			if ok && errors.As(err, &storageErr) && storageErr.Code == "InvalidObjectState" && v.VersionID != "null" {
				// A length match alone cannot authenticate the ciphertext. Observe the candidate without
				// requesting recall, then keep searching for a readable, checksum-matching version.
				state, probeErr := recall.Client.RecallVersion(ctx, recall.Name, key, v.VersionID, 0)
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
