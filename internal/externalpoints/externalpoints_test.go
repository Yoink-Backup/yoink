package externalpoints_test

import (
	"bytes"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

// mapping is a procedure's externalPoints: the points lie in one file as an array, the makers' schedules in another
// under a key.
var mapping = externalpoints.Mapping{
	Points: externalpoints.PointsMapping{From: "snapshots.json", ID: "id", Resource: "instance_id", CreatedAt: "created_at", ExpiresAt: "expires_at",
		SizeBytes: "size", Location: "region", Ready: &externalpoints.Match{Path: "status", Equals: "ready"}},
	Schedule: &externalpoints.ScheduleMapping{From: "instances.json", Items: "instances", Resource: "id", EveryHours: "backup_schedule.frequency",
		RetentionDays: "backup_schedule.retention", Disabled: "backup_schedule.disabled"},
}

const snapshots = `[
 {"id": "s1", "instance_id": "db-1", "created_at": "2026-12-01T10:00:00Z", "expires_at": "2026-12-15T10:00:00Z", "size": 1000, "region": "region-a", "status": "ready"},
 {"id": "s2", "instance_id": "db-1", "created_at": "2026-12-01T11:00:00.5Z", "expires_at": "2026-12-15T11:00:00Z", "size": 2000, "region": "region-a", "status": "ready"},
 {"id": "s3", "instance_id": "db-1", "created_at": "2026-12-01T12:00:00Z", "size": 5, "region": "region-a", "status": "creating"},
 {"id": "s4", "instance_id": "db-2", "created_at": "2026-11-30T12:00:00Z", "size": 7, "region": "region-b", "status": "ready"}
]`

const instances = `{"instances": [
 {"id": "db-1", "backup_schedule": {"frequency": 1, "retention": 14, "disabled": false}},
 {"id": "db-2", "backup_schedule": {"frequency": 24, "retention": 7, "disabled": true}}
]}`

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

func listing(t *testing.T) externalpoints.Listing {
	t.Helper()
	l, err := externalpoints.Map(mapping, map[string][]byte{"snapshots.json": []byte(snapshots), "instances.json": []byte(instances)})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// The tool's own JSON becomes points by the field paths the procedure declares, with no script between.
func TestAListingsFieldsBecomePointsAndSchedules(t *testing.T) {
	l := listing(t)
	if len(l.Points) != 4 || len(l.Schedules) != 2 {
		t.Fatalf("%+v", l)
	}
	want := externalpoints.Point{ID: "s2", Resource: "db-1", Created: at("2026-12-01T11:00:00.5Z"), Expires: at("2026-12-15T11:00:00Z"), SizeBytes: 2000, Location: "region-a", Ready: true}
	if !reflect.DeepEqual(l.Points[1], want) {
		t.Fatalf("%+v, want %+v", l.Points[1], want)
	}
	if l.Points[2].Ready || !l.Points[2].Expires.IsZero() {
		t.Fatalf("a point that is not ready and names no expiry: %+v", l.Points[2])
	}
	if s := l.Schedules[1]; s != (externalpoints.Schedule{Resource: "db-2", Every: 24 * time.Hour, Retention: 7 * 24 * time.Hour, Disabled: true}) {
		t.Fatalf("%+v", s)
	}
}

// A resource's summary counts its ready points alone: one still being made is no point to restore yet.
func TestAResourcesSummaryCountsItsReadyPoints(t *testing.T) {
	l := listing(t)
	l.Schedules = append(l.Schedules, externalpoints.Schedule{Resource: "db-1", Disabled: true}, externalpoints.Schedule{Resource: "schedule-only", Disabled: true})
	summaries := l.Summaries([]string{"db-1", "schedule-only", "db-3", "db-1"})
	got := summaries["db-1"]
	want := externalpoints.Summary{Points: 2, Newest: at("2026-12-01T11:00:00.5Z"), NewestID: "s2", Oldest: at("2026-12-01T10:00:00Z"), StoredBytes: 3000, Location: "region-a",
		Schedule: &externalpoints.Schedule{Resource: "db-1", Every: time.Hour, Retention: 14 * 24 * time.Hour}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if s := summaries["schedule-only"]; s.Points != 0 || s.Schedule == nil || !s.Schedule.Disabled {
		t.Fatalf("schedule without ready points: %+v", s)
	}
	if _, unwanted := summaries["db-2"]; unwanted {
		t.Fatal("summarized an unenrolled resource")
	}
	if got := summaries["db-3"]; !reflect.DeepEqual(got, externalpoints.Summary{}) {
		t.Fatalf("a resource without points: %+v", got)
	}
}

func TestAResourcesStoredSizeCannotOverflow(t *testing.T) {
	l := listing(t)
	l.Points[0].SizeBytes = math.MaxInt64
	if got := l.Summaries([]string{"db-1"})["db-1"].StoredBytes; got != math.MaxInt64 {
		t.Fatalf("stored bytes = %d, want %d", got, int64(math.MaxInt64))
	}
}

func TestProviderByteCountsKeepTheirIntegerPrecision(t *testing.T) {
	for text, want := range map[string]int64{
		"9007199254740993":     9007199254740993,
		"9223372036854775807":  math.MaxInt64,
		"9.007199254740993e15": 9007199254740993,
		"49.99999999999999999": 49,
		"1e-1000000000":        0,
	} {
		raw := strings.Replace(snapshots, `"size": 1000`, `"size": `+text, 1)
		l, err := externalpoints.Map(mapping, map[string][]byte{"snapshots.json": []byte(raw), "instances.json": []byte(instances)})
		if err != nil {
			t.Errorf("%s bytes: %v", text, err)
		} else if got := l.Points[0].SizeBytes; got != want {
			t.Errorf("%s bytes: got %d, want %d", text, got, want)
		}
	}
}

func TestScheduleNumbersAreScaledBeforeCheckingTheirRange(t *testing.T) {
	for _, tc := range []struct {
		hours, days      string
		every, retention time.Duration
		badField         string
	}{
		{"1.5", "2.5e-1", 90 * time.Minute, 6 * time.Hour, ""},
		{"1", "365000", 0, 0, "backup_schedule.retention"},
		{"3000000", "1", 0, 0, "backup_schedule.frequency"},
	} {
		file := strings.NewReplacer(`"frequency": 1,`, `"frequency": `+tc.hours+",", `"retention": 14,`, `"retention": `+tc.days+",").Replace(instances)
		l, err := externalpoints.Map(mapping, map[string][]byte{"snapshots.json": []byte(snapshots), "instances.json": []byte(file)})
		if tc.badField != "" {
			if err == nil || !strings.Contains(err.Error(), "schedule 1: "+tc.badField) {
				t.Errorf("%s hours, %s days: got %v, want error for %s", tc.hours, tc.days, err, tc.badField)
			}
		} else if err != nil || l.Schedules[0].Every != tc.every || l.Schedules[0].Retention != tc.retention {
			t.Errorf("%s hours, %s days: got %+v, %v", tc.hours, tc.days, l.Schedules, err)
		}
	}
}

// A listing the mapping cannot read is a failed listing, never an empty one: it names what is missing and no value.
func TestAListingThatDoesNotFitItsMappingFails(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string]string
		want  string
	}{
		"a missing file":           {map[string]string{"instances.json": instances}, "snapshots.json"},
		"no JSON":                  {map[string]string{"snapshots.json": "Error: forbidden", "instances.json": instances}, "snapshots.json"},
		"no array":                 {map[string]string{"snapshots.json": `{"snapshots": []}`, "instances.json": instances}, "no list"},
		"a point without an id":    {map[string]string{"snapshots.json": `[{"instance_id": "db-1", "created_at": "2026-12-01T10:00:00Z", "status": "ready"}]`, "instances.json": instances}, "point 1: id"},
		"a time that is none":      {map[string]string{"snapshots.json": `[{"id": "s1", "instance_id": "db-1", "created_at": "yesterday", "status": "ready"}]`, "instances.json": instances}, "point 1: created_at"},
		"a size beyond int64":      {map[string]string{"snapshots.json": strings.Replace(snapshots, `"size": 1000`, `"size": 9223372036854775808`, 1), "instances.json": instances}, "point 1: size"},
		"a size that is no number": {map[string]string{"snapshots.json": `[{"id": "s1", "instance_id": "db-1", "created_at": "2026-12-01T10:00:00Z", "size": "big"}]`, "instances.json": instances}, "point 1: size"},
		"the same point twice": {map[string]string{"snapshots.json": `[{"id": "s1", "instance_id": "db-1", "created_at": "2026-12-01T10:00:00Z"},
			{"id": "s1", "instance_id": "db-1", "created_at": "2026-12-01T10:00:00Z"}]`, "instances.json": instances}, "point 2: id"},
		"a schedule without hours": {map[string]string{"snapshots.json": "[]", "instances.json": `{"instances": [{"id": "db-1", "backup_schedule": {"frequency": "often"}}]}`}, "schedule 1: backup_schedule.frequency"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string][]byte{}
			for k, v := range c.files {
				files[k] = []byte(v)
			}
			_, err := externalpoints.Map(mapping, files)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want an error with %q, got %v", c.want, err)
			}
			if err != nil && (strings.Contains(err.Error(), "yesterday") || strings.Contains(err.Error(), "forbidden")) {
				t.Fatalf("the error repeats the tool's output: %v", err)
			}
		})
	}
}

