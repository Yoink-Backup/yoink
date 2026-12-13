package repository

import (
	"strconv"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// CopySize is what one copy of a point holds at its site, in bytes as stored: compressed and encrypted, as the
// repositories' listings count them.
type CopySize struct {
	// Own are the copy's own objects in the points repository: its parts, manifest, catalog and file list, which no
	// other point shares.
	Own int64
	// Referenced are the objects the point references in the site's objects repository (its chunks),
	// each counted in full, also where other points of the data set reference it too.
	Referenced int64
	// Unique is Own plus the referenced objects that no other point of the data set at this site references: what the
	// site holds for this point alone. UniqueKnown is false while a manifest of the data set there could not be read,
	// since a point nobody could read may share any object.
	Unique      int64
	UniqueKnown bool
}

// Stored is everything the copy needs at its site: Own and Referenced. Points of one data set share referenced
// objects, so their stored sizes add up to more than the data set holds, and their unique sizes to less.
func (c CopySize) Stored() int64 { return store.AddBytes(c.Own, c.Referenced) }

// LogicalBytes are the bytes the point captured, before compression and encryption: its payload's plaintext and the
// data its payload only names, its files' chunks, the ones it reuses from earlier points included. It is what a restore of the point writes.
func (m *Manifest) LogicalBytes() int64 {
	return store.AddBytes(m.Payload.Size, m.DataBytes())
}

// DataBytes is the plaintext size of the chunks named by the payload.
func (m *Manifest) DataBytes() int64 {
	return checkBytes(m.Checks["chunkBytes"])
}

// checkBytes is a manifest check's byte count, 0 when it has none or none that reads as one.
func checkBytes(check string) int64 {
	n, err := strconv.ParseUint(check, 10, 63)
	if err != nil {
		return 0
	}
	return int64(n)
}

// Sizes are a listing's objects' sizes by key: what a point's references are looked up in. An objects repository holds
// the most objects of any, so its listing is kept as no more than this.
type Sizes map[string]int64

// SizesOf indexes a listing by key.
func SizesOf(objects []store.Object) Sizes {
	out := make(Sizes, len(objects))
	for _, o := range objects {
		out[o.Key] = o.Size
	}
	return out
}

// SizeIndex measures the copies of one site's points from its two listings: the points repository's and the objects
// repository's. Count every manifest of a data set before asking for a copy's size, or its unique bytes count objects
// that an uncounted point shares.
type SizeIndex struct {
	runs    map[string]int64 // a run's directory => the bytes of its objects
	objects map[string]int64 // <data set's prefix>objects/<id>/ => the bytes of the object's parts and record
	listed  bool             // whether the objects repository was listed
	refs    map[string]int   // <data set's prefix>objects/<id>/ => the counted manifests that reference it
	partial map[string]bool  // data sets (their prefix) with a manifest that could not be counted
}

// NewSizeIndex indexes a points repository's listing and its site's objects repository's (stored; nil when it was not
// listed, which leaves a copy that references objects without a size).
func NewSizeIndex(objects map[string]store.Object, stored Sizes) *SizeIndex {
	x := &SizeIndex{runs: map[string]int64{}, objects: map[string]int64{}, listed: stored != nil, refs: map[string]int{}, partial: map[string]bool{}}
	for key, o := range objects {
		if dir, ok := runDir(key); ok {
			x.runs[dir] = store.AddBytes(x.runs[dir], o.Size)
		}
	}
	for key, size := range stored {
		if dir, ok := objectDir(key); ok {
			x.objects[dir] = store.AddBytes(x.objects[dir], size)
		}
	}
	return x
}

// runDir is the directory of the run a key of a points repository belongs to:
// <cluster>/<namespace>/<data set>/backups/<yyyy>/<mm>/<dd>/<run>/.
func runDir(key string) (string, bool) {
	return cutSegments(key, 8, 3, "backups")
}

// objectDir is the directory of the stored object a key of an objects repository belongs to:
// <cluster>/<namespace>/<data set>/objects/<id>/.
func objectDir(key string) (string, bool) {
	return cutSegments(key, 5, 3, "objects")
}

// cutSegments returns the first n segments of a key with their trailing slash, when the key is longer and its segment
// at names the kind of place.
func cutSegments(key string, n, at int, kind string) (string, bool) {
	end, seen := 0, 0
	for seen < n {
		i := strings.IndexByte(key[end:], '/')
		if i < 0 {
			return "", false
		}
		if seen == at && key[end:end+i] != kind {
			return "", false
		}
		end += i + 1
		seen++
	}
	return key[:end], true
}

// Count adds a manifest's references to the index: each object it names is referenced by one more point.
func (x *SizeIndex) Count(m *Manifest) {
	seen := map[string]bool{}
	for _, id := range m.References {
		dir := m.DataSet.Prefix() + "objects/" + id + "/"
		if !seen[dir] {
			seen[dir] = true
			x.refs[dir]++
		}
	}
}

// Uncounted says that a manifest of the data set could not be read, so no copy of the data set knows its unique bytes.
func (x *SizeIndex) Uncounted(d DataSet) { x.partial[d.Prefix()] = true }

// Copy measures the copy of the counted manifest m in dir. ok is false when the point references objects and the
// site's objects repository was not listed: the copy's size is then unknown, never smaller.
func (x *SizeIndex) Copy(m *Manifest, dir string) (size CopySize, ok bool) {
	size.Own = x.runs[dir]
	size.Unique = size.Own
	size.UniqueKnown = !x.partial[m.DataSet.Prefix()]
	if len(m.References) > 0 && !x.listed {
		return CopySize{}, false
	}
	// by ID, which the manifest holds: a point references as many objects as the objects repository holds of it
	seen := make(map[string]bool, len(m.References))
	for _, id := range m.References {
		if seen[id] {
			continue
		}
		seen[id] = true
		o := m.DataSet.Prefix() + "objects/" + id + "/"
		size.Referenced = store.AddBytes(size.Referenced, x.objects[o])
		if x.refs[o] <= 1 {
			size.Unique = store.AddBytes(size.Unique, x.objects[o])
		}
	}
	return size, true
}
