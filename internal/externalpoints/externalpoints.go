// Package externalpoints turns the output of a procedure's list action into external points: recovery points someone
// else makes, such as the snapshots a store's provider takes. The procedure declares where each of a point's fields
// stands in the tool's own JSON (spec.externalPoints), so no script lies between the tool and the platform, and the
// package knows no tool and no provider.
package externalpoints

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Mapping is a procedure's spec.externalPoints: where the list action's files hold the points and, optionally, the
// schedules their maker follows.
type Mapping struct {
	Points   PointsMapping    `json:"points"`
	Schedule *ScheduleMapping `json:"schedule,omitempty"`
	// Copies says where the list action's files hold the copies restores made, for a maker whose listing shows them.
	Copies *CopiesMapping `json:"copies,omitempty"`
}

// CopiesMapping says where a file of the list action holds the copies that restores of external points made: From,
// Items, ID and Name as a PointsMapping's, and Public the condition that holds while a copy is reachable from outside
// its private network (without it every listed copy counts as public). Restricted says where a file maps each copy's
// ID to its access list, as a list step for each listed copy writes it (forEach.key), with Items and Address within
// that list: a public copy whose list admits only AllowedAddresses, the policy's, is restricted.
type CopiesMapping struct {
	From             string              `json:"from"`
	Items            string              `json:"items,omitempty"`
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Public           *Condition          `json:"public,omitempty"`
	Restricted       *RestrictionMapping `json:"restricted,omitempty"`
	AllowedAddresses []string            `json:"allowedAddresses,omitempty"`
	// Access is where the access action's files show one copy it read (ReadAccess).
	Access *AccessMapping `json:"access,omitempty"`
}

// ListedCopy is a copy a restore made, as its maker lists it.
type ListedCopy struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Public bool   `json:"public"`
	// Restricted is a public copy whose access list admits only the policy's allowed addresses.
	Restricted bool `json:"restricted,omitempty"`
}

// Exposed reports whether the listed copy admits addresses beyond the allowed ones: public and not restricted.
func (c ListedCopy) Exposed() bool {
	return c.Public && !c.Restricted
}

