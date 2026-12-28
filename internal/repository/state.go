package repository

import (
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// The states of a backup's copy in one listing of its repository (api.VisiblePoint's State).
const (
	// CopyVisible: the listing holds every part the manifest names, at its size, and every part of each object the
	// backup references.
	CopyVisible = "Visible"
	// CopyMissingParts: the manifest names a part the listing lacks or holds at another size.
	CopyMissingParts = "MissingParts"
	// CopyUnverified: the manifest could not be read, or how many parts a referenced object has is unknown or disputed.
	CopyUnverified = "Unverified"
)

// CopyState is how the copy of the backup in dir, described by its manifest m, stands in one listing of its repository
// (objects by key) and the listing of the objects repository of the same region (stored), where the parts of the
// objects it references lie; a nil stored leaves a backup with references Unverified. known gives the part counts the data set's other manifests record for its references; it is called
// only for an older manifest that records none of its own. The error says why a copy is Unverified, nil when the
// counts are simply unknown.
func CopyState(m *Manifest, dir string, objects map[string]store.Object, stored Sizes, known func() (map[string]int, error)) (string, error) {
	return CopyStateOf(m, dir, objects, listedReferences{m, stored}, stored != nil, known)
}

// References are a manifest's references and what the objects repository holds of them, as a reader keeps both.
type References interface {
	Len() int
	// ID is the i-th referenced object's ID; only an older manifest has it asked for.
	ID(i int) string
	// Stored says whether part n of the i-th referenced object is listed.
	Stored(i, n int) bool
}

type listedReferences struct {
	m      *Manifest
	stored Sizes
}

func (r listedReferences) Len() int        { return len(r.m.References) }
func (r listedReferences) ID(i int) string { return r.m.References[i] }
func (r listedReferences) Stored(i, n int) bool {
	_, ok := r.stored[r.m.DataSet.Prefix()+ObjectPartName(r.m.References[i], n)]
	return ok
}

// CopyStateOf is CopyState over a reader's own index of the objects repository; listed says whether that was listed.
// The references are refs, not m's.
func CopyStateOf(m *Manifest, dir string, objects map[string]store.Object, refs References, listed bool, known func() (map[string]int, error)) (string, error) {
	for _, p := range m.Payload.Parts {
		o, ok := objects[dir+p.Name]
		if !ok || o.Size != p.Size {
			return CopyMissingParts, nil
		}
	}
	if refs.Len() > 0 && !listed {
		return CopyUnverified, errors.New("the objects repository of this region was not listed")
	}
	var counts map[string]int
	var err error
	if refs.Len() > 0 && m.ReferencePartCounts == nil {
		counts, err = known()
	}
	for i := range refs.Len() {
		var count int
		if m.ReferencePartCounts != nil {
			count = m.ReferencePartCounts[i]
		} else {
			recorded, found := counts[refs.ID(i)]
			if found && recorded == 0 {
				return CopyUnverified, errors.New("conflicting counts for a required shared object")
			}
			count = recorded
		}
		if count == 0 {
			return CopyUnverified, err
		}
		for n := range count {
			if !refs.Stored(i, n) {
				return CopyMissingParts, nil
			}
		}
	}
	return CopyVisible, nil
}

// PointID is a point's ID, the SHA-256 of its manifest as stored, which a Restore's recoveryPointRef names.
func PointID(manifest []byte) string { return Digest(manifest) }

// Digest is the SHA-256 of an object as a manifest's checks pin it: sha256:<hex>.
func Digest(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }
