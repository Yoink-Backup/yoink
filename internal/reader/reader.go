// Package reader is the backup platform's age reader: it measures, from the stored backups and never
// from the job that should have written them, how old each data set's newest complete backup is in each region, and it
// checks the lock of every new object of the cluster's repositories.
//
// The lock check exists because the provider lets whoever uploads an object that object's lock: a worker
// with a grant could shorten its upload's lock to an hour, extend it or set a legal hold. The reader reads each new
// object's metadata (a HEAD, never its body) and compares its lock with its repository's class: COMPLIANCE mode, retained
// until its write time plus the class's days within a tolerance for clock differences, and no legal hold. A deviation is
// counted per data set, region and kind (shorter, longer, mode, legal_hold); the metrics never name an object key.
package reader

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Kinds of a lock that is not the class's.
var Kinds = []string{"shorter", "longer", "mode", "legal_hold"}

// Role is what a store holds for the reader.
type Role int

// The roles of a store.
const (
	Points  Role = iota // points: their newest complete one per data set, and every object's lock
	Records             // the records earlier versions wrote of restore tests and restores: every object's lock
	Objects             // the objects that points reference: their locks
)

// Target is one store a location polls, with the client that reads it.
type Target struct {
	Store  placement.Store
	Role   Role
	Client store.Store
	// Err says why there is no client, such as a key that cannot be read: the store counts as unlisted, so its series
	// stay as they were and its location's reader_up turns 0
	Err error
}

// Location is one site's stores.
type Location struct {
	Name    string // the site, the series' location
	Targets []Target
	// Objects is the site's objects store, whose listing the points' references are found in; nil for none
	Objects *Target
}

// Reader measures one cluster's repositories.
type Reader struct {
	Platform  config.Platform
	Locations []Location
	Tolerance time.Duration
	Now       func() time.Time
	Log       *slog.Logger
	// Placement is the administrator's placement the copies follow: each data set's planned sites and failure domains
	// (yoink_copy_planned, yoink_required_domains, yoink_point_domains); zero serves none
	Placement placement.Placement
	// CopyBudget is how long the copier may take for one hop, from a copy to the next (Platform.CopyBudget)
	CopyBudget time.Duration
	// Growth is how far back a data set's recent growth is measured for its projected size; zero is GrowthWindow
	Growth time.Duration
	// Sources are the External data sets the reader observes itself, and Open opens a source's bucket with the reader's
	// key of its site; neither a plan's copy nor a repository
	Sources []Source
	Open    func(site string, st placement.Store) (store.Store, error)
	// Listed are the External data sets whose points a procedure lists: the reader serves their age and interval from
	// what the coordinator recorded of the newest listing
	Listed []Listed
	// Restored are each data set's newest finished restore test and restore, as the coordinator keeps them in the
	// DataSets' status from the records it writes into the journal: the restore series
	Restored []Restored
	// RestoreTests are how often each data set's restore test is due, as the scheduler says in the DataSets' status
	RestoreTests []RestoreTest
	// PreservationAPI lists the Preservations where the placement declares a preservation class (preservations.go);
	// their buckets are opened with Open. Nil measures none
	PreservationAPI dynamic.Interface
	// PreservationBudget is how long a poll measures preserved copies at most, after everything else; 0 is no bound
	PreservationBudget time.Duration

	newest, interval, wrong, up, polled, visible            *metrics.Family
	planned, delayBudget, pointDomains, requiredDomains     *metrics.Family
	restoreTime, restoreAge, restorePassed, restoreFinished *metrics.Family
	restoreTestEvery                                        *metrics.Family
	stored, logical, projected, measured                    *metrics.Family

	preservationSeries preservationSeries
	preservations      preservationState

	mu sync.Mutex // one poll at a time
	// cache guards checked, manifests and read, which the locations' polls share while they run side by side
	cache sync.Mutex
	// checked holds, per location/bucket, the locks found of the objects of its last listing
	checked map[string]*lockCache
	// manifests are the manifests a poll read, by location/bucket/key; read names those the current poll read or looked
	// up, the only ones the next poll reads again: the rest are dropped after the poll
	manifests map[string]cachedManifest
	read      map[string]bool
	last      map[string]*bucketPoll         // location/bucket => what its last listing showed
	external  map[string]api.ExternalFinding // data set => what the last poll observed of its source

	found    sync.RWMutex
	findings api.Findings // what the last poll found, for the controller
}

