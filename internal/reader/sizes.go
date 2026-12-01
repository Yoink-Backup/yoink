package reader

import (
	"cmp"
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
}

// measure sums a repository's listing per data set and projects each sum to its steady state.
//
// The projection rests on what the repositories do: every object stays for its repository's lock (days) and is
// disposed of after it. So a data set whose oldest object is that old holds what it will keep holding, and a younger
// one keeps growing at its recent rate until its oldest objects expire: stored + rate x the days left. The rate is what
// was written in the window before now, less the data set's first day, whose writes are its first full copy and no
// growth. It does not foresee a change of the data set's own size, of its tier, or data that is stored again although
// it did not change.
func measure(objects []store.Object, days int, window time.Duration, now time.Time) map[string]repositorySize {
	out := map[string]repositorySize{}
	for _, o := range objects {
		ds := dataSetOf(o.Key)
		if ds == "" {
			continue
		}
		s := out[ds]
		s.stored += o.Size
		if s.oldest.IsZero() || o.LastModified.Before(s.oldest) {
			s.oldest = o.LastModified
		}
		out[ds] = s
	}
	recent := map[string]int64{}
	for _, o := range objects {
		ds := dataSetOf(o.Key)
		if ds == "" {
			continue
		}
		if at := o.LastModified; at.After(now.Add(-window)) && !at.Before(out[ds].oldest.Add(settle)) {
			recent[ds] += o.Size
		}
	}
	lock := time.Duration(days) * 24 * time.Hour
	for ds, s := range out {
		s.projected = s.stored
		age := now.Sub(s.oldest)
		// the time the recent writes took: the window, or what a younger data set has had since its first day
		span := min(window, age-settle)
		if left := lock - age; left > 0 && span > 0 {
			s.projected += int64(float64(recent[ds]) / span.Hours() * left.Hours())
		}
		out[ds] = s
	}
	return out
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
