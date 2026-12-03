package web

import (
	"cmp"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// staleSizes is how old a measurement may be before the console says that the sizes are not current: the age from
// which a quota no longer refuses on it.
const staleSizes = 3 * time.Hour

// quotaBar is one storage quota as a page shows it: whose it is, its scope's use against its limit as a bar, and what
// its state means. Its tone follows the severity scale: none (off) while the scope is within its limit, warn when a
// person should act (at least 80 %, or projected over the limit), fail once it is exceeded.
type quotaBar struct {
	Level, Name, Namespace string
	// Title names the quota; Scope says what it counts.
	Title, Scope           string
	Used, Limit, Projected string
	// Percent is the use of the limit, at most 100 for the bar; Share is the same in words, which may be more.
	Percent     int
	Share       string
	Tone, State string
	// Binding marks the quota with the least room left among those that apply to a data set.
	Binding bool
	// Refuses is a quota whose enforcement is Refuse; Refusing one that is exceeded as well.
	Refuses, Refusing bool
	// Forecast says that the scope is projected over its limit while it is still below it.
	Forecast bool
}

// quotaTitle names a quota by its level and its name, once: a quota named after its level ("cluster") is the level's
// quota, not "Cluster quota cluster".
func quotaTitle(level, name, word string) string {
	if name == "" || strings.EqualFold(name, word) {
		return level
	}
	return level + " " + name
}

// newQuotaBar reads a quota of a data set's status in namespace ns.
func newQuotaBar(q statusview.StorageQuota, ns string) quotaBar {
	b := quotaBar{Level: q.Level, Name: q.Name, Used: api.ByteSize(q.UsedBytes), Limit: api.ByteSize(q.LimitBytes), Projected: api.ByteSize(q.ProjectedBytes),
		Binding: q.Binding, Refuses: q.Enforcement == "Refuse"}
	switch q.Level {
	case "Cluster":
		b.Title, b.Scope = quotaTitle("Cluster quota", q.Name, "cluster"), "every data set of the cluster"
	case "Namespace":
		b.Namespace = ns
		b.Title, b.Scope = quotaTitle("Namespace quota", q.Name, "namespace"), "every data set of namespace "+ns
	default:
		b.Namespace = ns
		b.Title, b.Scope = "Its own quota", "this data set alone"
	}
	var share big.Int
	if q.LimitBytes > 0 {
		share.Mul(big.NewInt(max(q.UsedBytes, 0)), big.NewInt(100))
		share.Quo(&share, big.NewInt(q.LimitBytes))
	} else if q.UsedBytes > 0 {
		share.SetInt64(100)
	}
	b.Share = share.String() + " %"
	if share.Cmp(big.NewInt(100)) >= 0 {
		b.Percent = 100
	} else {
		b.Percent = int(share.Int64())
	}
	switch q.State {
	case "Exceeded":
		b.Tone, b.State = "fail", "Exceeded"
		b.Refusing = b.Refuses
	case "Warning":
		b.Tone, b.State = "warn", "Nearly full"
	default:
		b.Tone, b.State = "off", "Within its limit"
		if q.ProjectedBytes > q.LimitBytes {
			b.Tone, b.State, b.Forecast = "warn", "Projected to be exceeded", true
		}
	}
	return b
}

// Means says what the quota's state means for the backups, in a sentence.
func (b quotaBar) Means() string {
	switch {
	case b.Refusing:
		return "It refuses new backups of " + b.Scope + " until the stored bytes are below the limit again. Nothing is deleted, and the existing recovery points stay restorable."
	case b.State == "Exceeded":
		return "Backups go on: this quota only reports. Nothing is deleted; raise the quota or lower what is kept."
	case b.State == "Nearly full" && b.Refuses:
		return "At its limit it refuses new backups of " + b.Scope + "."
	case b.State == "Nearly full":
		return "At least 80 % of the limit is used. Backups go on."
	case b.Forecast:
		return "Once as much expires as is written, " + b.Scope + " is expected to hold " + b.Projected + ", more than the limit."
	}
	return ""
}

// placeTotal is the stored bytes of one place: a site and one of its repositories, or where points the platform did
// not make lie (External), which count toward no quota.
type placeTotal struct {
	Site, Repository  string
	External          bool
	Bytes, Forecast   int64
	Stored, Projected string
}

// siteTotal is a site with its repositories' bytes and their sum.
type siteTotal struct {
	Site              string
	External          bool
	Stored, Projected string
	Places            []placeTotal
}

// sites groups places by site, the platform's own sites first, each site's repositories by name.
func sites(places map[placeTotal]placeTotal) []siteTotal {
	bySite := map[string]*siteTotal{}
	sums, forecasts := map[string]int64{}, map[string]int64{}
	for _, p := range places {
		key := fmt.Sprintf("%t|%s", p.External, p.Site)
		s := bySite[key]
		if s == nil {
			s = &siteTotal{Site: p.Site, External: p.External}
			bySite[key] = s
		}
		p.Stored, p.Projected = api.ByteSize(p.Bytes), api.ByteSize(p.Forecast)
		s.Places = append(s.Places, p)
		sums[key] += p.Bytes
		forecasts[key] += p.Forecast
	}
	out := make([]siteTotal, 0, len(bySite))
	for key, s := range bySite {
		s.Stored, s.Projected = api.ByteSize(sums[key]), api.ByteSize(forecasts[key])
		slices.SortFunc(s.Places, func(a, b placeTotal) int { return strings.Compare(a.Repository, b.Repository) })
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b siteTotal) int {
		return cmp.Or(cmp.Compare(boolInt(a.External), boolInt(b.External)), strings.Compare(a.Site, b.Site))
	})
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// addPlaces adds a data set's places to the totals, keyed by site, repository and class.
func addPlaces(totals map[placeTotal]placeTotal, locations []statusview.StorageLocation) {
	for _, l := range locations {
		key := placeTotal{Site: l.Name, Repository: l.Repository, External: l.Class == "External"}
		t := totals[key]
		t.Site, t.Repository, t.External = key.Site, key.Repository, key.External
		t.Bytes, t.Forecast = t.Bytes+l.StoredBytes, t.Forecast+l.ProjectedBytes
		totals[key] = t
	}
}

// storageView is what a data set's page shows of its storage.
type storageView struct {
	// Recorded is false while the platform recorded no sizes of the data set.
	Recorded                    bool
	Stored, Captured, Projected string
	Measured                    *metav1.Time
	// Stale says that the sizes were last measured too long ago to be current.
	Stale bool
	Sites []siteTotal
	// External are the bytes of points the platform did not make, "" for none.
	External string
	Quotas   []quotaBar
	// OwnQuota is the data set's own quota as declared, "" for none; OwnCapped says that it is larger than the
	// namespace's quota, which then allows nothing beyond its own limit.
	OwnQuota, OwnCapped string
	Refused             string
	// ExternalOnly is a data set whose points the platform did not make: no quota applies to it.
	ExternalOnly bool
}

// Binding is the quota with the least room left among those that apply, nil when none does.
func (v storageView) Binding() *quotaBar {
	for i := range v.Quotas {
		if v.Quotas[i].Binding {
			return &v.Quotas[i]
		}
	}
	return nil
}

// StorageView is the data set's storage as its page shows it.
func (r dataSetRecord) StorageView() storageView {
	v := storageView{OwnQuota: r.Quota, ExternalOnly: r.External}
	s := r.Storage
	if s == nil {
		return v
	}
	v.Recorded = true
	v.Stored, v.Projected, v.Measured, v.Refused = api.ByteSize(s.StoredBytes), api.ByteSize(s.ProjectedBytes), s.Measured, s.CaptureRefused
	if s.LogicalBytes > 0 {
		v.Captured = api.ByteSize(s.LogicalBytes)
	}
	v.Stale = s.Measured != nil && time.Since(s.Measured.Time) > staleSizes
	places := map[placeTotal]placeTotal{}
	addPlaces(places, s.Locations)
	v.Sites = sites(places)
	var external int64
	for _, l := range s.Locations {
		if l.Class == "External" {
			external += l.StoredBytes
		}
	}
	if external > 0 {
		v.External = api.ByteSize(external)
	}
	var own, namespace *statusview.StorageQuota
	for i, q := range s.Quotas {
		v.Quotas = append(v.Quotas, newQuotaBar(q, r.Namespace))
		switch q.Level {
		case "DataSet":
			own = &s.Quotas[i]
		case "Namespace":
			namespace = &s.Quotas[i]
		}
	}
	if own != nil && namespace != nil && own.LimitBytes > namespace.LimitBytes {
		v.OwnCapped = api.ByteSize(namespace.LimitBytes)
	}
	return v
}

// StoredBytes are the bytes the repositories hold of the data set, for the list's order; -1 while none are recorded.
func (r dataSetRecord) StoredBytes() int64 {
	if r.Storage == nil {
		return -1
	}
	return r.Storage.StoredBytes
}

// Stored is the same in words, "" while none are recorded.
func (r dataSetRecord) Stored() string {
	if r.Storage == nil {
		return ""
	}
	return api.ByteSize(r.Storage.StoredBytes)
}

// BindingQuota is the quota that binds the data set when a person should look at it: nearly full, exceeded or
// projected to be; nil while it is within its limit, and for a data set without a quota.
func (r dataSetRecord) BindingQuota() *quotaBar {
	if r.Storage == nil {
		return nil
	}
	for _, q := range r.Storage.Quotas {
		if b := newQuotaBar(q, r.Namespace); q.Binding && b.Tone != "off" {
			return &b
		}
	}
	return nil
}

// clusterStorage is what one cluster's data sets of a list hold: the sum, the bytes per site and repository, and the
// quotas of the list's scope.
type clusterStorage struct {
	Cluster           string
	Stored, Projected string
	// DataSets is how many data sets the sum counts; Unmeasured how many of the list have no sizes recorded yet.
	DataSets, Unmeasured int
	Sites                []siteTotal
	External             string
	// Quotas are the cluster's quotas and, of the namespaces' and data sets' own, those of the list's namespace and
	// those a person should look at.
	Quotas []quotaBar
	// Unlimited says that no quota applies to any data set of the list.
	Unlimited bool
	Stale     bool
	Oldest    *metav1.Time
	// List is the cluster's list of data sets, which shows the storage per location.
	List string
}

// Attention are the quotas a person should look at: nearly full, exceeded or projected to be.
func (c clusterStorage) Attention() []quotaBar {
	return slices.DeleteFunc(slices.Clone(c.Quotas), func(b quotaBar) bool { return b.Tone == "off" })
}

// NeedsAction reports whether a quota of the cluster is nearly full, exceeded or projected to be, or its sizes are
// not current.
func (c clusterStorage) NeedsAction() bool {
	return c.Stale || slices.ContainsFunc(c.Quotas, func(b quotaBar) bool { return b.Tone != "off" })
}

// storageSummary sums the storage of a list's data sets per cluster, in the clusters' order of names. namespace is
// the list's namespace, "" for every one.
func storageSummary(records dataSetRecords, namespace string) []clusterStorage {
	type sums struct {
		clusterStorage
		stored, projected, external int64
		places                      map[placeTotal]placeTotal
		seen                        map[string]bool
		limited                     bool
	}
	byCluster := map[string]*sums{}
	for _, r := range records {
		c := byCluster[r.Cluster]
		if c == nil {
			c = &sums{clusterStorage: clusterStorage{Cluster: r.Cluster}, places: map[placeTotal]placeTotal{}, seen: map[string]bool{}}
			byCluster[r.Cluster] = c
		}
		s := r.Storage
		if s == nil {
			c.Unmeasured++
			continue
		}
		c.DataSets++
		c.stored, c.projected = c.stored+s.StoredBytes, c.projected+s.ProjectedBytes
		addPlaces(c.places, s.Locations)
		for _, l := range s.Locations {
			if l.Class == "External" {
				c.external += l.StoredBytes
			}
		}
		if s.Measured != nil && (c.Oldest == nil || s.Measured.Before(c.Oldest)) {
			c.Oldest = s.Measured
		}
		c.limited = c.limited || len(s.Quotas) > 0
		for _, q := range s.Quotas {
			b := newQuotaBar(q, r.Namespace)
			key := q.Level + "|" + b.Namespace + "|" + q.Name
			if q.Level == "DataSet" {
				key += "|" + r.Name
				b.Title, b.Scope = "Own quota of "+r.Namespace+"/"+r.Name, "the data set "+r.Namespace+"/"+r.Name
			}
			// a scope's quota is the same on each of its data sets; of the narrower ones only what the list is about
			// or a person should look at
			if c.seen[key] || (q.Level != "Cluster" && b.Tone == "off" && (q.Level == "DataSet" || namespace == "")) {
				continue
			}
			c.seen[key] = true
			b.Binding = false // which quota binds is a data set's matter
			c.Quotas = append(c.Quotas, b)
		}
	}
	out := make([]clusterStorage, 0, len(byCluster))
	for _, c := range byCluster {
		c.Stored, c.Projected, c.Sites = api.ByteSize(c.stored), api.ByteSize(c.projected), sites(c.places)
		if c.external > 0 {
			c.External = api.ByteSize(c.external)
		}
		c.Unlimited = !c.limited && c.DataSets > 0
		c.Stale = c.Oldest != nil && time.Since(c.Oldest.Time) > staleSizes
		levels := []string{"Cluster", "Namespace", "DataSet"}
		slices.SortStableFunc(c.Quotas, func(a, b quotaBar) int {
			return cmp.Or(cmp.Compare(slices.Index(levels, a.Level), slices.Index(levels, b.Level)), strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Title, b.Title))
		})
		out = append(out, c.clusterStorage)
	}
	slices.SortFunc(out, func(a, b clusterStorage) int { return strings.Compare(a.Cluster, b.Cluster) })
	return out
}

// Storage is what the cluster page's data sets hold.
func (d dashboard) Storage() []clusterStorage {
	return linked(storageSummary(d.Records(), d.Namespace), d.Place, d.Namespace)
}

// linked gives each cluster's storage the link to its list of data sets.
func linked(storage []clusterStorage, here place, namespace string) []clusterStorage {
	for i := range storage {
		storage[i].List = here.listHref("datasets", storage[i].Cluster, namespace, nil, "")
	}
	return storage
}

// Storage is what the fleet's data sets hold, per cluster.
func (v fleetView) Storage() []clusterStorage {
	return linked(storageSummary(v.Records(), v.Namespace), place{Fleet: true, Clusters: v.Clusters}, v.Namespace)
}
