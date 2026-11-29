// Package retention evaluates the administrator's declarative retention windows against a fixed journal of sealed points.
package retention

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// Strategy is the spec of the cluster-scoped RetentionStrategy.
type Strategy struct {
	Engine   string   `json:"engine"`
	Timezone string   `json:"timezone,omitempty"`
	Windows  []Window `json:"windows"`
}

// Window assigns a minimum recovery period to one or more named plan copies.
type Window struct {
	Select  Selector `json:"select"`
	KeepFor string   `json:"keepFor"`
	Copies  []string `json:"copies"`
}

// Selector chooses all sealed points or the first seal of each UTC calendar period.
type Selector struct {
	Every *bool  `json:"everySealedPoint,omitempty"`
	First string `json:"firstSealedIn,omitempty"`
}

// Point names an immutable point, its sealing instant and all member consistency cuts.
type Point struct {
	ID         string      `json:"id"`
	SealedAt   time.Time   `json:"sealedAt"`
	SourceCuts []time.Time `json:"sourceCuts"`
	DisposeBy  *time.Time  `json:"disposeBy,omitempty"`
}

// WindowDecision describes one point and logical copy. It confers no permission to store or delete anything.
type WindowDecision struct {
	PointID          string     `json:"pointID"`
	Copy             string     `json:"copy"`
	Anchor           time.Time  `json:"anchor"`
	RecoverThrough   time.Time  `json:"recoverThrough"`
	DisposeBy        *time.Time `json:"disposeBy,omitempty"`
	CeilingConflict  bool       `json:"ceilingConflict"`
	MissedBeforeSeal bool       `json:"missedBeforeSeal"`
}

var keepPeriod = regexp.MustCompile(`^([1-9][0-9]{0,5})([hdy])$`)
var pointID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

type rule struct {
	Window
	n        int
	unit     string
	previous string
}

func (s Strategy) rules() ([]rule, error) {
	if s.Engine != "calendar/v1" || (s.Timezone != "" && s.Timezone != "UTC") || len(s.Windows) == 0 || len(s.Windows) > 64 {
		return nil, errors.New("invalid retention engine, timezone or windows")
	}
	rules := make([]rule, 0, len(s.Windows))
	for _, w := range s.Windows {
		period := keepPeriod.FindStringSubmatch(w.KeepFor)
		if len(period) != 3 || len(w.Copies) == 0 || len(w.Copies) > 16 {
			return nil, errors.New("invalid retention duration or copy count")
		}
		for i, c := range w.Copies {
			if c == "" || len(c) > 63 || slices.Contains(w.Copies[:i], c) {
				return nil, errors.New("empty or repeated retention copy")
			}
		}
		if w.Select.Every != nil {
			if !*w.Select.Every || w.Select.First != "" {
				return nil, errors.New("everySealedPoint requires true and no other selector")
			}
		} else if s.Timezone != "UTC" || !slices.Contains([]string{"calendarDay", "calendarWeek", "calendarMonth", "calendarYear"}, w.Select.First) {
			return nil, errors.New("invalid calendar selector or missing UTC timezone")
		}
		n, _ := strconv.Atoi(period[1])
		rules = append(rules, rule{Window: w, n: n, unit: period[2]})
	}
	return rules, nil
}

func (r *rule) selects(seal time.Time) bool {
	if r.Select.Every != nil {
		return true
	}
	t := seal.UTC()
	var key string
	switch r.Select.First {
	case "calendarDay":
		key = t.Format("2006-01-02")
	case "calendarWeek":
		y, w := t.ISOWeek()
		key = fmt.Sprintf("%04d-W%02d", y, w)
	case "calendarMonth":
		key = t.Format("2006-01")
	case "calendarYear":
		key = t.Format("2006")
	}
	first := r.previous != key
	r.previous = key
	return first
}

func (r rule) through(anchor time.Time) time.Time {
	switch r.unit {
	case "h":
		return anchor.Add(time.Duration(r.n) * time.Hour)
	case "d":
		return anchor.AddDate(0, 0, r.n)
	default:
		return anchor.AddDate(r.n, 0, 0)
	}
}

// Evaluate selects UTC calendar winners by sealing time with a digest tiebreaker.
// All copies inherit the earliest included consistency cut and the applicable disposal ceiling.
func Evaluate(s Strategy, points []Point, cutoff time.Time) ([]WindowDecision, error) {
	rules, err := s.rules()
	if err != nil {
		return nil, err
	}
	if cutoff.IsZero() || len(points) > 50000 {
		return nil, errors.New("invalid cutoff or point count")
	}
	points = slices.Clone(points)
	slices.SortFunc(points, func(a, b Point) int { return cmp.Or(a.SealedAt.Compare(b.SealedAt), cmp.Compare(a.ID, b.ID)) })
	out := []WindowDecision{}
	ids := map[string]bool{}
	for _, p := range points {
		if !pointID.MatchString(p.ID) || ids[p.ID] || p.SealedAt.IsZero() || len(p.SourceCuts) == 0 || len(p.SourceCuts) > 256 || (p.DisposeBy != nil && p.DisposeBy.IsZero()) {
			return nil, errors.New("invalid or duplicate sealed point")
		}
		ids[p.ID] = true
		anchor := p.SourceCuts[0].UTC()
		for _, cut := range p.SourceCuts {
			if cut.IsZero() || cut.After(p.SealedAt) {
				return nil, errors.New("missing consistency cut or cut after sealing")
			}
			if cut.Before(anchor) {
				anchor = cut.UTC()
			}
		}
		if p.SealedAt.After(cutoff) {
			continue
		}
		windows := map[string]time.Time{}
		for i := range rules {
			r := &rules[i]
			if !r.selects(p.SealedAt) {
				continue
			}
			until := r.through(anchor)
			if until.Year() > 9999 || !until.After(anchor) {
				return nil, errors.New("retention exceeds the supported timestamp range")
			}
			for _, c := range r.Copies {
				if until.After(windows[c]) {
					windows[c] = until
				}
			}
		}
		copies := make([]string, 0, len(windows))
		for c := range windows {
			copies = append(copies, c)
		}
		slices.Sort(copies)
		if len(out)+len(copies) > 200000 {
			return nil, errors.New("retention result exceeds 200000 point placements")
		}
		for _, c := range copies {
			d := WindowDecision{PointID: p.ID, Copy: c, Anchor: anchor, RecoverThrough: windows[c], DisposeBy: p.DisposeBy, MissedBeforeSeal: !p.SealedAt.Before(windows[c])}
			d.CeilingConflict = p.DisposeBy != nil && d.RecoverThrough.After(*p.DisposeBy)
			out = append(out, d)
		}
	}
	return out, nil
}

// Through is how long the strategy keeps a point of the named plan copy whose earliest consistency cut is anchor: the
// latest end of the windows that name the copy, or anchor itself when none does. A store must lock the copy at least
// that long, or its lifecycle deletes the copy while a window still promises it.
func (s Strategy) Through(copy string, anchor time.Time) (time.Time, error) {
	rules, err := s.rules()
	if err != nil {
		return time.Time{}, err
	}
	until := anchor
	for _, r := range rules {
		if slices.Contains(r.Copies, copy) {
			if t := r.through(anchor); t.After(until) {
				until = t
			}
		}
	}
	return until, nil
}
