package reader_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// threeSites is a placement whose tier t2 keeps primary at region-a, second at region-b from primary and third at
// region-c from second, regions a and b in one failure domain.
func threeSites() placementtest.Spec {
	s := placementtest.Pair()
	s.Sites["region-c"] = map[string]placementtest.Store{"r30": {Bucket: "c-r30", Days: 30}, "r60": {Bucket: "c-r60", Days: 60}}
	s.Domains = map[string]string{"region-a": "domain-1", "region-b": "domain-1", "region-c": "domain-2"}
	s.Plans = map[string]placementtest.Plan{"chain": {
		Copies: []placementtest.Copy{
			{Name: "primary", Site: "region-a", Class: "r30", From: []string{placement.Capture}},
			{Name: "second", Site: "region-b", Class: "r30", From: []string{"primary"}},
			{Name: "third", Site: "region-c", Class: "r30", From: []string{"second"}},
		},
		Records: []placementtest.Record{{Site: "region-a", Class: "r730"}},
		Tiers:   []string{"t2"},
	}}
	return s
}

// For every data set the reader serves where the plan of its tier keeps copies, how late a copy may arrive at each,
// and how many failure domains hold its newest point against how many the plan requires.
func TestTheReaderServesEachDataSetsPlannedSitesAndDomains(t *testing.T) {
	srv, r, reg := setup(t)
	for _, b := range []string{"c-r30", "c-r60"} {
		srv.AddBucket(b, "region-c", map[string]int{"c-r30": 30, "c-r60": 60}[b], map[string][]string{"reader": {s3test.Get, s3test.List}})
	}
	spec := threeSites()
	r.Placement = placementtest.Read(t, spec)
	r.Locations = locations(t, srv, platform, spec)
	r.CopyBudget = 2 * time.Hour
	written := time.Date(2026, 11, 24, 4, 10, 0, 0, time.UTC)
	older := "steel/web-app/web-app-postgresql/backups/2026/11/23/20261123t040000z/"
	store := func(bucket, dir, run string) {
		var m repository.Manifest
		_ = json.Unmarshal(manifest(t), &m)
		m.Run = run
		data, _ := json.Marshal(m)
		srv.Store(bucket, dir+"data/00000.age", []byte("age"), written, nil)
		srv.Store(bucket, dir+"manifest.json", data, written.Add(time.Minute), nil)
	}
	// the newest point is at region-a and region-b (one domain); region-c holds only the one before
	store("a-r30", dir, "20261124t040000z")
	store("b-r30", dir, "20261124t040000z")
	store("c-r30", older, "20261123t040000z")
	r.Poll(context.Background())
	out := series(reg)
	ds := `dataset="web-app/web-app-postgresql"`
	for _, want := range []string{
		`yoink_copy_planned{` + ds + `,location="region-a"} 1`,
		`yoink_copy_planned{` + ds + `,location="region-c"} 1`,
		`yoink_copy_delay_budget_seconds{` + ds + `,location="region-a"} 0`,
		`yoink_copy_delay_budget_seconds{` + ds + `,location="region-b"} 7200`,
		`yoink_copy_delay_budget_seconds{` + ds + `,location="region-c"} 14400`,
		`yoink_point_domains{` + ds + `} 1`,
		`yoink_required_domains{` + ds + `} 1`,
		`yoink_reader_up{location="region-c"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in\n%s", want, out)
		}
	}
	// the newest point reaches region-c: two domains
	store("c-r30", dir, "20261124t040000z")
	r.Poll(context.Background())
	if out := series(reg); !strings.Contains(out, `yoink_point_domains{`+ds+`} 2`) {
		t.Errorf("after the copy to region-c:\n%s", out)
	}
}
