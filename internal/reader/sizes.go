package reader

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// GrowthWindow is how far back the reader looks for a data set's recent growth, when the Reader names no window.
const GrowthWindow = 7 * 24 * time.Hour

// settle is how long after its first object a data set's writes count as its first full copy, not as growth.
const settle = 24 * time.Hour

// repositorySize is what one listing of one repository holds of one data set.
type repositorySize struct {
	stored    int64     // every object of the data set in the repository
	logical   int64     // what the newest complete point there captured; 0 for a repository without points
	projected int64     // the stored bytes once the repository's lock expires as much as is written
	oldest    time.Time // when its oldest object was written
	recent    int64     // what was written in the growth window, without the data set's first day
	later     int64     // what was written after the data set's first day
}

// measure sums a repository's listing per data set: what it holds, since when, and what was written after the data
// set's first day there, in all and within the growth window. project turns the sums into a projection.
func measure(objects []store.Object, window time.Duration, now time.Time) map[string]repositorySize {
	out := map[string]repositorySize{}
	for _, o := range objects {
		ds := dataSetOf(o.Key)
		if ds == "" {
			continue
		}
		s := out[ds]
		s.stored = store.AddBytes(s.stored, o.Size)
		if s.oldest.IsZero() || o.LastModified.Before(s.oldest) {
			s.oldest = o.LastModified
		}
		out[ds] = s
	}
	for _, o := range objects {
		ds := dataSetOf(o.Key)
		if ds == "" {
			continue
		}
		s := out[ds]
		if at := o.LastModified; !at.Before(s.oldest.Add(settle)) {
			s.later = store.AddBytes(s.later, o.Size)
			if at.After(now.Add(-window)) {
				s.recent = store.AddBytes(s.recent, o.Size)
			}
			out[ds] = s
		}
	}
	return out
}

// project is the size a data set is expected to reach in a repository at its steady state: once as much expires as
// is written.
//
// It rests on what the repositories do: every object stays for its repository's lock (days) and is disposed of after
// it. So a data set whose oldest object is that old holds what it will keep holding, and a younger one keeps growing
// at its rate of growth until its oldest objects expire: stored + rate x the days left. The rate is what was written
// in the window before now, less the data set's first day, whose writes are its first full copy and no growth.
//
// An objects repository (reuse > 0) also stores unchanged data again: a point references a stored object only while
// it was written within the reuse window, so everything the newest point references (live) is stored once more per
// reuse window and then lies there lock/reuse times. Until the first such round a young data set holds it once, so the
// projection adds the rounds still to come. After a round the recent window may hold a whole round and say nothing
// about growth, so the rate is then taken from the data set's whole life, less the rounds it has stored.
//
// It is an estimate: it does not foresee a change of the data set's own size or of its tier, takes the newest point's
// references for what every round stores, and counts a round as soon as the reuse window has passed, which a real one
// reaches a little earlier or later.
func project(s repositorySize, days int, window, reuse time.Duration, live int64, now time.Time) int64 {
	lock := time.Duration(days) * 24 * time.Hour
	age := now.Sub(s.oldest)
	left := lock - age
	if left <= 0 {
		return s.stored
	}
	written, span := float64(s.recent), min(window, age-settle)
	rounds := 0.0
	if reuse > 0 && live > 0 {
		done := float64(int(age / reuse))
		if done > 0 {
			written, span = max(0, float64(s.later)-done*float64(live)), age-settle
		}
		// at its steady state the live data lies there lock/reuse times; it lies there once, and once more per round done
		rounds = max(0, float64(lock)/float64(reuse)-1-done)
	}
	projected := float64(s.stored) + rounds*float64(live)
	if span > 0 {
		projected += written / span.Hours() * left.Hours()
	}
	if projected >= math.MaxInt64 {
		return math.MaxInt64
	}
	return max(s.stored, int64(projected))
}

// serveSizes replaces the size series with what the polls found, keyed location|data set|repository, and returns the
// same per data set and location for the findings. A repository that could not be listed keeps what it showed last,
// with the time of that listing.
func (r *Reader) serveSizes(sizes map[string]repositorySize, measured map[string]time.Time) map[string]map[string][]api.RepositorySize {
	stored, logical, projected := map[string]float64{}, map[string]float64{}, map[string]float64{}
	labels := map[string]map[string]string{}
	found := map[string]map[string][]api.RepositorySize{}
	for k, s := range sizes {
		parts := strings.Split(k, "|")
		location, ds, repository := parts[0], parts[1], parts[2]
		labels[k] = map[string]string{"dataset": ds, "location": location, "repository": repository}
		stored[k], projected[k] = float64(s.stored), float64(s.projected)
		if s.logical > 0 {
			logical[k] = float64(s.logical)
		}
		if found[ds] == nil {
			found[ds] = map[string][]api.RepositorySize{}
		}
		found[ds][location] = append(found[ds][location], api.RepositorySize{
			Repository: repository, StoredBytes: s.stored, LogicalBytes: s.logical, ProjectedBytes: s.projected,
			Measured: measured[location+"|"+repository].UTC(),
		})
	}
	for _, locations := range found {
		for _, list := range locations {
			slices.SortFunc(list, func(a, b api.RepositorySize) int { return cmp.Compare(a.Repository, b.Repository) })
		}
	}
	if r.stored != nil {
		r.stored.Replace(stored, labels)
		r.logical.Replace(logical, labels)
		r.projected.Replace(projected, labels)
		at, atLabels := map[string]float64{}, map[string]map[string]string{}
		for k, t := range measured {
			location, repository, _ := strings.Cut(k, "|")
			at[k], atLabels[k] = float64(t.Unix()), map[string]string{"location": location, "repository": repository}
		}
		r.measured.Replace(at, atLabels)
	}
	return found
}
