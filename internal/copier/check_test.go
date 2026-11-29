package copier_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
)

// The dry run names every copy and record copy by site, and fails on a plan it cannot follow.
func TestCheckPrintsThePlannedWorkPerSite(t *testing.T) {
	var out bytes.Buffer
	if err := copier.Check(placementtest.Read(t, spec()), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{
		"site region-a (failure domain region-a): plan pair, copy primary: class r30, bucket a-r30, locked 30 days, written by the worker",
		"site region-b (failure domain region-b): plan pair, copy remote: class r30, bucket b-r30, locked 30 days, from primary, 1 copier writes after capture",
		"site region-b (failure domain region-b): plan pair, records: class r730, bucket b-r730, locked 730 days, from a-r730",
	} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	broken := spec()
	broken.Plans["broken"] = placementtest.Plan{Copies: []placementtest.Copy{
		{Name: "primary", Site: "region-a", Class: "r30", From: []string{placement.Capture}},
		{Name: "remote", Site: "region-b", Class: "r90", From: []string{"primary"}},
	}, Records: []placementtest.Record{{Site: "region-a", Class: "r730"}}, Tiers: []string{"broken"}}
	out.Reset()
	if err := copier.Check(placementtest.Read(t, broken), &out); err == nil || !strings.Contains(out.String(), "cannot be followed: ") || !strings.Contains(out.String(), "r90") {
		t.Fatalf("%v\n%s", err, out.String())
	}
}
