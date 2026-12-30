package reader

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Source is one External data set the reader observes itself (a DataSet's spec.source.objectPrefix): the objects
// under a prefix of a bucket that is no repository of the platform's. Its newest object is the data set's newest
// point. The reader lists the prefix with its own key of the site and reads no object.
type Source struct {
	DataSet string // namespace/name
	Site    string // whose key lists the bucket; the series' location
	Bucket  backend.Spec
	// Prefix may name the time's parts in UTC (%Y, %m, %d, %H, and %% for a percent sign).
	Prefix string
	// Every is how often a new object is expected: the data set's interval.
	Every time.Duration
}

// Listed is one External data set whose points a procedure's list action lists: what the coordinator recorded of the
// newest listing in the DataSet's status.external. The reader only serves its age and interval, as it does every data
// set's; it lists nothing itself.
type Listed struct {
	DataSet string // namespace/name
	// Location is where the points lie, as their maker says, such as its region: the series' location.
	Location string
	// Newest is when the newest point was made, zero for none; Every is the maker's schedule, zero when it reports none.
	Newest time.Time
	Every  time.Duration
}

// Restored is a data set's newest finished restore test (Type drill) or restore a person asked for (Type restore),
// as the coordinator keeps it in the DataSet's status.restores from the record it wrote into the journal before the
// Restore reported its end. The reader only serves it; it reads no record itself.
type Restored struct {
	DataSet string // namespace/name
	Type    string // drill or restore
	// Select is what a restore test selected where it is not the newest point, such as random.
	Select string
	// Site is the site whose copy a restore test read, where its rule named one.
	Site string
	// Tier is the tier whose recovery targets the restore is held to; "" for a data set without one.
	Tier     string
	Passed   bool
	Finished time.Time
	// Seconds is how long it took from its request to its end, DataAgeSeconds how old its data was at the request;
	// nil where the record does not know.
	Seconds, DataAgeSeconds *int64
}

// RestoreTest is how often a data set's restore test is due: the cadence of the tier rule the coordinator's
// scheduler runs for it, as the DataSet's status.nextRestoreTest says. A data set the scheduler tests on no rule has
// none.
type RestoreTest struct {
	DataSet string // namespace/name
	Tier    string
	// Select is the selection the cadence is of where it is not the newest point.
	Select string
	// Site is the site whose copy the rule tests, where it names one.
	Site  string
	Every time.Duration
}

// Observed is what the reader takes from the cluster's DataSets: the External ones it serves an age for (Sources,
// those with an objectPrefix source, which it observes itself, and Listed, those whose points a procedure lists, as
// their status says), every data set's newest finished restore test and restore (Restored) and how often its
// restore test is due (RestoreTests), as its status says.
type Observed struct {
	Sources      []Source
	Listed       []Listed
	Restored     []Restored
	RestoreTests []RestoreTest
}

// Sources reads the cluster's DataSets for what the reader serves of them. A DataSet whose source cannot be followed
// is named in the error and left out; the others are returned beside it.
func Sources(ctx context.Context, client dynamic.Interface) (Observed, error) {
	sets, err := client.Resource(api.DataSets).List(ctx, metav1.ListOptions{})
	if err != nil {
		return Observed{}, fmt.Errorf("list DataSets: %w", err)
	}
	var out []Source
	var listed []Listed
	var restored []Restored
	var tests []RestoreTest
	var errs []error
	for _, ds := range sets.Items {
		var spec struct {
			Points string `json:"points"`
			Source struct {
				ObjectPrefix *struct {
					SiteRef       string `json:"siteRef"`
					Prefix        string `json:"prefix"`
					ExpectedEvery string `json:"expectedEvery"`
					Backend       struct {
						Driver     string `json:"driver"`
						Endpoint   string `json:"endpoint"`
						Region     string `json:"region"`
						Addressing string `json:"addressing"`
						Bucket     string `json:"bucket"`
						Credential string `json:"credential"`
					} `json:"backend"`
				} `json:"objectPrefix"`
			} `json:"source"`
		}
		name := ds.GetNamespace() + "/" + ds.GetName()
		due := restoreTestsOf(name, ds.Object)
		tests = append(tests, due...)
		for _, r := range restoredOf(name, ds.Object) {
			// a selection no rule tests any more, or not at that site, has no expectation left that its last result could fail
			if (r.Select == "" && r.Site == "") || slices.ContainsFunc(due, func(t RestoreTest) bool { return t.Select == r.Select && t.Site == r.Site }) {
				restored = append(restored, r)
			}
		}
		if err := api.Decode(ds.Object, &spec, "spec"); err != nil {
			errs = append(errs, fmt.Errorf("DataSet %s: %w", name, err))
			continue
		}
		o := spec.Source.ObjectPrefix
		if spec.Points != api.PointsExternal {
			continue
		}
		if o == nil {
			if l, ok := listedOf(name, ds.Object); ok {
				listed = append(listed, l)
			}
			continue
		}
		every, err := api.ParseCadence(o.ExpectedEvery)
		if err != nil {
			errs = append(errs, fmt.Errorf("DataSet %s: expectedEvery: %w", name, err))
			continue
		}
		if _, err := expand(o.Prefix, time.Time{}); err != nil {
			errs = append(errs, fmt.Errorf("DataSet %s: %w", name, err))
			continue
		}
		out = append(out, Source{DataSet: name, Site: o.SiteRef, Prefix: o.Prefix, Every: every, Bucket: backend.Spec{
			Driver: o.Backend.Driver, Endpoint: o.Backend.Endpoint, Region: o.Backend.Region, PathStyle: o.Backend.Addressing == "path",
			Bucket: o.Backend.Bucket, AccountKey: o.Backend.Credential == "accountKey"}})
	}
	return Observed{Sources: out, Listed: listed, Restored: restored, RestoreTests: tests}, errors.Join(errs...)
}

// restoreTestsOf is how often a DataSet's restore tests are due: from status.restoreTestCadences, one per selection and
// site, where its tier's rules select more than the newest point or name a site, else from status.nextRestoreTest; none
// for a data set the scheduler tests on no rule.
func restoreTestsOf(name string, ds map[string]any) []RestoreTest {
	var status struct {
		NextRestoreTest     *api.TestCadence  `json:"nextRestoreTest"`
		RestoreTestCadences []api.TestCadence `json:"restoreTestCadences"`
	}
	if err := api.Decode(ds, &status, "status"); err != nil {
		return nil
	}
	cadences := status.RestoreTestCadences
	if len(cadences) == 0 && status.NextRestoreTest != nil {
		cadences = []api.TestCadence{{Tier: status.NextRestoreTest.Tier, Every: status.NextRestoreTest.Every}}
	}
	var out []RestoreTest
	for _, c := range cadences {
		every, err := api.ParseCadence(c.Every)
		if err != nil || every <= 0 {
			continue
		}
		out = append(out, RestoreTest{DataSet: name, Tier: c.Tier, Select: plainSelection(c.Select), Site: c.Site, Every: every})
	}
	return out
}

// plainSelection is a selection as the restore series name it: the newest point's is unnamed.
func plainSelection(selection string) string {
	if selection == api.SelectLatest {
		return ""
	}
	return selection
}

// restoredOf is what a DataSet's status.restores says of its newest finished restore test of each selection at each site
// a rule names, its newest finished restore of a person and its newest replacement check; none before its first restore
// ended.
func restoredOf(name string, ds map[string]any) []Restored {
	var status struct {
		Restores []struct {
			Mode           string   `json:"mode"`
			Selects        []string `json:"selects"`
			Site           string   `json:"site"`
			Check          string   `json:"check"`
			Tier           string   `json:"tier"`
			Phase          string   `json:"phase"`
			Finished       string   `json:"finished"`
			Seconds        *int64   `json:"seconds"`
			DataAgeSeconds *int64   `json:"dataAgeSeconds"`
		} `json:"restores"`
	}
	if err := api.Decode(ds, &status, "status"); err != nil {
		return nil
	}
	type test struct{ kind, selection, site string }
	newest := map[test]Restored{} // the status lists them oldest first
	sites := []string{""}
	for _, s := range status.Restores {
		finished, err := time.Parse(time.RFC3339, s.Finished)
		if err != nil {
			continue
		}
		kind := "restore"
		switch {
		case s.Check == api.CheckOlderPoint:
			// a person's restore test of an older point says nothing of the newest one, and no series is of it
			continue
		case s.Check == api.CheckReplacement:
			// a replacement check restores an older point: never the newest restore test of the data set's points
			kind = api.CheckReplacement
		case s.Mode == api.ModeDrill:
			kind = "drill"
		}
		selections := s.Selects
		if len(selections) == 0 {
			selections = []string{api.SelectLatest}
		}
		for _, sel := range selections {
			selection := plainSelection(sel)
			newest[test{kind, selection, s.Site}] = Restored{DataSet: name, Type: kind, Select: selection, Site: s.Site, Tier: s.Tier, Passed: s.Phase == api.Succeeded, Finished: finished,
				Seconds: s.Seconds, DataAgeSeconds: s.DataAgeSeconds}
		}
		sites = append(sites, s.Site)
	}
	slices.Sort(sites)
	var order []test
	for _, site := range slices.Compact(sites) {
		order = append(order, test{"drill", "", site}, test{"drill", api.SelectOldest, site}, test{"drill", api.SelectRandom, site})
	}
	var out []Restored
	for _, key := range append(order, test{kind: "restore"}, test{kind: api.CheckReplacement}) {
		if r, ok := newest[key]; ok {
			out = append(out, r)
		}
	}
	return out
}

// listedOf is what a DataSet's status.external says of its listed points; false before its first listing.
func listedOf(name string, ds map[string]any) (Listed, bool) {
	var status struct {
		External *struct {
			LastListed string `json:"lastListed"`
			Newest     string `json:"newest"`
			Resource   struct {
				Location string `json:"location"`
			} `json:"resource"`
			Schedule struct {
				Every string `json:"every"`
			} `json:"schedule"`
		} `json:"external"`
	}
	if err := api.Decode(ds, &status, "status"); err != nil || status.External == nil || status.External.LastListed == "" {
		return Listed{}, false
	}
	e := status.External
	l := Listed{DataSet: name, Location: cmp.Or(e.Resource.Location, "external")}
	l.Newest, _ = time.Parse(time.RFC3339, e.Newest)
	l.Every, _ = api.ParseCadence(e.Schedule.Every)
	return l, true
}

// expand is a prefix at a time: %Y, %m, %d and %H are the time's year, month, day and hour in UTC, %% a percent sign.
func expand(prefix string, t time.Time) (string, error) {
	t = t.UTC()
	var b strings.Builder
	for i := 0; i < len(prefix); i++ {
		if prefix[i] != '%' {
			b.WriteByte(prefix[i])
			continue
		}
		i++
		if i == len(prefix) {
			return "", errors.New("the prefix ends in a single %")
		}
		switch prefix[i] {
		case 'Y':
			fmt.Fprintf(&b, "%04d", t.Year())
		case 'm':
			fmt.Fprintf(&b, "%02d", int(t.Month()))
		case 'd':
			fmt.Fprintf(&b, "%02d", t.Day())
		case 'H':
			fmt.Fprintf(&b, "%02d", t.Hour())
		case '%':
			b.WriteByte('%')
		default:
			return "", fmt.Errorf("the prefix names %%%c, which is no part of the time it knows (%%Y, %%m, %%d, %%H, %%%%)", prefix[i])
		}
	}
	return b.String(), nil
}

// periodBefore is a time in the period before t's, by the finest part of the time the prefix names: the hour, the
// day, the month or the year before; false for a prefix that names none.
func periodBefore(prefix string, t time.Time) (time.Time, bool) {
	t = t.UTC()
	parts := strings.ReplaceAll(prefix, "%%", "")
	switch {
	case strings.Contains(parts, "%H"):
		return t.Add(-time.Hour), true
	case strings.Contains(parts, "%d"):
		return t.AddDate(0, 0, -1), true
	case strings.Contains(parts, "%m"):
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1), true
	case strings.Contains(parts, "%Y"):
		return time.Date(t.Year(), 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1), true
	}
	return time.Time{}, false
}

