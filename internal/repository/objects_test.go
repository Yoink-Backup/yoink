package repository_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A bucket data set's objects lie in its place under objects/<id>/<part>, each ID random and of no meaning: the plaintext
// manifest lists the IDs a run references, so no name may carry what an object holds.
func TestAnObjectsNameIsItsRandomIDAndPart(t *testing.T) {
	ds := repository.DataSet{Cluster: "inner", Namespace: "gitlab", Name: "lfs"}
	a, b := repository.NewObjectID(), repository.NewObjectID()
	if a == b || len(a) != 32 || strings.Trim(a, "0123456789abcdef") != "" {
		t.Fatalf("IDs %q %q", a, b)
	}
	key, err := ds.ObjectPartKey(repository.ObjectPartName(a, 3))
	if err != nil || key != "inner/gitlab/lfs/objects/"+a+"/00003.age" {
		t.Fatalf("%q, %v", key, err)
	}
	id, ok := repository.ObjectIDOf(key)
	if !ok || id != a {
		t.Fatalf("ID of %s: %q %v", key, id, ok)
	}
	for _, name := range []string{"objects/" + a + "/3.age", "objects/../x/00001.age", "objects/" + a[:31] + "/00001.age", "data/00001.age", "manifest.json"} {
		if _, err := ds.ObjectPartKey(name); err == nil {
			t.Errorf("%q is taken as an object's part", name)
		}
	}
	if _, ok := repository.ObjectIDOf("inner/gitlab/lfs/backups/2026/11/25/20261125t040000z/manifest.json"); ok {
		t.Error("a manifest is taken for an object")
	}
}

// The manifest carries the IDs its run references, in plaintext, which the copier copies to the second region first.
func TestTheManifestListsTheObjectsItsRunReferences(t *testing.T) {
	m := repository.Manifest{
		Format: 1, Kind: "bucket", DataSet: repository.DataSet{Cluster: "inner", Namespace: "gitlab", Name: "lfs"},
		Run: "20261125t040000z", Recipients: []string{"age1x"}, References: []string{"a", "b"},
		Payload: repository.Payload{Parts: []repository.Part{{Name: repository.PartName(0), SHA256: "x"}}},
	}
	data, err := json.Marshal(m)
	if err != nil || !strings.Contains(string(data), `"references":["a","b"]`) {
		t.Fatalf("%s, %v", data, err)
	}
	read, err := repository.ReadManifest(data)
	if err != nil || strings.Join(read.References, ",") != "a,b" {
		t.Fatalf("%+v, %v", read, err)
	}
}

func TestManifestValidatesReferencePartCounts(t *testing.T) {
	id := repository.NewObjectID()
	for _, counts := range [][]int{{}, {0}, {-1}, {100001}, {1, 1}} {
		m := repository.Manifest{Kind: "bucket", DataSet: repository.DataSet{Cluster: "lab", Namespace: "app", Name: "blobs"}, Run: "20261125t040000z", Recipients: []string{"age1x"}, References: []string{id}, ReferencePartCounts: counts, Payload: repository.Payload{Parts: []repository.Part{{Name: repository.PartName(0), SHA256: "x"}}}}
		if err := m.Validate(); err == nil {
			t.Errorf("accepted counts %v", counts)
		}
	}
}

// A stored object lies in the objects repository (r60), locked 60 days from its write, and no key may extend a lock: a
// later run reuses it only while it was written at most 30 days (the reuse window) before the run's start, so the
// object outlives every run that references it by the run's own 30 days. A day's margin counts against reuse: the
// clocks' skew, the run's own time until its manifest's write (which starts the run's lock) and the copier's delay.
func TestAStoredObjectIsReusedOnlyWithinTheReuseWindow(t *testing.T) {
	if repository.ObjectDays != 60 || repository.ReuseDays != 30 || repository.ObjectDays-repository.ReuseDays < 30 {
		t.Fatalf("classes: objects %d days, reuse %d days", repository.ObjectDays, repository.ReuseDays)
	}
	run := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		stored time.Time
		reuse  bool
	}{
		{run.AddDate(0, 0, -28), true},
		{run.AddDate(0, 0, -29), true},
		{run.AddDate(0, 0, -29).Add(-time.Hour), false}, // within the margin
		{run.AddDate(0, 0, -30), false},
		{run.AddDate(0, 0, -31), false},
		{time.Time{}, false}, // an older index records no write time
		{run.Add(2 * time.Hour), false},
	} {
		o := repository.BucketObject{StoredAt: c.stored}
		if got := o.Reusable(run); got != c.reuse {
			t.Errorf("stored %s, run %s: reusable %v, want %v", c.stored, run, got, c.reuse)
		}
	}
}

func BenchmarkValidateManifestReferences(b *testing.B) {
	m := repository.Manifest{
		Kind: "bucket", DataSet: repository.DataSet{Cluster: "lab", Namespace: "app", Name: "blobs"},
		Run: "20261125t040000z", Recipients: []string{"age1x"},
		Payload: repository.Payload{Parts: []repository.Part{{Name: repository.PartName(0), SHA256: "x"}}},
	}
	for i := range 10_000 {
		m.References = append(m.References, fmt.Sprintf("%032x", i))
		m.ReferencePartCounts = append(m.ReferencePartCounts, 1)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := m.Validate(); err != nil {
			b.Fatal(err)
		}
	}
}