// Findings returns what the last poll found: per data set and location, the newest backup, the objects whose lock is
// not their repository's and those whose lock it could not read, and the locations it could not list. Before the first
// poll it holds no data set and no poll time.
func (r *Reader) Findings() api.Findings {
	r.found.RLock()
	defer r.found.RUnlock()
	out := api.Findings{Polled: r.findings.Polled, CopyBudgetSeconds: r.findings.CopyBudgetSeconds, DataSets: map[string]map[string]api.Finding{}, Unlisted: slices.Clone(r.findings.Unlisted),
		External: maps.Clone(r.findings.External)}
	for ds, locations := range r.findings.DataSets {
		out.DataSets[ds] = map[string]api.Finding{}
		for l, f := range locations {
			f.Wrong = maps.Clone(f.Wrong)
			f.Sizes = slices.Clone(f.Sizes)
			if f.LatestPoint != nil {
				copy := *f.LatestPoint
				f.LatestPoint = &copy
			}
			out.DataSets[ds][l] = f
		}
	}
	return out
}

// Handler serves the Findings as JSON at api.FindingsPath, for the controller, which turns them into the DataSets'
// status and Events; it names no object key. Before the first poll it answers 503: having found nothing yet is no
// finding, and the controller keeps what the DataSets show.
func (r *Reader) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f := r.Findings()
		if f.Polled.IsZero() {
			w.Header().Set(api.FindingsStateHeader, api.FindingsNotPolled)
			http.Error(w, "not polled yet", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f)
	})
}

// Register adds the reader's metrics to a registry.
func (r *Reader) Register(reg *metrics.Registry) {
	r.newest = reg.New("yoink_newest_timestamp_seconds", "gauge", "When the newest complete backup of a data set was stored, by location.")
	r.visible = reg.New("yoink_latest_point_visible", "gauge", "Whether the latest published point has all required parts in the current listing (1 visible, 0 missing, -1 unverified).")
	r.interval = reg.New("yoink_interval_seconds", "gauge", "A data set's interval between two backups, from its newest manifest, by location.")
	r.wrong = reg.New("yoink_object_lock_wrong", "gauge", "Objects of a data set whose lock is not their repository's, by location and kind of deviation.")
	r.up = reg.New("yoink_reader_up", "gauge", "Whether the last poll of a location read every repository.")
	r.polled = reg.New("yoink_reader_poll_timestamp_seconds", "gauge", "When a location was last polled.")
	r.planned = reg.New("yoink_copy_planned", "gauge", "1 for each location (site) the plan of a data set's tier keeps a copy at.")
	r.delayBudget = reg.New("yoink_copy_delay_budget_seconds", "gauge", "How much later than its capture a data set's newest point may reach a location: its copier writes after capture there times the copier's budget per write.")
	r.pointDomains = reg.New("yoink_point_domains", "gauge", "How many failure domains hold a complete copy of a data set's newest point.")
	r.requiredDomains = reg.New("yoink_required_domains", "gauge", "How many failure domains the plan of a data set's tier requires its copies to span.")
	r.restoreTime = reg.New("yoink_restore_seconds", "gauge", "How long a data set's newest finished restore test (type drill) or restore (type restore) took, from its request to its end, from its record.")
	r.restoreAge = reg.New("yoink_restore_data_age_seconds", "gauge", "How old the data the newest finished restore test or restore restored was at its request, from its record.")
	r.restorePassed = reg.New("yoink_restore_passed", "gauge", "Whether the newest finished restore test or restore passed (1) or not (0), from its record.")
	r.stored = reg.New("yoink_stored_bytes", "gauge", "The bytes a repository holds of a data set, as stored (compressed and encrypted): every object of all its points, by location and repository.")
	r.logical = reg.New("yoink_logical_bytes", "gauge", "The bytes the data set's newest complete point in a repository captured, before compression and encryption, by location and repository.")
	r.projected = reg.New("yoink_projected_stored_bytes", "gauge", "The bytes a repository is expected to hold of a data set once as much expires as is written: its stored bytes plus its recent growth until its oldest objects' lock ends.")
	r.measured = reg.New("yoink_stored_bytes_measured_timestamp_seconds", "gauge", "When a repository was last listed, which measures its data sets' sizes, by location.")
	r.restoreTestEvery = reg.New("yoink_restore_test_interval_seconds", "gauge", "How often a data set's restore test is due: the cadence of the tier rule the scheduler runs for it.")
	r.preservationSeries.register(reg)
	r.restoreFinished = reg.New("yoink_restore_timestamp_seconds", "gauge", "When the newest restore test or restore ended, from its record.")
}