// newestUnder is when the newest object under the source's prefix was written: the prefix of now, or where that holds
// no object the one of the period before. Zero when neither holds one.
func (r *Reader) newestUnder(ctx context.Context, s Source) (time.Time, error) {
	if r.Open == nil {
		return time.Time{}, errors.New("the reader opens no observed bucket")
	}
	client, err := r.Open(s.Site, placement.Store{Name: s.DataSet, Spec: s.Bucket})
	if err != nil {
		return time.Time{}, err
	}
	now := r.Now()
	times := []time.Time{now}
	if before, ok := periodBefore(s.Prefix, now); ok {
		times = append(times, before)
	}
	var newest time.Time
	for _, t := range times {
		prefix, err := expand(s.Prefix, t)
		if err != nil {
			return time.Time{}, err
		}
		found := false
		err = store.Walk(ctx, client, prefix, func(o store.Object) error {
			found = true
			if o.LastModified.After(newest) {
				newest = o.LastModified
			}
			return nil
		})
		if err != nil {
			return time.Time{}, err
		}
		if found {
			break
		}
	}
	return newest.UTC(), nil
}

// pollSources lists every observed data set's prefix once, side by side, and returns what it found by data set. A
// listing that fails keeps what the last one found and says why it failed: an unread prefix is neither fresher nor
// emptier than it was.
func (r *Reader) pollSources(ctx context.Context) map[string]api.ExternalFinding {
	found := make([]api.ExternalFinding, len(r.Sources))
	var wg sync.WaitGroup
	for i, s := range r.Sources {
		wg.Go(func() {
			f := api.ExternalFinding{Location: s.Site}
			newest, err := r.newestUnder(ctx, s)
			if err != nil {
				r.Log.Warn("list failed", "dataSet", s.DataSet, "location", s.Site, "error", err.Error())
				if last, ok := r.external[s.DataSet]; ok && last.Location == s.Site {
					f = last
				}
				f.Error = err.Error()
			} else {
				f.Newest, f.Listed = newest, r.Now().UTC()
			}
			found[i] = f
		})
	}
	wg.Wait()
	out := map[string]api.ExternalFinding{}
	for i, s := range r.Sources {
		out[s.DataSet] = found[i]
	}
	return out
}