// An empty list is an empty listing, and a mapping without a schedule reads none.
func TestAnEmptyListIsNoFailure(t *testing.T) {
	m := mapping
	m.Schedule = nil
	l, err := externalpoints.Map(m, map[string][]byte{"snapshots.json": []byte("[]")})
	if err != nil || len(l.Points) != 0 || len(l.Schedules) != 0 {
		t.Fatalf("%+v, %v", l, err)
	}
	m.Points.Ready = nil
	l, err = externalpoints.Map(m, map[string][]byte{"snapshots.json": []byte(snapshots)})
	if err != nil || !l.Points[2].Ready {
		t.Fatalf("without a ready rule every point is ready: %+v, %v", l.Points, err)
	}
}

// A point that left the listing before the time its maker said it expires was removed early: the sign of a deletion by
// hand. One that expired, or that named no expiry, left as expected or tells nothing.
func TestAPointThatLeftBeforeItsExpiryWasRemovedEarly(t *testing.T) {
	before := listing(t).Points
	now := []externalpoints.Point{before[1]}
	got := externalpoints.RemovedEarly(before, now, at("2026-12-15T10:30:00Z"))
	if len(got) != 0 {
		t.Fatalf("an expired point counts as removed early: %+v", got)
	}
	got = externalpoints.RemovedEarly(before, now, at("2026-12-02T00:00:00Z"))
	if len(got) != 1 || got[0].ID != "s1" {
		t.Fatalf("%+v", got)
	}
}