// dataSetOf is the data set's namespace/name of a key, or "" for a key of no data set. It is part of the key, not a
// copy: the reader asks it of every object of every listing.
func dataSetOf(key string) string {
	_, rest, ok := strings.Cut(key, "/")
	if !ok {
		return ""
	}
	ns, after, ok := strings.Cut(rest, "/")
	if !ok {
		return ""
	}
	name, after, ok := strings.Cut(after, "/")
	if !ok {
		return ""
	}
	kind, _, ok := strings.Cut(after, "/")
	if !ok || (kind != "backups" && kind != "records" && kind != "objects") {
		return ""
	}
	return rest[:len(ns)+1+len(name)]
}

// lockID names an object in its bucket's lock cache: the first half of its key's SHA-256, which no writer can make two
// keys share.
type lockID [16]byte

func lockOf(key string) lockID {
	sum := sha256.Sum256([]byte(key))
	return lockID(sum[:16])
}

// kindCode is a deviation's code in the lock cache: 0 for none, else its place in Kinds plus one.
func kindCode(kind string) uint8 {
	return uint8(slices.Index(Kinds, kind) + 1)
}

// kindOf is the deviation of a code of the lock cache, "" for none.
func kindOf(code uint8) string {
	if code == 0 || int(code) > len(Kinds) {
		return ""
	}
	return Kinds[code-1]
}

// Judge returns the deviation of an object's lock from its class, "" for none.
func Judge(lock store.Lock, written time.Time, days int, tolerance time.Duration) string {
	if lock.LegalHold {
		return "legal_hold"
	}
	if lock.Mode != store.Compliance {
		return "mode"
	}
	until := lock.Until
	want := config.RetainUntil(written, days)
	switch {
	case until.Before(want.Add(-tolerance)):
		return "shorter"
	case until.After(want.Add(tolerance)):
		return "longer"
	}
	return ""
}

// bucketPoll is what one listing of one bucket of a location found, kept so that a bucket that cannot be listed later still
// shows it: an unread bucket is neither fresher nor emptier than it was, and only yoink_reader_up says it went unread.
type bucketPoll struct {
	latest   map[string]api.VisiblePoint
	newest   map[string]float64           // location|data set => when its newest complete backup was stored
	runs     map[string]string            // location|data set => its newest complete backup's run
	tiers    map[string]string            // location|data set => the tier its newest complete backup names
	labels   map[string]map[string]string // the newest's labels
	interval map[string]float64           // location|data set => its interval
	wrong    map[string]float64           // location|data set|kind => objects whose lock is of that kind
	unread   map[string]int64             // location|data set => objects whose lock could not be read
	found    map[string]bool              // data sets with any object
	sizes    map[string]repositorySize    // data set => what the repository holds of it
	logical  map[string]int64             // location|data set => what its newest complete backup captured
	live     map[string]int64             // location|data set => the stored bytes of the objects that backup references
	days     int                          // the repository's lock
	reuse    time.Duration                // how long a stored object is referenced before it is stored again; 0 for none
	listed   time.Time                    // when the listing was read
}

// byKey indexes a listing by key.
func byKey(objects []store.Object) map[string]store.Object {
	out := make(map[string]store.Object, len(objects))
	for _, o := range objects {
		out[o.Key] = o
	}
	return out
}

