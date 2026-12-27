// Package drill selects immutable recovery points from expected online coverage at a fixed cutoff.
package drill

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Copy is a site's expected placement window, including the point's recovery dependencies.
type Copy struct {
	Site  string    `json:"site"`
	Class string    `json:"class"`
	From  time.Time `json:"from"`
	Until time.Time `json:"until"`
}

// Point identifies a sealed source recovery point in an authenticated placement history.
type Point struct {
	ID         string    `json:"id"`
	SourceTime time.Time `json:"sourceTime"`
	Copies     []Copy    `json:"copies"`
}

// Target identifies one independent read. StartBefore reserves the entire restore budget.
type Target struct {
	PointID     string    `json:"pointID"`
	Site        string    `json:"site"`
	Selectors   []string  `json:"selectors"`
	StartBefore time.Time `json:"startBefore"`
	Missed      bool      `json:"windowMissed"`
}

// Gap records an interval that expected online source times cannot cover within the allowed capture gap.
type Gap struct {
	From  time.Time `json:"from"`
	Until time.Time `json:"until"`
}

// Plan describes what to test. It carries no evidence that any copy exists or passed a restore.
type Plan struct {
	Targets []Target `json:"targets"`
	Gaps    []Gap    `json:"coverageGaps"`
}

// Select orders expected points independently of all observed stores. An untestable endpoint stays selected.
func Select(points []Point, start, cutoff time.Time, maxGap, budget time.Duration, selectors []string) (Plan, error) {
	plan := Plan{Targets: []Target{}, Gaps: []Gap{}}
	if start.IsZero() || !start.Before(cutoff) || maxGap <= 0 || budget <= 0 || len(selectors) == 0 {
		return plan, errors.New("invalid restore test window, capture gap, budget or selectors")
	}
	for i, s := range selectors {
		if (s != "oldest" && s != "latest") || slices.Contains(selectors[:i], s) {
			return plan, fmt.Errorf("invalid or repeated selector %q", s)
		}
	}
	var eligible []Point
	seen := map[string]bool{}
	for _, point := range points {
		if err := validatePoint(point, cutoff, seen); err != nil {
			return plan, err
		}
		online := []Copy{}
		for _, copy := range point.Copies {
			if copy.Class == "online" && !cutoff.Before(copy.From) && cutoff.Before(copy.Until) {
				online = append(online, copy)
			}
		}
		if len(online) > 0 {
			slices.SortFunc(online, func(a, b Copy) int { return cmp.Compare(a.Site, b.Site) })
			point.Copies = online
			eligible = append(eligible, point)
		}
	}
	slices.SortFunc(eligible, func(a, b Point) int { return cmp.Or(a.SourceTime.Compare(b.SourceTime), cmp.Compare(a.ID, b.ID)) })
	if len(eligible) == 0 {
		plan.Gaps = append(plan.Gaps, Gap{start, cutoff})
		return plan, nil
	}
	previous := start
	for _, p := range eligible {
		if !p.SourceTime.After(start) {
			previous = p.SourceTime
			continue
		}
		if p.SourceTime.Sub(previous) > maxGap {
			plan.Gaps = append(plan.Gaps, Gap{maxTime(previous, start), p.SourceTime})
		}
		previous = p.SourceTime
	}
	if cutoff.Sub(previous) > maxGap {
		plan.Gaps = append(plan.Gaps, Gap{maxTime(previous, start), cutoff})
	}
	for i, selector := range selectors {
		point := eligible[0]
		if selector == "latest" {
			point = eligible[len(eligible)-1]
		}
		if len(eligible) == 1 && i > 0 {
			for j := range plan.Targets {
				plan.Targets[j].Selectors = append(plan.Targets[j].Selectors, selector)
			}
			continue
		}
		for _, cp := range point.Copies {
			deadline := cp.Until.Add(-budget)
			plan.Targets = append(plan.Targets, Target{point.ID, cp.Site, []string{selector}, deadline, !cutoff.Before(deadline)})
		}
	}
	return plan, nil
}

// TestMargin is how much longer than now a point must surely be kept for a restore test to pick it: the test must end
// before the storage may remove the point.
const TestMargin = 24 * time.Hour

// Shuffle orders items by chance, the same way for the same seed: by the SHA-256 of the seed and each item's key. So
// the first of them is a random choice that is made again alike, which adding items it does not precede, or removing
// other items, does not change.
func Shuffle[T any](items []T, seed string, key func(T) string) []T {
	rank := func(item T) string {
		sum := sha256.Sum256([]byte(seed + "\x00" + key(item)))
		return string(sum[:])
	}
	out := slices.Clone(items)
	slices.SortFunc(out, func(a, b T) int { return cmp.Compare(rank(a), rank(b)) })
	return out
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// ValidateHistory checks every signed point and placement, including cold and expired copies.
func ValidateHistory(points []Point, cutoff time.Time) error {
	seen := map[string]bool{}
	for _, point := range points {
		if err := validatePoint(point, cutoff, seen); err != nil {
			return err
		}
	}
	return nil
}

func validatePoint(point Point, cutoff time.Time, seen map[string]bool) error {
	if point.ID == "" || seen[point.ID] || point.SourceTime.IsZero() || point.SourceTime.After(cutoff) || len(point.Copies) == 0 {
		return errors.New("invalid or duplicate point in cutoff history")
	}
	seen[point.ID] = true

	sites := map[string]bool{}
	for _, copy := range point.Copies {
		if copy.Site == "" || sites[copy.Site] || (copy.Class != "online" && copy.Class != "cold") || copy.From.IsZero() || !copy.From.Before(copy.Until) {
			return errors.New("invalid or duplicate expected site placement")
		}
		sites[copy.Site] = true
	}
	return nil
}
