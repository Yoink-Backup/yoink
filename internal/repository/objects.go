package repository

import (
	"archive/tar"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

// BucketIndexFormat identifies a payload indexing separately retained encrypted objects.
const BucketIndexFormat = "bucket-index"

// BucketIndex is a bucket run's payload: the source bucket and every object current at the run.
type BucketIndex struct {
	Bucket  string         `json:"bucket"`
	Objects []BucketObject `json:"objects"`
}

// BucketObject is one key of the source at a run: the version it had, its size and SHA-256 (hex), and the stored object
// that holds it, with its parts' versions in the objects repository and when that copy was written.
type BucketObject struct {
	Key           string       `json:"key"`
	SourceVersion string       `json:"sourceVersion"`
	Size          int64        `json:"size"`
	SHA256        string       `json:"sha256"`
	LastModified  time.Time    `json:"lastModified"`
	ID            string       `json:"id"`
	Parts         []ObjectPart `json:"parts"`
	// StoredAt is when the copy was written, taken before its first part's upload, so no part's lock began earlier.
	// An index written before the objects repository records none, and its objects are never reused.
	StoredAt time.Time `json:"storedAt,omitzero"`
	// Metadata is the version's metadata as its source answered it (s3.Metadata: content headers and user metadata by
	// lower-case name), which a restore writes with it; none in an index written before the seal kept it.
	Metadata map[string]string `json:"metadata,omitempty"`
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
func (o BucketObject) Reusable(run time.Time) bool {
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

// A bucket data set stores each version of a source object under objects/<id>/<part> of its place in the
// objects repository, once per reuse window (ReuseDays), where id is random (a chunk) or derived under the namespace's
// key (an object set's object, DerivedObjectID) and of no meaning: a run's plaintext manifest lists the IDs it
// references (References), which the copier copies to the second region before the run's manifest, so no name may
// tell what an object holds. A run's index, its payload, maps the source's keys and versions to these
// objects.
var (
	objectPartRE   = regexp.MustCompile(`^objects/[0-9a-f]{32}/\d{5}\.age$`)
	objectRecordRE = regexp.MustCompile(`^objects/[0-9a-f]{32}/record\.age$`)
	objectIDRE     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	objectKeyRE    = regexp.MustCompile(`/objects/([0-9a-f]{32})/\d{5}\.age$`)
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

// ObjectRecordName is the name of a stored object's record within its data set's place: its BucketObject, encrypted to
// the run's recipients, which a seal writes after the object's last part, so a record proves the object complete to
// a later attempt that derives the same ID (DerivedObjectID). No restore reads it.
func ObjectRecordName(id string) string { return "objects/" + id + "/record.age" }

// IsObjectRecordName says whether name is a stored object's record within a place: objects/<id>/record.age.
func IsObjectRecordName(name string) bool { return objectRecordRE.MatchString(name) }

// IsObjectID says whether id is an object ID: 32 lower-case hex digits.
func IsObjectID(id string) bool { return objectIDRE.MatchString(id) }

// ObjectRecordKey is the key of a stored object's record: objects/<id>/record.age within the data set's place.
func (d DataSet) ObjectRecordKey(id string) (string, error) {
	if err := d.Validate(); err != nil {
		return "", err
	}
	if !IsObjectID(id) {
		return "", fmt.Errorf("%q is no object ID", id)
	}
	return d.Prefix() + ObjectRecordName(id), nil
}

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

// A procedure point's object sets (versionedObjectSet artifacts) lie in the objects repository like a bucket data set's
// objects; the point's archive holds each set's BucketIndex as the entry objectsets/<artifact>.json right after its
// catalog.json, and the manifest's check objectset/<artifact> holds that entry's SHA-256.

// MaxObjectIndex bounds one object set's index.
const MaxObjectIndex = 256 << 20

var artifactRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,127}$`)

// IsArtifactName says whether name is a procedure artifact's name.
func IsArtifactName(name string) bool { return artifactRE.MatchString(name) }

// ObjectSetEntry is the archive entry of an object set's index.
func ObjectSetEntry(artifact string) string { return "objectsets/" + artifact + ".json" }

// ObjectSetCheck is the manifest check that holds the SHA-256 of an object set's index.
func ObjectSetCheck(artifact string) string { return "objectset/" + artifact }

// ObjectSetArtifact is the artifact whose index an archive entry is, false for any other entry.
func ObjectSetArtifact(entry string) (string, bool) {
	artifact, ok := strings.CutPrefix(entry, "objectsets/")
	artifact, isIndex := strings.CutSuffix(artifact, ".json")
	return artifact, ok && isIndex && IsArtifactName(artifact)
}

// IsObjectSetEntry says whether an archive entry is an object set's index.
func IsObjectSetEntry(entry string) bool {
	_, ok := ObjectSetArtifact(entry)
	return ok
}

// ReadPointIndexes reads a point archive's object set indexes, which follow its catalog, and its chunk index, which
// follows them, each checked against the manifest's checks, and stops at the first other entry; the rest of r stays
// unread. Every index the checks name must be there; a point sealed before chunking has no chunk index (nil).
func ReadPointIndexes(r io.Reader, checks map[string]string) (map[string]BucketIndex, *ChunkIndex, error) {
	t := tar.NewReader(r)
	out := map[string]BucketIndex{}
	var chunks *ChunkIndex
	for first := true; ; first = false {
		h, err := t.Next()
		if err != nil && err != io.EOF {
			return nil, nil, err
		}
		if first {
			if err == io.EOF || h.Name != CatalogName {
				return nil, nil, errors.New("the point's archive does not start with its catalog")
			}
			continue
		}
		if err == nil && h.Name == ChunkIndexEntry && chunks == nil {
			if chunks, err = readChunkIndex(t, checks); err != nil {
				return nil, nil, err
			}
			continue
		}
		artifact, ok := "", false
		if err == nil && chunks == nil {
			artifact, ok = ObjectSetArtifact(h.Name)
		}
		if !ok {
			for check := range checks {
				if a, isSet := strings.CutPrefix(check, "objectset/"); isSet {
					if _, found := out[a]; !found {
						return nil, nil, fmt.Errorf("the point lacks the object index of %s", a)
					}
				}
			}
			if chunks == nil && checks[ChunksCheck] != "" {
				return nil, nil, errors.New("the point lacks its chunk index")
			}
			return out, chunks, nil
		}
		raw, err := io.ReadAll(io.LimitReader(t, MaxObjectIndex+1))
		if err != nil {
			return nil, nil, err
		}
		if len(raw) > MaxObjectIndex || Digest(raw) != checks[ObjectSetCheck(artifact)] {
			return nil, nil, fmt.Errorf("the object index of %s differs from its manifest", artifact)
		}
		var index BucketIndex
		if err := json.Unmarshal(raw, &index); err != nil {
			return nil, nil, fmt.Errorf("the object index of %s: %w", artifact, err)
		}
		out[artifact] = index
	}
}
