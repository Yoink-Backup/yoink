package repository

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"time"
)

// ObjectEpoch is how long a stored object's derived ID stays the same (DerivedObjectID): short enough that a copy
// written at an epoch's start is still reusable at its end (ReuseDays, less ReuseMargin and a day of slack), so a
// retry that finds a complete copy of its own ID may always reference it, and a later epoch stores a version afresh
// under another ID instead of meeting the locked parts of an expired copy.
const ObjectEpoch = (ReuseDays-1)*24*time.Hour - ReuseMargin

// ObjectIDKey is the key a namespace's stored objects' IDs derive from (DerivedObjectID): derived from the cluster's
// restore master with HKDF-SHA-256 like the chunker's key, under a salt of its own, stored nowhere. A restore needs
// no such key.
func ObjectIDKey(master []byte, cluster, namespace string) ([]byte, error) {
	if len(master) < MasterBytes {
		return nil, fmt.Errorf("the restore master holds %d bytes, fewer than %d", len(master), MasterBytes)
	}
	return hkdf.Key(sha256.New, master, []byte("yoink-backup.org object id v1"), cluster+"/"+namespace, 32)
}

// ObjectVersion is the source version a stored object holds: its data set, key and version, and for a null version
// (written while versioning was off, and replaced in place) the write it was copied of.
type ObjectVersion struct {
	DataSet      string
	Key          string
	VersionID    string
	LastModified time.Time
}

// DerivedObjectID is the ID of the attempt-th copy of a version stored in the epoch of at: an HMAC under the
// namespace's object key, so a seal that retries finds the copy an unsealed attempt wrote, and the name, which the
// plaintext manifests list, tells nothing without the key. A later attempt names a copy afresh when an earlier one's
// parts exist without a complete record.
func DerivedObjectID(key []byte, v ObjectVersion, at time.Time, attempt int) string {
	mac := hmac.New(sha256.New, key)
	for _, s := range []string{v.DataSet, v.Key, v.VersionID} {
		_ = binary.Write(mac, binary.BigEndian, uint32(len(s)))
		mac.Write([]byte(s))
	}
	_ = binary.Write(mac, binary.BigEndian, v.LastModified.UnixNano())
	_ = binary.Write(mac, binary.BigEndian, at.UnixNano()/int64(ObjectEpoch))
	_ = binary.Write(mac, binary.BigEndian, uint32(attempt))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}