// A point whose resource is empty or missing belongs to no store, such as a point whose store its maker deleted: the
// listing counts it and goes on. A point that names a resource still needs its other required fields.
func TestAPointOfNoResourceIsCountedAndSkipped(t *testing.T) {
	m := externalpoints.Mapping{Points: externalpoints.PointsMapping{From: "s.json", ID: "id", Resource: "instance", CreatedAt: "created"}}
	files := map[string][]byte{"s.json": []byte(`[
		{"id": "p1", "instance": "i1", "created": "2026-12-01T10:00:00Z"},
		{"id": "p2", "instance": "", "instance_name": "gone", "created": "2026-12-01T10:00:00Z"},
		{"id": "p3", "instance_name": "gone"},
		{"instance": ""},
		{"id": "p5", "instance": "i2", "created": "2026-12-01T11:00:00Z"}]`)}
	l, err := externalpoints.Map(m, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Points) != 2 || l.Points[0].ID != "p1" || l.Points[1].ID != "p5" || l.Unattributed != 3 {
		t.Fatalf("listing: %+v", l)
	}
	var out bytes.Buffer
	if err := externalpoints.WriteReport(l, &out); err != nil {
		t.Fatal(err)
	}
	if back, err := externalpoints.ReadReport(&out); err != nil || back.Unattributed != 3 || len(back.Points) != 2 {
		t.Fatalf("the report: %+v, %v", back, err)
	}
	for name, item := range map[string]string{
		"a resource without an id":        `[{"instance": "i1", "created": "2026-12-01T10:00:00Z"}]`,
		"a resource without its creation": `[{"id": "p1", "instance": "i1"}]`,
	} {
		if _, err := externalpoints.Map(m, map[string][]byte{"s.json": []byte(item)}); err == nil {
			t.Fatalf("%s was listed", name)
		}
	}
}
