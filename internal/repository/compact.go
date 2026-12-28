package repository

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"slices"
)

// ObjectID is an object ID's 128 bits.
type ObjectID [16]byte

// Reference is one of a manifest's references as a reader that holds many keeps it: 17 bytes, where the ID as text
// takes three times as much. Valid is false for an ID of another shape, which no stored object has.
type Reference struct {
	ID    ObjectID
	Valid bool
}

// ParseObjectID reads an object ID, 32 lower-case hex digits.
func ParseObjectID(id string) (out ObjectID, ok bool) { return parseObjectID(id) }

func parseObjectID[T string | []byte](id T) (out ObjectID, ok bool) {
	if len(id) != 2*len(out) {
		return out, false
	}
	for i := range len(id) {
		c := id[i]
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c -= 'a' - 10
		default:
			return ObjectID{}, false
		}
		out[i/2] = out[i/2]<<4 | c
	}
	return out, true
}

// referenceList reads a manifest's references from their JSON without making a string of any; odd says that one is not
// a plain object ID.
type referenceList struct {
	refs []Reference
	odd  bool
}

// UnmarshalJSON takes a JSON array of strings, which the decoder has already checked to be valid JSON.
func (l *referenceList) UnmarshalJSON(data []byte) error {
	l.refs, l.odd = nil, false
	if string(data) == "null" {
		return nil
	}
	if len(data) == 0 || data[0] != '[' {
		l.odd = true
		return nil
	}
	// an ID takes at least its 32 digits, two quotes and a comma
	l.refs = make([]Reference, 0, len(data)/35+1)
	for i := 1; i < len(data)-1; i++ {
		switch data[i] {
		case ' ', '\t', '\r', '\n', ',':
		case '"':
			end := i + 2*len(ObjectID{}) + 1
			if end >= len(data) || data[end] != '"' {
				l.odd = true
				return nil
			}
			id, ok := parseObjectID(data[i+1 : end])
			if !ok {
				l.odd = true
				return nil
			}
			l.refs = append(l.refs, Reference{ID: id, Valid: true})
			i = end
		default:
			l.odd = true
			return nil
		}
	}
	return nil
}

// ReadManifestCompact is ReadManifest for a reader that measures many references: the manifest comes without its
// References, which come compact beside it. It accepts and refuses what ReadManifest does.
func ReadManifestCompact(data []byte) (*Manifest, []Reference, error) {
	var j struct {
		manifestJSON
		References referenceList `json:"references,omitempty"`
	}
	if err := json.Unmarshal(data, &j); err == nil && !j.References.odd {
		refs, counts := j.References.refs, j.ReferencePartCounts
		j.ReferencePartCounts = nil
		m := j.manifest()
		if m.Validate() == nil && validCounts(refs, counts) {
			m.ReferencePartCounts = counts
			return &m, refs, nil
		}
	}
	// anything unusual is read in full, which also says what is wrong with it
	m, err := ReadManifest(data)
	if err != nil {
		return nil, nil, err
	}
	refs := make([]Reference, len(m.References))
	for i, id := range m.References {
		refs[i].ID, refs[i].Valid = parseObjectID(id)
	}
	m.References = nil
	return m, refs, nil
}

// validCounts is Validate's check of part counts against the references they count.
func validCounts(refs []Reference, counts []int) bool {
	if counts == nil {
		return true
	}
	if len(refs) != len(counts) || slices.ContainsFunc(counts, func(n int) bool { return n < 1 || n > 100000 }) {
		return false
	}
	ids := make([]ObjectID, len(refs))
	for i, r := range refs {
		ids[i] = r.ID
	}
	slices.SortFunc(ids, ObjectID.Compare)
	return len(slices.Compact(ids)) == len(refs)
}

// Compare orders object IDs as their hex text does.
func (a ObjectID) Compare(b ObjectID) int {
	if c := cmp.Compare(binary.BigEndian.Uint64(a[:8]), binary.BigEndian.Uint64(b[:8])); c != 0 {
		return c
	}
	return cmp.Compare(binary.BigEndian.Uint64(a[8:]), binary.BigEndian.Uint64(b[8:]))
}

// WithReferences is a compactly read manifest with the references as text again, where it records a part count for
// each: what AddReferenceCounts takes of it. A reference of another shape, which no such manifest holds, stays empty.
func (m *Manifest) WithReferences(refs []Reference) *Manifest {
	out := *m
	out.References = make([]string, len(m.ReferencePartCounts))
	for i := range out.References {
		out.References[i] = IndexedReferences{Refs: refs}.ID(i)
	}
	return &out
}