// Poll reads every location once and serves what it found.
func (r *Reader) Poll(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checked == nil {
		r.checked, r.manifests, r.last = map[string]*lockCache{}, map[string]cachedManifest{}, map[string]*bucketPoll{}
	}
	r.read = map[string]bool{}
	newestValues, newestLabels, newestRuns := map[string]float64{}, map[string]map[string]string{}, map[string]string{}
	tiers := map[string]string{} // location|data set => the tier of its newest complete point
	intervalValues := map[string]float64{}
	wrongCounts := map[string]float64{}
	wrongLabels := map[string]map[string]string{}
	unread := map[string]int64{}
	latest := map[string]api.VisiblePoint{}
	var unlisted []string // locations with a repository that could not be listed
	sizes, measured := map[string]repositorySize{}, map[string]time.Time{}
	notListed := map[string]bool{} // location/bucket of the buckets this poll could not list
	// the locations are read side by side, each its buckets in turn, and what they found is taken in their order
	polls := make([][]targetPoll, len(r.Locations))
	var wg sync.WaitGroup
	for i, l := range r.Locations {
		wg.Go(func() { polls[i] = r.pollLocation(ctx, l) })
	}
	wg.Wait()
	for i, l := range r.Locations {
		ok, listed := true, true
		found := map[string]bool{} // data sets with any object here
		live := map[string]int64{} // object bytes referenced by each data set's newest point here
		for j := range polls[i] {
			tp := &polls[i][j]
			t := tp.target
			where := l.Name + "/" + t.bucket
			if tp.err != nil {
				r.Log.Warn("list failed", "location", l.Name, "bucket", t.bucket, "error", tp.err.Error())
				ok, listed = false, false
				tp.poll = r.last[where]
				notListed[where] = true // its locks and manifests are kept: not expired, only unread
			} else {
				r.last[where] = tp.poll
				ok = ok && tp.complete
			}
			p := tp.poll
			if p == nil {
				continue
			}
			for k, point := range p.latest {
				if point.Run > latest[k].Run || (point.Run == latest[k].Run && visibility(point.State) > visibility(latest[k].State)) {
					latest[k] = point
				}
			}
			for k, v := range p.newest {
				if p.runs[k] > newestRuns[k] || (p.runs[k] == newestRuns[k] && v > newestValues[k]) {
					tiers[k], live[k] = p.tiers[k], p.live[k]
					newestValues[k], newestLabels[k], newestRuns[k] = v, p.labels[k], p.runs[k]
					if v, ok := p.interval[k]; ok {
						intervalValues[k] = v
					} else {
						delete(intervalValues, k)
					}
				}
			}
			for k, v := range p.wrong {
				wrongCounts[k] += v
			}
			for k, v := range p.unread {
				unread[k] += v
			}
			for ds := range p.found {
				found[ds] = true
			}
		}
		// Project each repository after choosing the newest complete point across the site.
		for _, tp := range polls[i] {
			p := tp.poll
			if p == nil {
				continue
			}
			measured[l.Name+"|"+tp.target.repository] = p.listed
			for ds, size := range p.sizes {
				size.logical = p.logical[l.Name+"|"+ds]
				size.projected = project(size, p.days, cmp.Or(r.Growth, GrowthWindow), p.reuse, live[l.Name+"|"+ds], r.Now())
				sizes[l.Name+"|"+ds+"|"+tp.target.repository] = size
			}
		}
		// every kind of every data set of this location is served, zero where its locks are right
		for ds := range found {
			for _, kind := range Kinds {
				k := l.Name + "|" + ds + "|" + kind
				wrongLabels[k] = map[string]string{"dataset": ds, "location": l.Name, "kind": kind}
				if _, have := wrongCounts[k]; !have {
					wrongCounts[k] = 0
				}
			}
		}
		if !listed {
			unlisted = append(unlisted, l.Name)
		}
		if r.up != nil {
			r.up.Set(map[string]string{"location": l.Name}, boolValue(ok))
			r.polled.Set(map[string]string{"location": l.Name}, float64(r.Now().Unix()))
		}
	}
	for id, m := range r.manifests {
		if !r.read[id] && !notListed[m.where] {
			delete(r.manifests, id) // no poll reads it again until a newer point is gone
		}
	}
	r.read = nil
	r.external = r.pollSources(ctx)
	r.keepFindings(newestValues, newestRuns, wrongCounts, unread, unlisted, latest, r.serveSizes(sizes, measured))
	r.serveRestores()
	if r.newest != nil {
		r.servePlans(newestValues, newestRuns, tiers)
		// an observed data set's age and interval are served as a Sealed one's, after the plans: it is no copy of any
		for ds, f := range r.external {
			k := f.Location + "|" + ds
			newestLabels[k] = map[string]string{"dataset": ds, "location": f.Location}
			if !f.Newest.IsZero() {
				newestValues[k] = float64(f.Newest.Unix())
			}
		}
		for _, s := range r.Sources {
			intervalValues[s.Site+"|"+s.DataSet] = s.Every.Seconds()
		}
		for _, l := range r.Listed {
			k := l.Location + "|" + l.DataSet
			newestLabels[k] = map[string]string{"dataset": l.DataSet, "location": l.Location}
			if !l.Newest.IsZero() {
				newestValues[k] = float64(l.Newest.Unix())
			}
			if l.Every > 0 {
				intervalValues[k] = l.Every.Seconds()
			}
		}
		r.newest.Replace(newestValues, newestLabels)
		values := map[string]float64{}
		labels := map[string]map[string]string{}
		for k, point := range latest {
			location, ds, _ := strings.Cut(k, "|")
			values[k] = visibility(point.State)
			if slices.Contains(unlisted, location) {
				values[k] = -1
			}
			labels[k] = map[string]string{"dataset": ds, "location": location}
		}
		r.visible.Replace(values, labels)
		intervalLabels := map[string]map[string]string{}
		for k := range intervalValues {
			intervalLabels[k] = newestLabels[k]
			if intervalLabels[k] == nil {
				// a data set without a backup yet has its schedule and no newest time
				location, ds, _ := strings.Cut(k, "|")
				intervalLabels[k] = map[string]string{"dataset": ds, "location": location}
			}
		}
		r.interval.Replace(intervalValues, intervalLabels)
		r.wrong.Replace(wrongCounts, wrongLabels)
	}
	r.pollPreservations(ctx) // last: see preservations.go
}