// PointsMapping says where a file of the list action holds the points. From is the file's name under /work, Items the
// path of the list within its document (the document itself when empty), and every other field the path of a point's
// field within one item: keys joined by dots.
type PointsMapping struct {
	From  string `json:"from"`
	Items string `json:"items,omitempty"`
	// ID names the point at its maker's, Resource what it is a point of: the same value the policy reads from the
	// subject.
	ID       string `json:"id"`
	Resource string `json:"resource"`
	// CreatedAt and ExpiresAt are times as RFC 3339.
	CreatedAt string `json:"createdAt"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	SizeBytes string `json:"sizeBytes,omitempty"`
	Location  string `json:"location,omitempty"`
	// Ready tells a point that can be restored from one still being made; without it every point is ready.
	Ready *Match `json:"ready,omitempty"`
	// Outputs are further values of a point, by name, which a restore step reads as $(point.outputs.<name>).
	Outputs map[string]string `json:"outputs,omitempty"`
}

// Match is a field and the value it must have.
type Match struct {
	Path   string `json:"path"`
	Equals string `json:"equals"`
}

// ScheduleMapping says where a file of the list action holds the schedule each resource's points are made on.
type ScheduleMapping struct {
	From          string `json:"from"`
	Items         string `json:"items,omitempty"`
	Resource      string `json:"resource"`
	EveryHours    string `json:"everyHours,omitempty"`
	RetentionDays string `json:"retentionDays,omitempty"`
	Disabled      string `json:"disabled,omitempty"`
}

// Point is one external point as its maker lists it.
type Point struct {
	ID        string    `json:"id"`
	Resource  string    `json:"resource"`
	Created   time.Time `json:"created"`
	Expires   time.Time `json:"expires,omitzero"`
	SizeBytes int64     `json:"sizeBytes,omitempty"`
	Location  string    `json:"location,omitempty"`
	Ready     bool      `json:"ready"`
	// Outputs are the further values the procedure maps of the point, for its restore steps.
	Outputs map[string]string `json:"outputs,omitempty"`
}

// Schedule is the schedule a resource's points are made on, as their maker reports it.
type Schedule struct {
	Resource  string        `json:"resource"`
	Every     time.Duration `json:"every,omitempty"`
	Retention time.Duration `json:"retention,omitempty"`
	Disabled  bool          `json:"disabled,omitempty"`
}

// Listing is one list action's points and schedules, in the tool's order.
type Listing struct {
	Points    []Point    `json:"points"`
	Schedules []Schedule `json:"schedules,omitempty"`
	// Copies are the listed items that carry the platform's own name of a copy (CopyPrefix), and no others.
	Copies []ListedCopy `json:"copies,omitempty"`
	// Unattributed counts the listed points that name no resource, such as those whose store their maker deleted:
	// they belong to no store and are not among Points.
	Unattributed int `json:"unattributed,omitempty"`
}

// Summary is what a listing holds of one resource: its ready points, the newest and the oldest of them, what their
// maker says they store together, where they lie and the schedule they are made on.
type Summary struct {
	Points         int
	Newest, Oldest time.Time
	// NewestID is the newest ready point's ID.
	NewestID    string
	StoredBytes int64
	Location    string
	Schedule    *Schedule
}

// Map reads the points and schedules from the list action's files (by name) as the mapping says. An output that does
// not fit the mapping is an error that names the file, the item and the field, never a value: a failed listing is no
// empty one. A point whose resource is missing or empty belongs to no store: it is counted (Unattributed), not read.
func Map(m Mapping, files map[string][]byte) (Listing, error) {
	var l Listing
	items, err := itemsOf(files, m.Points.From, m.Points.Items)
	if err != nil {
		return l, err
	}
	seen := map[string]bool{}
	for i, item := range items {
		fail := func(path string, err error) error {
			return fmt.Errorf("%s: point %d: %s: %w", m.Points.From, i+1, path, err)
		}
		p := Point{Ready: true}
		if p.Resource, err = text(item, m.Points.Resource, false); err != nil {
			return l, fail(m.Points.Resource, err)
		}
		if p.Resource == "" {
			l.Unattributed++
			continue
		}
		if p.ID, err = text(item, m.Points.ID, true); err != nil {
			return l, fail(m.Points.ID, err)
		}
		if seen[p.ID] {
			return l, fail(m.Points.ID, errors.New("the listing names the point twice"))
		}
		seen[p.ID] = true
		if p.Created, err = instant(item, m.Points.CreatedAt, true); err != nil {
			return l, fail(m.Points.CreatedAt, err)
		}
		if p.Expires, err = instant(item, m.Points.ExpiresAt, false); err != nil {
			return l, fail(m.Points.ExpiresAt, err)
		}
		p.SizeBytes, err = scaledNumber(item, m.Points.SizeBytes, 1)
		if err != nil {
			return l, fail(m.Points.SizeBytes, err)
		}
		if p.Location, err = text(item, m.Points.Location, false); err != nil {
			return l, fail(m.Points.Location, err)
		}
		if r := m.Points.Ready; r != nil {
			state, err := text(item, r.Path, false)
			if err != nil {
				return l, fail(r.Path, err)
			}
			p.Ready = state == r.Equals
		}
		for name, path := range m.Points.Outputs {
			v, err := text(item, path, false)
			if err != nil {
				return l, fail(path, err)
			}
			if v != "" {
				if p.Outputs == nil {
					p.Outputs = map[string]string{}
				}
				p.Outputs[name] = v
			}
		}
		l.Points = append(l.Points, p)
	}
	if m.Copies != nil {
		if l.Copies, err = copiesOf(*m.Copies, files); err != nil {
			return l, err
		}
	}
	if m.Schedule == nil {
		return l, nil
	}
	items, err = itemsOf(files, m.Schedule.From, m.Schedule.Items)
	if err != nil {
		return l, err
	}
	for i, item := range items {
		fail := func(path string, err error) error {
			return fmt.Errorf("%s: schedule %d: %s: %w", m.Schedule.From, i+1, path, err)
		}
		var s Schedule
		if s.Resource, err = text(item, m.Schedule.Resource, true); err != nil {
			return l, fail(m.Schedule.Resource, err)
		}
		every, err := scaledNumber(item, m.Schedule.EveryHours, int64(time.Hour))
		if err != nil {
			return l, fail(m.Schedule.EveryHours, err)
		}
		retention, err := scaledNumber(item, m.Schedule.RetentionDays, int64(24*time.Hour))
		if err != nil {
			return l, fail(m.Schedule.RetentionDays, err)
		}
		s.Every, s.Retention = time.Duration(every), time.Duration(retention)
		if m.Schedule.Disabled != "" {
			switch v, _ := field(item, m.Schedule.Disabled); b := v.(type) {
			case nil:
			case bool:
				s.Disabled = b
			default:
				return l, fail(m.Schedule.Disabled, errors.New("neither true nor false"))
			}
		}
		l.Schedules = append(l.Schedules, s)
	}
	return l, nil
}

// copiesOf reads the copies restores made from the list action's files: the items under the platform's own name of a
// copy. Whatever else the file lists, such as the live stores, is never read as a copy.
func copiesOf(m CopiesMapping, files map[string][]byte) ([]ListedCopy, error) {
	items, err := itemsOf(files, m.From, m.Items)
	if err != nil {
		return nil, err
	}
	var lists map[string]any
	if r := m.Restricted; r != nil {
		raw, ok := files[r.From]
		if !ok {
			return nil, fmt.Errorf("%s: the list action wrote no such file", r.From)
		}
		if err := json.Unmarshal(raw, &lists); err != nil || lists == nil {
			return nil, fmt.Errorf("%s: no map of each copy's ID to its access list", r.From)
		}
	}
	var out []ListedCopy
	for i, item := range items {
		name, err := text(item, m.Name, false)
		if err != nil || !strings.HasPrefix(name, CopyPrefix) {
			continue
		}
		c := ListedCopy{Name: name, Public: true}
		if c.ID, err = text(item, m.ID, true); err != nil {
			return nil, fmt.Errorf("%s: copy %d: %s: %w", m.From, i+1, m.ID, err)
		}
		if m.Public != nil {
			c.Public = m.Public.holds(item)
		}
		if r := m.Restricted; r != nil && c.Public {
			c.Restricted = withinAllowed(lists[c.ID], *r, m.AllowedAddresses)
		}
		out = append(out, c)
	}
	return out, nil
}

// Summaries counts ready points and finds the first declared schedule for each requested resource.
func (l Listing) Summaries(resources []string) map[string]Summary {
	summaries := make(map[string]Summary, len(resources))
	for _, id := range resources {
		summaries[id] = Summary{}
	}
	if len(summaries) == 0 {
		return summaries
	}
	for _, p := range l.Points {
		s, wanted := summaries[p.Resource]
		if !wanted || !p.Ready {
			continue
		}
		s.Points++
		s.StoredBytes = store.AddBytes(s.StoredBytes, p.SizeBytes)
		if s.Newest.IsZero() || p.Created.After(s.Newest) {
			s.Newest, s.NewestID, s.Location = p.Created, p.ID, p.Location
		}
		if s.Oldest.IsZero() || p.Created.Before(s.Oldest) {
			s.Oldest = p.Created
		}
		summaries[p.Resource] = s
	}
	for _, sch := range l.Schedules {
		if s, wanted := summaries[sch.Resource]; wanted && s.Schedule == nil {
			s.Schedule = &sch
			summaries[sch.Resource] = s
		}
	}
	return summaries
}

// RemovedEarly are the points of an earlier listing that a later one, read at a time, no longer holds although their
// maker said they expire after it. A point that named no expiry tells nothing and is left out.
func RemovedEarly(before, now []Point, at time.Time) []Point {
	held := map[string]bool{}
	for _, p := range now {
		held[p.ID] = true
	}
	var out []Point
	for _, p := range before {
		if !held[p.ID] && p.Expires.After(at) {
			out = append(out, p)
		}
	}
	return out
}

// itemsOf is the list of items a file holds at a path.
func itemsOf(files map[string][]byte, name, path string) ([]map[string]any, error) {
	raw, ok := files[name]
	if !ok {
		return nil, fmt.Errorf("%s: the list action wrote no such file", name)
	}
	var doc any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: no JSON document", name)
	}
	if path != "" {
		m, ok := doc.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: no object that holds %s", name, path)
		}
		doc, _ = field(m, path)
	}
	list, ok := doc.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: no list of items", name)
	}
	out := make([]map[string]any, len(list))
	for i, v := range list {
		if out[i], ok = v.(map[string]any); !ok {
			return nil, fmt.Errorf("%s: item %d is no object", name, i+1)
		}
	}
	return out, nil
}

// field is the value at a path of keys joined by dots, and whether it is there. A key that is a number names the
// item at that position of a list, counted from 0.
func field(item map[string]any, path string) (any, bool) {
	var v any = item
	for _, key := range strings.Split(path, ".") {
		switch at := v.(type) {
		case map[string]any:
			var ok bool
			if v, ok = at[key]; !ok {
				return nil, false
			}
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(at) {
				return nil, false
			}
			v = at[i]
		default:
			return nil, false
		}
	}
	return v, v != nil
}

// text is a field's string, or its number as written; "" for an optional field that is absent.
func text(item map[string]any, path string, required bool) (string, error) {
	if path == "" {
		return "", nil
	}
	switch v, _ := field(item, path); s := v.(type) {
	case string:
		if s != "" || !required {
			return s, nil
		}
	case json.Number:
		return s.String(), nil
	case bool:
		return strconv.FormatBool(s), nil
	case nil:
		if !required {
			return "", nil
		}
	default:
		return "", errors.New("no text")
	}
	return "", errors.New("the item has no value there")
}

// instant is a field's time as RFC 3339; zero for an optional field that is absent.
func instant(item map[string]any, path string, required bool) (time.Time, error) {
	s, err := text(item, path, required)
	if err != nil || s == "" {
		return time.Time{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, errors.New("no time as RFC 3339")
	}
	return t.UTC(), nil
}

// scaledNumber converts a nonnegative JSON number to whole units (bytes or nanoseconds),
// truncating any remainder. An absent optional field contributes zero.
func scaledNumber(item map[string]any, path string, unit int64) (int64, error) {
	if path == "" {
		return 0, nil
	}
	v, _ := field(item, path)
	if v == nil {
		return 0, nil
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, errors.New("no number of zero or more")
	}
	if i, err := n.Int64(); err == nil && i >= 0 && i <= math.MaxInt64/unit {
		return i * unit, nil
	}
	// Screen extreme exponents before constructing a fraction. Values near the upper
	// boundary must still be checked exactly: float64 rounds MaxInt64 up to 2^63.
	f, err := n.Float64()
	if err != nil || f < 0 || f*float64(unit) > 1<<63 {
		return 0, errors.New("number outside the supported range")
	}
	if f == 0 && !strings.HasPrefix(n.String(), "-") {
		return 0, nil
	}
	r, ok := new(big.Rat).SetString(n.String())
	if !ok || r.Sign() < 0 {
		return 0, errors.New("no number of zero or more")
	}
	scaled := new(big.Int).Mul(r.Num(), big.NewInt(unit))
	scaled.Quo(scaled, r.Denom())
	if !scaled.IsInt64() {
		return 0, errors.New("number outside the supported range")
	}
	return scaled.Int64(), nil
}
