package copier_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
)

// The dry run names every copy, record copy and source by site, and fails on a plan or source it cannot follow.
func TestCheckPrintsThePlannedWorkPerSite(t *testing.T) {
	p := config.Platform{Cluster: "lab", CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60",
		ArchiveBuckets: []config.ArchiveBucket{archive}}
	var out bytes.Buffer
	if err := copier.Check(p, placementtest.Read(t, spec("archive")), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{
		"site region-a (failure domain region-a): plan pair, copy primary: class r30, bucket a-r30, locked 30 days, written by the worker",
		"site region-b (failure domain region-b): plan pair, copy remote: class r30, bucket b-r30, locked 30 days, from primary, 1 copier writes after capture",
		"site region-b (failure domain region-b): plan pair, records: class r730, bucket b-r730, locked 730 days, from a-r730",
		"site region-a (failure domain region-a): plan logs-archive, copy bucket: class logs-archive, bucket archive, locked 397 days, the bucket of logs/archive, read with the key of site region-a",
		"site region-b (failure domain region-b): plan logs-archive, copy remote: class r397, bucket b-r397, locked 397 days, the points of logs/archive, made from its bucket",
	} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	p.ArchiveBuckets[0].Tier = "gone"
	out.Reset()
	if err := copier.Check(p, placementtest.Read(t, spec("archive")), &out); err == nil || !strings.Contains(out.String(), "cannot be followed: logs/archive: no tier gone") {
		t.Fatalf("%v\n%s", err, out.String())
	}
}