// servePlans serves, for each data set with a newest point, where the plan of its tier keeps copies and how far the
// copies of its newest point reach: yoink_copy_planned and yoink_copy_delay_budget_seconds per planned site,
// yoink_required_domains and yoink_point_domains, the failure domains whose locations hold a complete copy of
// the newest point. The tier is the newest point's. The two domain counts are not served of a newest point past the
// days a store of its plan locks for, which the copier writes into no copy (config.Expired).
func (r *Reader) servePlans(newest map[string]float64, runs, tiers map[string]string) {
	if r.Placement.Sites == nil {
		return
	}
	type dataSet struct {
		tier, run string
		holders   map[string]bool // locations with a newest
	}
	sets := map[string]*dataSet{}
	for k := range newest {
		location, ds, _ := strings.Cut(k, "|")
		d := sets[ds]
		if d == nil {
			d = &dataSet{holders: map[string]bool{}}
			sets[ds] = d
		}
		if runs[k] > d.run {
			d.run = runs[k]
			d.tier = tiers[k]
		} else if runs[k] == d.run && d.tier == "" {
			d.tier = tiers[k]
		}
		d.holders[location] = true
	}
	planned, budget, labels := map[string]float64{}, map[string]float64{}, map[string]map[string]string{}
	domains, required, dsLabels := map[string]float64{}, map[string]float64{}, map[string]map[string]string{}
	for ds, d := range sets {
		plan, _, err := r.Placement.PlanOf(d.tier)
		if err != nil {
			continue // Placement.Errors names it
		}
		hops, days := map[string]int{}, 0
		for _, c := range plan.Copies {
			if days == 0 || c.Store.Days < days {
				days = c.Store.Days
			}
			if h, ok := hops[c.Site.Name]; !ok || c.Hops < h {
				hops[c.Site.Name] = c.Hops
			}
		}
		for site, h := range hops {
			k := site + "|" + ds
			planned[k], labels[k] = 1, map[string]string{"dataset": ds, "location": site}
			budget[k] = float64(h) * r.CopyBudget.Seconds()
		}
		if taken, err := repository.RunTime(d.run); err == nil && config.Expired(taken, days, r.Now()) {
			continue
		}
		held := map[string]bool{}
		for location := range d.holders {
			k := location + "|" + ds
			if runs[k] == d.run {
				if site, ok := r.Placement.Sites[location]; ok {
					held[site.FailureDomain] = true
				}
			}
		}
		domains[ds], required[ds], dsLabels[ds] = float64(len(held)), float64(plan.RequiredDomains), map[string]string{"dataset": ds}
	}
	r.planned.Replace(planned, labels)
	r.delayBudget.Replace(budget, labels)
	r.pointDomains.Replace(domains, dsLabels)
	r.requiredDomains.Replace(required, dsLabels)
}

