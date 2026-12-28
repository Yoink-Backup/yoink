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

func storePlanPoint(t *testing.T, srv *s3test.Server, bucket, run, tier string, written time.Time, ids ...string) {
	t.Helper()
	m, err := repository.ReadManifest(referencing(t, ids...))
	if err != nil {
		t.Fatal(err)
	}
	m.Run, m.Tier = run, tier
	dir, err := m.DataSet.BackupDir(run)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	srv.Store(bucket, dir+"data/00000.age", []byte("age"), written, nil)
	srv.Store(bucket, dir+"manifest.json", data, written.Add(time.Minute), nil)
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
	r.Locations = locations(t, srv, spec)
	r.CopyBudget = 2 * time.Hour
	written := time.Date(2026, 11, 24, 4, 10, 0, 0, time.UTC)
	r.Now = func() time.Time { return written.Add(time.Hour) }
	// the newest point is at region-a and region-b (one domain); region-c holds only the one before
	storePlanPoint(t, srv, "a-r30", "20261124t040000z", "T2", written)
	storePlanPoint(t, srv, "b-r30", "20261124t040000z", "T2", written)
	storePlanPoint(t, srv, "c-r30", "20261123t040000z", "T2", written)
	r.Poll(context.Background())
	out := series(reg)
	if got := r.Findings().CopyBudgetSeconds; got != 7200 {
		t.Errorf("the findings say a copy budget of %d s", got)
	}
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
	storePlanPoint(t, srv, "c-r30", "20261124t040000z", "T2", written)
	r.Poll(context.Background())
	if out := series(reg); !strings.Contains(out, `yoink_point_domains{`+ds+`} 2`) {
		t.Errorf("after the copy to region-c:\n%s", out)
	}
}

func TestPlanAndProjectionFollowTheNewestPointAcrossRepositories(t *testing.T) {
	srv, r, reg := setup(t)
	spec := placementtest.Pair()
	spec.Sites["region-a"]["old"] = placementtest.Store{Bucket: "a-old", Days: 30}
	spec.Plans["retired"] = placementtest.Plan{
		Copies:  []placementtest.Copy{{Name: "primary", Site: "region-a", Class: "old", From: []string{placement.Capture}}},
		Records: []placementtest.Record{{Site: "region-a", Class: "r730"}}, Tiers: []string{"old"},
	}
	srv.AddBucket("a-old", "region-a", 30, map[string][]string{"reader": {s3test.Get, s3test.List}})
	r.Placement, r.Locations = placementtest.Read(t, spec), locations(t, srv, spec)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	id := repository.NewObjectID()
	srv.Store("a-r60", "steel/web-app/web-app-postgresql/objects/"+id+"/00000.age", []byte("bytes"), now.Add(-time.Hour), nil)
	storePlanPoint(t, srv, "a-old", "20261123t040000z", "old", now, id)
	storePlanPoint(t, srv, "a-r30", "20261124t040000z", "T2", now)
	r.Poll(t.Context())
	out := series(reg)
	for _, want := range []string{
		`yoink_copy_planned{dataset="web-app/web-app-postgresql",location="region-b"} 1`,
		`yoink_projected_stored_bytes{dataset="web-app/web-app-postgresql",location="region-a",repository="a-r60"} 5`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing series %s", want)
		}
	}
	// A newer point without a tier uses the default even when another site has an older named tier.
	srv.Store("b-r60", "steel/web-app/web-app-postgresql/objects/"+id+"/00000.age", []byte("bytes"), now.Add(-time.Hour), nil)
	storePlanPoint(t, srv, "b-r30", "20261123t040000z", "old", now, id)
	storePlanPoint(t, srv, "a-r30", "20261125t040000z", "", now)
	r.Poll(t.Context())
	if !strings.Contains(series(reg), `yoink_copy_planned{dataset="web-app/web-app-postgresql",location="region-b"} 1`) {
		t.Fatal("an older tier displaced the default plan for the newest point")
	}
}

// The copier writes a point into no copy once it is past the days a store of its plan locks for, and a lifecycle rule
// may have removed it from one store before another: of such a newest point the reader serves no count of domains,
// which an alert would read as a copy the copier failed to write.
func TestANewestPointPastItsRetentionIsNoShortfallOfCopies(t *testing.T) {
	srv, r, reg := setup(t)
	r.Placement, r.Locations = placementtest.Read(t, placementtest.Pair()), locations(t, srv, placementtest.Pair())
	taken := time.Date(2026, 11, 24, 4, 0, 0, 0, time.UTC)
	storePlanPoint(t, srv, "a-r30", "20261124t040000z", "T2", taken)
	ds := `dataset="web-app/web-app-postgresql"`
	for age, served := range map[time.Duration]bool{30*24*time.Hour - time.Second: true, 30 * 24 * time.Hour: false} {
		r.Now = func() time.Time { return taken.Add(age) }
		r.Poll(t.Context())
		out := series(reg)
		for _, name := range []string{"yoink_point_domains{", "yoink_required_domains{"} {
			if got := strings.Contains(out, name+ds); got != served {
				t.Errorf("at %s: %s served %v:\n%s", age, name, got, out)
			}
		}
		if !strings.Contains(out, `yoink_copy_planned{`+ds+`,location="region-b"} 1`) {
			t.Errorf("at %s: no planned copy", age)
		}
	}
}
