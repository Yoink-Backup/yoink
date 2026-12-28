package repository

import (
	"strconv"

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

// Sizes are objects' sizes by key: what CopyState looks a point's references up in.
type Sizes map[string]int64