// keepFindings turns a poll's values, keyed location|data set (newest, unread) and location|data set|kind (wrong), and
// the locations it could not list into the Findings the controller reads.
func (r *Reader) keepFindings(newest map[string]float64, runs map[string]string, wrong map[string]float64, unread map[string]int64, unlisted []string, latest map[string]api.VisiblePoint, sizes map[string]map[string][]api.RepositorySize) {
	f := api.Findings{Polled: r.Now().UTC(), CopyBudgetSeconds: int(r.CopyBudget.Seconds()), DataSets: map[string]map[string]api.Finding{}, Unlisted: unlisted, External: maps.Clone(r.external)}
	at := func(location, ds string) api.Finding {
		if f.DataSets[ds] == nil {
			f.DataSets[ds] = map[string]api.Finding{}
		}
		return f.DataSets[ds][location]
	}
	for ds, locations := range sizes {
		for location, list := range locations {
			e := at(location, ds)
			e.Sizes = list
			f.DataSets[ds][location] = e
		}
	}
	for k, point := range latest {
		location, ds, _ := strings.Cut(k, "|")
		e := at(location, ds)
		e.LatestPoint = &point
		f.DataSets[ds][location] = e
	}
	for k, v := range newest {
		location, ds, _ := strings.Cut(k, "|")
		e := at(location, ds)
		e.Newest, e.Run = time.Unix(int64(v), 0).UTC(), runs[k]
		f.DataSets[ds][location] = e
	}
	for k, n := range wrong {
		parts := strings.Split(k, "|")
		if len(parts) != 3 {
			continue
		}
		e := at(parts[0], parts[1])
		if e.Wrong == nil {
			e.Wrong = map[string]int64{}
		}
		e.Wrong[parts[2]] = int64(n)
		f.DataSets[parts[1]][parts[0]] = e
	}
	for k, n := range unread {
		location, ds, _ := strings.Cut(k, "|")
		e := at(location, ds)
		e.Unread = n
		f.DataSets[ds][location] = e
	}
	r.found.Lock()
	r.findings = f
	r.found.Unlock()
}

// targetPoll is what one poll of a target returned.
type targetPoll struct {
	target   target
	poll     *bucketPoll
	complete bool
	err      error
}

// target is one bucket a location polls.
type target struct {
	bucket string
	// repository is the store's name, the series' repository
	repository string
}

// pollLocation polls a location's buckets in the order of its Targets: it lists the stores of points and records,
// then the objects store once, which the points' references are looked up in, and then reads each listing. The
// objects store is listed after the others because a run writes its objects before its manifest: every manifest the
// earlier listings hold finds its objects in the later one. It holds each site's most objects, so it is listed once
// per poll, and of its listing only what is needed is kept (bucketListing).
func (r *Reader) pollLocation(ctx context.Context, l Location) []targetPoll {
	listings := make([]*bucketListing, len(l.Targets))
	locks := make([]*lockCache, len(l.Targets))
	errs := make([]error, len(l.Targets))
	list := func(j int) {
		t := l.Targets[j]
		locks[j] = r.locksOf(l.Name + "/" + t.Store.Bucket)
		if t.Err != nil {
			errs[j] = t.Err
		} else {
			listings[j], errs[j] = r.list(ctx, t, locks[j])
		}
	}
	objects := -1
	for j, t := range l.Targets {
		if t.Role == Objects {
			objects = j
			continue
		}
		list(j)
	}
	var stored map[string]*repository.ObjectIndex // nil when the site has none or it could not be listed: references stay Unverified
	order := make([]int, 0, len(l.Targets))
	if objects >= 0 {
		list(objects)
		if errs[objects] == nil {
			stored = listings[objects].stored
		}
		order = append(order, objects)
	}
	for j := range l.Targets {
		if j != objects {
			order = append(order, j)
		}
	}
	out := make([]targetPoll, len(l.Targets))
	for _, j := range order {
		t := l.Targets[j]
		out[j] = targetPoll{target: target{t.Store.Bucket, t.Store.Name}, err: errs[j]}
		if errs[j] == nil {
			out[j].poll, out[j].complete = r.pollBucket(ctx, l, t, listings[j], locks[j], stored)
		}
		listings[j] = nil
	}
	return out
}

