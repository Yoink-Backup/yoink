package repository_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A stored object's ID derives from the namespace's object key, the data set, the source version and the reuse epoch
// and attempt, so a retry finds what an unsealed attempt wrote while the names tell nothing without the key.
func TestAnObjectIDDerivesFromItsVersionUnderTheNamespacesKey(t *testing.T) {
	master := bytes.Repeat([]byte("m"), repository.MasterBytes)
	key, err := repository.ObjectIDKey(master, "lab", "shop")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := repository.ObjectIDKey(master, "lab", "other")
	v := repository.ObjectVersion{DataSet: "orders", Key: "a.bin", VersionID: "v1"}
	at := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	id := repository.DerivedObjectID(key, v, at, 0)
	if !repository.IsObjectPartName(repository.ObjectPartName(id, 0)) {
		t.Fatalf("%q is no object ID", id)
	}
	if repository.DerivedObjectID(key, v, at.Add(time.Hour), 0) != id {
		t.Fatal("an attempt an hour later derives another ID")
	}
	for name, got := range map[string]string{
		"another attempt":   repository.DerivedObjectID(key, v, at, 1),
		"another namespace": repository.DerivedObjectID(other, v, at, 0),
		"another data set":  repository.DerivedObjectID(key, repository.ObjectVersion{DataSet: "carts", Key: "a.bin", VersionID: "v1"}, at, 0),
		"another version":   repository.DerivedObjectID(key, repository.ObjectVersion{DataSet: "orders", Key: "a.bin", VersionID: "v2"}, at, 0),
		"another write":     repository.DerivedObjectID(key, repository.ObjectVersion{DataSet: "orders", Key: "a.bin", VersionID: "null", LastModified: at}, at, 0),
		"another epoch":     repository.DerivedObjectID(key, v, at.Add(repository.ObjectEpoch), 0),
	} {
		if got == id {
			t.Errorf("%s derives the same ID", name)
		}
	}
}

// Within one epoch, a copy written at its start is still reusable by a run at its end, so a retry never meets a copy of
// its own ID that it may not reuse for its age.
func TestACopyOfTheSameEpochIsAlwaysReusable(t *testing.T) {
	start := time.Unix(0, 0).UTC().Add(100 * repository.ObjectEpoch)
	o := repository.BucketObject{StoredAt: start}
	if !o.Reusable(start.Add(repository.ObjectEpoch - time.Second)) {
		t.Fatal("a copy from the epoch's start is not reusable at its end")
	}
}
