// Tests model expected placement even when a site's retained objects have vanished.
package drill

import (
	"reflect"
	"testing"
	"time"
)

func TestSelectPinsExpectedOnlineExtremesAndTheirSites(t *testing.T) {
	at := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	copyAt := func(site, class string, end time.Time) Copy {
		return Copy{Site: site, Class: class, From: at.Add(-8 * time.Hour), Until: end}
	}
	warm := copyAt("primary", "online", at.Add(2*time.Hour))
	remote := copyAt("replica", "online", at.Add(10*time.Minute))
	cold := copyAt("archive", "cold", at.AddDate(1, 0, 0))
	point := func(id string, hours int, copies ...Copy) Point {
		return Point{ID: id, SourceTime: at.Add(time.Duration(hours) * time.Hour), Copies: copies}
	}
	points := []Point{
		point("new-b", 0, warm, remote), point("expired", -4, copyAt("primary", "online", at)),
		point("archive-only", -5, cold), point("new-a", 0, warm),
		point("oldest", -3, remote, cold, warm),
	}
	p, err := Select(points, at.Add(-4*time.Hour), at, 90*time.Minute, time.Hour, []string{"latest", "oldest"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Target{
		{PointID: "new-b", Site: "primary", Selectors: []string{"latest"}, StartBefore: warm.Until.Add(-time.Hour)},
		{PointID: "new-b", Site: "replica", Selectors: []string{"latest"}, StartBefore: remote.Until.Add(-time.Hour), Missed: true},
		{PointID: "oldest", Site: "primary", Selectors: []string{"oldest"}, StartBefore: warm.Until.Add(-time.Hour)},
		{PointID: "oldest", Site: "replica", Selectors: []string{"oldest"}, StartBefore: remote.Until.Add(-time.Hour), Missed: true},
	}
	if !reflect.DeepEqual(p.Targets, want) || len(p.Gaps) != 1 || !p.Gaps[0].From.Equal(points[4].SourceTime) || !p.Gaps[0].Until.Equal(at) {
		t.Fatalf("wrong plan: %+v", p)
	}
	p, err = Select(points[4:], at.Add(-4*time.Hour), at, 4*time.Hour, time.Hour, []string{"latest", "oldest"})
	if err != nil || len(p.Targets) != 2 || !reflect.DeepEqual(p.Targets[0].Selectors, []string{"latest", "oldest"}) {
		t.Fatalf("one point: %+v %v", p, err)
	}
}

func TestEmptyOnlineHistoryIsExplicitAndDuplicateIdentityFails(t *testing.T) {
	at := time.Now().UTC()
	start := at.Add(-24 * time.Hour)
	p, err := Select(nil, start, at, time.Hour, time.Minute, []string{"oldest"})
	if err != nil || len(p.Targets) != 0 || len(p.Gaps) != 1 || p.Gaps[0] != (Gap{start, at}) {
		t.Fatalf("empty: %+v %v", p, err)
	}
	point := Point{ID: "same", SourceTime: start, Copies: []Copy{{Site: "a", Class: "online", From: start, Until: at.Add(time.Hour)}}}
	if _, err := Select([]Point{point, point}, start, at, time.Hour, time.Minute, []string{"oldest"}); err == nil {
		t.Fatal("ambiguous duplicate ID")
	}
}