// locksOf is the lock cache of a bucket, by location/bucket.
func (r *Reader) locksOf(where string) *lockCache {
	r.cache.Lock()
	defer r.cache.Unlock()
	c := r.checked[where]
	if c == nil {
		c = &lockCache{entries: map[lockID]uint16{}}
		r.checked[where] = c
	}
	return c
}

// pollBucket reads one bucket's listing: it reads the lock of each object it has not read before and returns what it
// found; complete is false when a lock or a point could not be read. stored is the location's objects store's index.
func (r *Reader) pollBucket(ctx context.Context, l Location, t Target, listing *bucketListing, locks *lockCache, stored map[string]*repository.ObjectIndex) (*bucketPoll, bool) {
	bucket := t.Store.Bucket
	p := &bucketPoll{
		newest: map[string]float64{}, runs: map[string]string{}, labels: map[string]map[string]string{},
		interval: map[string]float64{}, wrong: map[string]float64{}, unread: map[string]int64{}, found: map[string]bool{},
		tiers: map[string]string{}, latest: map[string]api.VisiblePoint{},
		sizes: measure(listing.written, cmp.Or(r.Growth, GrowthWindow), r.Now()), logical: map[string]int64{}, listed: r.Now(),
		live: map[string]int64{}, days: t.Store.Days,
	}
	if t.Role == Objects {
		p.reuse = repository.ReuseDays * 24 * time.Hour
	}
	for ds := range listing.written {
		p.found[ds] = true
	}
	listing.written = nil
	for k, n := range listing.wrong {
		p.wrong[l.Name+"|"+k] = float64(n)
	}
	complete := true
	listing.unknown.batches(lockBatch, func(reads []lockRead) {
		complete = r.readLocks(ctx, l, t.Client, bucket, t.Store.Days, reads, p, locks) && complete
	})
	if t.Role != Points {
		// the objects store and the records' store: their objects' locks only. The points look their references up in
		// the objects store's index; no restore writes a record object any more, and the restore series come from
		// the journal's records (Restored)
		return p, complete
	}
	listed := byKey(listing.objects)
	for d, backups := range repository.Catalog(listing.objects) {
		if d.Cluster != r.Platform.Cluster {
			continue
		}
		s := pointListing{reader: r, location: l, client: t.Client, bucket: bucket, objects: listed, stored: stored, runs: backups}
		if !s.observe(ctx, p, r.last[l.Name+"/"+bucket]) {
			complete = false
		}
	}
	return p, complete
}

// lockBatch is how many of the locks still to read are taken from the queue at a time.
const lockBatch = 10000

// LockReads is how many object locks one bucket's poll reads at once. After a restart the reader knows no lock and reads
// every object's: one request after the other, a large repository's first poll took as many round trips as it holds
// objects.
const LockReads = 16

// lockRead is an object, or one version of it, whose lock a poll has not read before.
type lockRead struct {
	id           lockID
	key, version string // version "" reads the current object
	dataSet      string
	written      time.Time
}

