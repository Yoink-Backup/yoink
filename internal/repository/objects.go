package repository

import (
	"archive/tar"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

// StoredObject is one object of the objects repository, a chunk's stored copy: the size and SHA-256 (hex) of its
// plaintext, its ID, its parts with their versions, and when it was written.
type StoredObject struct {
	Size   int64        `json:"size"`
	SHA256 string       `json:"sha256"`
	ID     string       `json:"id"`
	Parts  []ObjectPart `json:"parts"`
	// StoredAt is when the copy was written, taken before its first part's upload, so no part's lock began earlier.
	StoredAt time.Time `json:"storedAt,omitzero"`
}

// The objects repository (class r60) holds every stored object, locked in compliance mode for ObjectDays from each
// part's write. No key may extend a lock (the repositories grant no retention right), so a later run reuses a stored copy only
// while it was written at most ReuseDays, less ReuseMargin, before the run's start: the copy then stays locked for at
// least the run's own retention (PointDays) in both regions. Older
// copies are stored again. A deleted source object therefore stays in the backups at most ObjectDays after deletion.
const (
	ObjectDays = 60
	PointDays  = 30
	ReuseDays  = ObjectDays - PointDays
	// ReuseMargin counts against reuse how much later than the run its lock may start: the clocks' skew, the run's own
	// time until its manifest is written (which starts the run's lock) and the copier's delay to the second region,
	// where the manifest's copy is locked from the copier's write, together. The copier holds back a manifest that
	// would still outlive an object it references there; its run's point then has no copy in the second region, and the
	// next run stores the object again.
	ReuseMargin = 24 * time.Hour
)

// Reusable says whether a run that starts at run may reference this stored copy instead of storing the version again.
func (o StoredObject) Reusable(run time.Time) bool {
	return !o.StoredAt.IsZero() && !o.StoredAt.After(run) && !o.StoredAt.Before(run.AddDate(0, 0, -ReuseDays).Add(ReuseMargin))
}

// ObjectPart is one stored part of an object: its name in the data set's place, its version, its ciphertext's size and
// SHA-256 (base64).
type ObjectPart struct {
	Name      string `json:"name"`
	VersionID string `json:"versionId"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
}

// A point's chunks lie under objects/<id>/<part> of its data set's place in the objects repository, each stored once per
// reuse window (ReuseDays), where id is random and of no meaning: a run's plaintext manifest lists the IDs it references
// (References), which the copier copies to the second region before the run's manifest, so no name may tell what an
// object holds. The point's chunk index maps its files to these objects.
var (
	objectPartRE = regexp.MustCompile(`^objects/[0-9a-f]{32}/\d{5}\.age$`)
	objectIDRE   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	objectKeyRE  = regexp.MustCompile(`/objects/([0-9a-f]{32})/\d{5}\.age$`)
)

// NewObjectID is a random object ID: 128 bits, hex.
func NewObjectID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail
	}
	return hex.EncodeToString(b)
}

// ObjectPartName is the name of an object's n-th part within its data set's place.
func ObjectPartName(id string, n int) string { return fmt.Sprintf("objects/%s/%05d.age", id, n) }

// ObjectPartKey is the key of an object's part: objects/<id>/<nnnnn>.age within the data set's place. Any other name is
// refused.
func (d DataSet) ObjectPartKey(name string) (string, error) {
	if err := d.Validate(); err != nil {
		return "", err
	}
	if !objectPartRE.MatchString(name) {
		return "", fmt.Errorf("%q is no part objects/<id>/<nnnnn>.age", name)
	}
	return d.Prefix() + name, nil
}

// IsObjectID says whether id is an object ID: 32 lower-case hex digits.
func IsObjectID(id string) bool { return objectIDRE.MatchString(id) }

// ObjectIDOf is the object ID of an object part's key, false for any other key.
func ObjectIDOf(key string) (string, bool) {
	m := objectKeyRE.FindStringSubmatch(key)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// IsObjectKey says whether key is an object part's, under a place's objects/.
func IsObjectKey(key string) bool {
	_, ok := ObjectIDOf(key)
	return ok && strings.Count(key, "/") == 5
}

// IsObjectPartName says whether name is an object's part within a place: objects/<id>/<nnnnn>.age.
func IsObjectPartName(name string) bool { return objectPartRE.MatchString(name) }

// AddReferenceCounts merges a validated manifest's counts for one DataSet. Zero marks a disputed ID.
func (m *Manifest) AddReferenceCounts(out map[string]int) {
	for i, n := range m.ReferencePartCounts {
		id := m.References[i]
		if known, found := out[id]; found && known != n {
			out[id] = 0
			continue
		}
		out[id] = n
	}
}

// ReadChunkIndex reads a point archive's chunk index, which follows its catalog, checked against the manifest's checks,
// and stops there; the rest of r stays unread. A point sealed before chunking has none (nil), unless its checks name one.
func ReadChunkIndex(r io.Reader, checks map[string]string) (*ChunkIndex, error) {
	t := tar.NewReader(r)
	h, err := t.Next()
	if err != nil {
		// the archive's reader failed (a part's fetch or decryption): its reason, not a guess at the layout
		return nil, fmt.Errorf("the point's archive: %w", err)
	}
	if h.Name != CatalogName {
		return nil, errors.New("the point's archive does not start with its catalog")
	}
	h, err = t.Next()
	if err != nil && err != io.EOF {
		return nil, err
	}
	if err == nil && h.Name == ChunkIndexEntry {
		return readChunkIndex(t, checks)
	}
	if checks[ChunksCheck] != "" {
		return nil, errors.New("the point lacks its chunk index")
	}
	return nil, nil
}

// PointContents is what a chunked point's archive holds: its frozen catalog, its chunk index and its evidence, the
// list of its files with each one's length and SHA-256.
type PointContents struct {
	Catalog  []byte
	Index    *ChunkIndex
	Evidence []byte
}

// maxArchiveEntry bounds the catalog and the evidence a point's archive holds.
const maxArchiveEntry = 64 << 20

// ReadPointArchive reads a chunked point's archive, checked against the manifest's checks: its catalog first, its chunk
// index and its evidence, and nothing else.
func ReadPointArchive(r io.Reader, checks map[string]string) (*PointContents, error) {
	t := tar.NewReader(r)
	var a PointContents
	for {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch {
		case h.Typeflag != tar.TypeReg:
			return nil, fmt.Errorf("point archive entry %q is no plain file", h.Name)
		case h.Name == CatalogName && a.Catalog == nil:
			if a.Catalog, err = readEntry(t); err != nil {
				return nil, err
			}
		case h.Name == ChunkIndexEntry && a.Index == nil && a.Catalog != nil:
			if a.Index, err = readChunkIndex(t, checks); err != nil {
				return nil, err
			}
		case h.Name == EvidenceName && a.Evidence == nil:
			if a.Evidence, err = readEntry(t); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("point archive entry %q is neither its catalog, its chunk index nor its evidence, or a second one", h.Name)
		}
	}
	if a.Catalog == nil || checks["catalog"] == "" || Digest(a.Catalog) != checks["catalog"] {
		return nil, errors.New("the point's catalog differs from its manifest")
	}
	if a.Index == nil || a.Evidence == nil {
		return nil, errors.New("the point lacks its chunk index or its evidence")
	}
	return &a, nil
}

func readEntry(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxArchiveEntry+1))
	if err == nil && len(b) > maxArchiveEntry {
		err = fmt.Errorf("a point archive's entry exceeds %d bytes", maxArchiveEntry)
	}
	return b, err
}
