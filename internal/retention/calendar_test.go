package retention

import (
	"strings"
	"testing"
	"time"
)

var every = true

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestRollingAndCalendarRetentionUseDifferentClocks(t *testing.T) {
	a := Point{ID: "sha256:" + strings.Repeat("a", 64), SealedAt: utc("2024-03-01T00:00:00Z"), SourceCuts: []time.Time{utc("2024-02-29T23:45:00Z"), utc("2024-02-29T23:30:00Z")}}
	b := Point{ID: "sha256:" + strings.Repeat("b", 64), SealedAt: a.SealedAt, SourceCuts: []time.Time{utc("2024-02-29T23:40:00Z")}}
	late := Point{ID: "sha256:" + strings.Repeat("c", 64), SealedAt: utc("2024-04-01T00:00:00Z"), SourceCuts: b.SourceCuts}
	strategy := Strategy{Engine: "calendar/v1", Timezone: "UTC", Windows: []Window{
		{Select: Selector{Every: &every}, KeepFor: "30d", Copies: []string{"primary", "offsite"}},
		{Select: Selector{First: "calendarMonth"}, KeepFor: "3y", Copies: []string{"offsite"}},
	}}
	deadline := utc("2026-02-01T00:00:00Z")
	a.DisposeBy = &deadline
	out, err := Evaluate(strategy, []Point{late, b, a}, utc("2024-03-31T23:59:59Z"))
	if err != nil || len(out) != 4 {
		t.Fatalf("%+v %v", out, err)
	}
	// Tie at seal time goes to a. Its older source member anchors every copy, including the long window.
	if out[0].PointID != a.ID || out[0].Copy != "offsite" || !out[0].RecoverThrough.Equal(utc("2027-03-01T23:30:00Z")) || !out[0].CeilingConflict {
		t.Fatalf("oldest cut or longest applicable window lost: %+v", out[0])
	}
	if out[1].CeilingConflict || !out[1].RecoverThrough.Equal(utc("2024-03-30T23:30:00Z")) {
		t.Fatalf("rolling copy: %+v", out[1])
	}
	if out[2].PointID != b.ID || out[2].Copy != "offsite" || !out[2].RecoverThrough.Equal(utc("2024-03-30T23:40:00Z")) {
		t.Fatalf("calendar winner: %+v", out[2])
	}
}

func TestCalendarRejectsUnknownOrAmbiguousRules(t *testing.T) {
	base := Window{Select: Selector{First: "calendarWeek"}, KeepFor: "30d", Copies: []string{"a"}}
	for _, s := range []Strategy{
		{Engine: "unknown", Timezone: "UTC", Windows: []Window{base}},
		{Engine: "calendar/v1", Windows: []Window{base}},
		{Engine: "calendar/v1", Timezone: "UTC", Windows: []Window{{Select: Selector{Every: &every, First: "calendarMonth"}, KeepFor: "1d", Copies: []string{"a"}}}},
		{Engine: "calendar/v1", Timezone: "UTC", Windows: []Window{{Select: Selector{Every: &every}, KeepFor: "1s", Copies: []string{"a"}}}},
	} {
		if _, err := Evaluate(s, nil, utc("2026-01-01T00:00:00Z")); err == nil {
			t.Errorf("accepted %+v", s)
		}
	}
}

func TestCalendarBoundariesUseUTCAndISOWeeks(t *testing.T) {
	points := []Point{}
	for i, timestamp := range []string{"2026-12-31T23:30:00Z", "2027-01-01T00:15:00Z", "2027-01-04T00:30:00+01:00", "2027-01-04T00:30:00Z"} {
		s := utc(timestamp)
		points = append(points, Point{ID: "sha256:" + strings.Repeat(string(rune('a'+i)), 64), SealedAt: s, SourceCuts: []time.Time{s.Add(-time.Hour)}})
	}
	for _, tc := range []struct {
		period string
		want   int
	}{{"calendarDay", 4}, {"calendarWeek", 2}, {"calendarMonth", 2}, {"calendarYear", 2}} {
		out, err := Evaluate(Strategy{Engine: "calendar/v1", Timezone: "UTC", Windows: []Window{{Select: Selector{First: tc.period}, KeepFor: "1y", Copies: []string{"archive"}}}}, points, utc("2027-01-05T00:00:00Z"))
		if err != nil || len(out) != tc.want {
			t.Errorf("%s = %d, %v", tc.period, len(out), err)
		}
	}
}

func TestThroughIsTheLongestWindowOfACopy(t *testing.T) {
	yes := true
	s := Strategy{Engine: "calendar/v1", Timezone: "UTC", Windows: []Window{
		{Select: Selector{Every: &yes}, KeepFor: "30d", Copies: []string{"primary", "second"}},
		{Select: Selector{First: "calendarMonth"}, KeepFor: "1y", Copies: []string{"second"}},
	}}
	anchor := time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)
	for copy, want := range map[string]time.Time{
		"primary": anchor.AddDate(0, 0, 30),
		"second":  anchor.AddDate(1, 0, 0),
		"unnamed": anchor,
	} {
		if got, err := s.Through(copy, anchor); err != nil || !got.Equal(want) {
			t.Errorf("Through(%s) = %v, %v; want %v", copy, got, err, want)
		}
	}
	if _, err := (Strategy{Engine: "other"}).Through("primary", anchor); err == nil {
		t.Error("an invalid strategy has no retention")
	}
}