// readLocks reads the locks of reads, LockReads at a time, keeps each one read in locks and counts it into p: a
// deviation as wrong, a lock it could not read as unread; false when it could not read one.
func (r *Reader) readLocks(ctx context.Context, l Location, client store.Store, bucket string, days int, reads []lockRead, p *bucketPoll, locks *lockCache) bool {
	kinds, errs := make([]string, len(reads)), make([]error, len(reads))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(LockReads, len(reads)) {
		wg.Go(func() {
			for i := range next {
				var info store.Info
				info, errs[i] = client.Head(ctx, reads[i].key, reads[i].version)
				if errs[i] == nil {
					kinds[i] = Judge(info.Lock, reads[i].written, days, r.Tolerance)
				}
			}
		})
	}
	for i := range reads {
		next <- i
	}
	close(next)
	wg.Wait()
	complete := true
	for i, read := range reads {
		at := l.Name + "|" + read.dataSet
		if errs[i] != nil {
			r.Log.Warn("lock check failed", "location", l.Name, "bucket", bucket, "error", errs[i].Error())
			complete = false
			p.unread[at]++
			continue
		}
		locks.put(read.id, kindCode(kinds[i]))
		if kinds[i] != "" {
			r.Log.Warn("object lock is not its repository's", "location", l.Name, "dataSet", read.dataSet, "kind", kinds[i])
			p.wrong[at+"|"+kinds[i]]++
		}
	}
	return complete
}

// serveRestores replaces the restore series with each data set's newest finished restore test and restore
// (Restored), keyed data set|type, and how often its restore test is due (RestoreTests); a test that selects another
// point than the newest has series of its own (label select), and so has one of the copy at a site its rule names
// (label location). The others lie in no location: the journal is the cluster's. A
// restore whose record knows no duration or data age, as one that failed before it found its point, has no series of
// that.
func (r *Reader) serveRestores() {
	if r.restoreTime == nil {
		return
	}
	values := map[*metrics.Family]map[string]float64{r.restoreTime: {}, r.restoreAge: {}, r.restorePassed: {}, r.restoreFinished: {}}
	labels := map[string]map[string]string{}
	for _, rec := range r.Restored {
		k := rec.DataSet + "|" + rec.Type + "|" + rec.Select + "|" + rec.Site
		labels[k] = tested(map[string]string{"dataset": rec.DataSet, "type": rec.Type, "tier": rec.Tier}, rec.Select, rec.Site)
		values[r.restorePassed][k], values[r.restoreFinished][k] = boolValue(rec.Passed), float64(rec.Finished.Unix())
		if rec.Seconds != nil {
			values[r.restoreTime][k] = float64(*rec.Seconds)
		}
		if rec.DataAgeSeconds != nil {
			values[r.restoreAge][k] = float64(*rec.DataAgeSeconds)
		}
	}
	for f, v := range values {
		f.Replace(v, labels)
	}
	every, everyLabels := map[string]float64{}, map[string]map[string]string{}
	for _, t := range r.RestoreTests {
		k := t.DataSet + "|" + t.Select + "|" + t.Site
		every[k], everyLabels[k] = t.Every.Seconds(), tested(map[string]string{"dataset": t.DataSet, "tier": t.Tier}, t.Select, t.Site)
	}
	r.restoreTestEvery.Replace(every, everyLabels)
}

// Unread says of each location that this poll read none of its repositories, as when the reader's key cannot be read:
// every series it measured last stays, and yoink_reader_up turns 0, which a poll that never runs would not do; the
// findings keep what the last poll found and name the locations as unlisted. The restore series need no repository
// and are served.
func (r *Reader) Unread(locations ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.serveRestores()
	r.found.Lock()
	r.findings.Unlisted = slices.Clone(locations)
	r.found.Unlock()
	if r.up == nil {
		return
	}
	for _, l := range locations {
		r.up.Set(map[string]string{"location": l}, 0)
		r.polled.Set(map[string]string{"location": l}, float64(r.Now().Unix()))
	}
}

// tested names on a restore test's series the selection it is of, where it is not the newest point, and the site whose
// copy it reads, where its rule names one: the series of the newest point carry no select label, and those of a rule
// without a site no location label.
func tested(labels map[string]string, selection, site string) map[string]string {
	if selection != "" {
		labels["select"] = selection
	}
	if site != "" {
		labels["location"] = site
	}
	return labels
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// Run polls every interval until ctx ends.
func (r *Reader) Run(ctx context.Context, every time.Duration) error {
	for {
		r.Poll(ctx)
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil
			}
			return ctx.Err()
		case <-time.After(every):
		}
	}
}
