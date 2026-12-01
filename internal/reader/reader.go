// Package reader is the backup platform's age reader: it measures, from the stored backups and never
// from the job that should have written them, how old each data set's newest complete backup is in each region, and it
// checks the lock of every new object of the cluster's repositories.
//
// The lock check exists because the provider lets whoever uploads an object set that object's lock: a worker
// with a grant could shorten its upload's lock to an hour, extend it or set a legal hold. The reader reads each new
// object's metadata (a HEAD, never its body) and compares its lock with its repository's class: COMPLIANCE mode, retained
// until its write time plus the class's days within a tolerance for clock differences, and no legal hold. A deviation is
// counted per data set, region and kind (shorter, longer, mode, legal_hold); the metrics never name an object key.
package reader

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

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
	Records             // records of restore tests and restores: each data set's newest of each type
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

	newest, interval, wrong, up, polled, visible            *metrics.Family
	planned, delayBudget, pointDomains, requiredDomains     *metrics.Family
	restoreTime, restoreAge, restorePassed, restoreFinished *metrics.Family
	stored, logical, projected, measured                    *metrics.Family

	mu sync.Mutex // one poll at a time
	// cache guards checked and manifests, which the locations' polls share while they run side by side
	cache     sync.Mutex
	checked   map[string]string // location/bucket/key => the deviation found ("" none); an expired object is forgotten
	manifests map[string]cachedManifest
	records   map[string]*restoreRecord      // location/bucket/key => a record's measurements, read once (records never change)
	served    map[string]*restoreRecord      // location|data set|type => the measurements served last, kept while a newer is unread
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
	out := api.Findings{Polled: r.findings.Polled, DataSets: map[string]map[string]api.Finding{}, Unlisted: slices.Clone(r.findings.Unlisted),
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
	r.restoreTime = reg.New("yoink_restore_seconds", "gauge", "How long a data set's newest restore test (type drill) or restore (type restore) took, from its record.")
	r.restoreAge = reg.New("yoink_restore_data_age_seconds", "gauge", "How old the data the newest restore test or restore restored was, from its record.")
	r.restorePassed = reg.New("yoink_restore_passed", "gauge", "Whether the newest restore test or restore passed (1) or failed (0), from its record.")
	r.stored = reg.New("yoink_stored_bytes", "gauge", "The bytes a repository holds of a data set, as stored (compressed and encrypted): every object of all its points, by location and repository.")
	r.logical = reg.New("yoink_logical_bytes", "gauge", "The bytes the data set's newest complete point in a repository captured, before compression and encryption, by location and repository.")
	r.projected = reg.New("yoink_projected_stored_bytes", "gauge", "The bytes a repository is expected to hold of a data set once as much expires as is written: its stored bytes plus its recent growth until its oldest objects' lock ends.")
	r.measured = reg.New("yoink_stored_bytes_measured_timestamp_seconds", "gauge", "When a repository was last listed, which measures its data sets' sizes, by location.")
	r.restoreFinished = reg.New("yoink_restore_timestamp_seconds", "gauge", "When the newest restore test or restore ended, from its record.")
}

// restoreRecord is what the reader takes from a record (worker.Record, schema api.RecordSchema, or the earlier name of the same schema): its measurements, never
// its checks' details.
type restoreRecord struct {
	Tier           string    `json:"tier"`
	Result         string    `json:"result"`
	Finished       time.Time `json:"finished"`
	RTOSeconds     float64   `json:"rtoSeconds"`
	DataAgeSeconds float64   `json:"dataAgeSeconds"`
}

// dataSetOf is the data set's namespace/name of a key, or "" for a key of no data set.
func dataSetOf(key string) string {
	parts := strings.Split(key, "/")
	if len(parts) < 4 || (parts[3] != "backups" && parts[3] != "records" && parts[3] != "objects") {
		return ""
	}
	return parts[1] + "/" + parts[2]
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
	records  map[string]recordOf          // location|data set|type => the newest record's key and run
	unread   map[string]int64             // location|data set => objects whose lock could not be read
	found    map[string]bool              // data sets with any object
	sizes    map[string]repositorySize    // data set => what the repository holds of it
	logical  map[string]int64             // location|data set => what its newest complete backup captured
	live     map[string]int64             // location|data set => the stored bytes of the objects that backup references
	days     int                          // the repository's lock
	reuse    time.Duration                // how long a stored object is referenced before it is stored again; 0 for none
	listed   time.Time                    // when the listing was read
}

// storedObjects lists the location's objects store, by key; nil when the site has none or it cannot be listed, which
// leaves the backups that reference objects Unverified.
func (r *Reader) storedObjects(ctx context.Context, l Location) map[string]store.Object {
	if l.Objects == nil || l.Objects.Err != nil {
		return nil
	}
	objects, err := l.Objects.Client.List(ctx, r.Platform.Cluster+"/")
	if err != nil {
		r.Log.Warn("list failed", "location", l.Name, "bucket", l.Objects.Store.Bucket, "error", err.Error())
		return nil
	}
	out := make(map[string]store.Object, len(objects))
	for _, o := range objects {
		out[o.Key] = o
	}
	return out
}

// recordOf is a data set's newest record of a type in one bucket.
type recordOf struct{ key, run string }

// Poll reads every location once and serves what it found.
func (r *Reader) Poll(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checked == nil {
		r.checked, r.manifests, r.last = map[string]string{}, map[string]cachedManifest{}, map[string]*bucketPoll{}
	}
	if r.records == nil {
		r.records = map[string]*restoreRecord{}
	}
	restores := map[string]*restoreRecord{} // location|data set|type => the newest record's measurements
	newestValues, newestLabels, newestRuns := map[string]float64{}, map[string]map[string]string{}, map[string]string{}
	tiers := map[string]string{} // location|data set => the tier of its newest complete point
	intervalValues := map[string]float64{}
	wrongCounts := map[string]float64{}
	wrongLabels := map[string]map[string]string{}
	unread := map[string]int64{}
	latest := map[string]api.VisiblePoint{}
	var unlisted []string // locations with a repository that could not be listed
	sizes, measured := map[string]repositorySize{}, map[string]time.Time{}
	seen := map[string]bool{}
	// the locations are read side by side, each its buckets in turn, and what they found is taken in their order
	polls := make([][]targetPoll, len(r.Locations))
	seens := make([]map[string]bool, len(r.Locations))
	var wg sync.WaitGroup
	for i, l := range r.Locations {
		seens[i] = map[string]bool{}
		wg.Go(func() {
			for _, t := range r.targets(l) {
				p, complete, err := t.poll(ctx, seens[i])
				polls[i] = append(polls[i], targetPoll{t, p, complete, err})
			}
		})
	}
	wg.Wait()
	for _, s := range seens {
		maps.Copy(seen, s)
	}
	for i, l := range r.Locations {
		ok, listed := true, true
		found := map[string]bool{} // data sets with any object here
		for _, tp := range polls[i] {
			t, p, complete, err := tp.target, tp.poll, tp.complete, tp.err
			where := l.Name + "/" + t.bucket
			if err != nil {
				r.Log.Warn("list failed", "location", l.Name, "bucket", t.bucket, "error", err.Error())
				ok, listed = false, false
				p = r.last[where]
				for id := range r.checked {
					if strings.HasPrefix(id, where+"/") {
						seen[id] = true // not expired, only unread
					}
				}
			} else {
				r.last[where] = p
				ok = ok && complete
			}
			if p == nil {
				continue
			}
			measured[l.Name+"|"+t.repository] = p.listed
			// what the newest point of each data set references here, from the location's points repositories
			live := map[string]int64{}
			for _, other := range polls[i] {
				from := other.poll
				if other.err != nil {
					from = r.last[l.Name+"/"+other.target.bucket]
				}
				if from == nil {
					continue
				}
				for k, bytes := range from.live {
					live[k] = max(live[k], bytes)
				}
			}
			for ds, size := range p.sizes {
				size.logical = p.logical[l.Name+"|"+ds]
				size.projected = project(size, p.days, cmp.Or(r.Growth, GrowthWindow), p.reuse, live[l.Name+"|"+ds], r.Now())
				sizes[l.Name+"|"+ds+"|"+t.repository] = size
			}
			for k, point := range p.latest {
				if point.Run > latest[k].Run || (point.Run == latest[k].Run && visibility(point.State) > visibility(latest[k].State)) {
					latest[k] = point
				}
			}
			for k, v := range p.newest {
				if t := p.tiers[k]; t != "" {
					tiers[k] = t
				}
				if p.runs[k] > newestRuns[k] || (p.runs[k] == newestRuns[k] && v > newestValues[k]) {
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
			for k, rec := range p.records {
				if got := r.readRecord(ctx, l, t.client, t.bucket, rec.key); got != nil {
					restores[k] = got
				} else if prev, have := r.served[k]; have {
					restores[k] = prev // unread this poll: keep what was served, as a failed listing does
				}
			}
			for ds := range p.found {
				found[ds] = true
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
	for id := range r.checked {
		if !seen[id] {
			delete(r.checked, id) // expired with its lock: forget it
		}
	}
	for id := range r.manifests {
		if !seen[id] {
			delete(r.manifests, id)
		}
	}
	r.external = r.pollSources(ctx)
	r.keepFindings(newestValues, newestRuns, wrongCounts, unread, unlisted, latest, r.serveSizes(sizes, measured))
	r.served = restores
	r.serveRestores(restores)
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
}

// servePlans serves, for each data set with a newest point, where the plan of its tier keeps copies and how far the
// copies of its newest point reach: yoink_copy_planned and yoink_copy_delay_budget_seconds per planned site,
// yoink_required_domains and yoink_point_domains, the failure domains whose locations hold a complete copy of
// the newest point. The tier is the newest point's.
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
			d.tier = cmp.Or(tiers[k], d.tier)
		} else if d.tier == "" {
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
		hops := map[string]int{}
		for _, c := range plan.Copies {
			if h, ok := hops[c.Site.Name]; !ok || c.Hops < h {
				hops[c.Site.Name] = c.Hops
			}
		}
		for site, h := range hops {
			k := site + "|" + ds
			planned[k], labels[k] = 1, map[string]string{"dataset": ds, "location": site}
			budget[k] = float64(h) * r.CopyBudget.Seconds()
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
	f := api.Findings{Polled: r.Now().UTC(), DataSets: map[string]map[string]api.Finding{}, Unlisted: unlisted, External: maps.Clone(r.external)}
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
	client     store.Store
	poll       func(ctx context.Context, seen map[string]bool) (*bucketPoll, bool, error)
}

// targets are the buckets of a location: its stores of points, records and objects.
func (r *Reader) targets(l Location) []target {
	var out []target
	for _, t := range l.Targets {
		poll := func(ctx context.Context, seen map[string]bool) (*bucketPoll, bool, error) {
			if t.Err != nil {
				return nil, false, t.Err
			}
			return r.pollBucket(ctx, l, t, seen)
		}
		out = append(out, target{t.Store.Bucket, t.Store.Name, t.Client, poll})
	}
	return out
}

// pollBucket lists one bucket of a location, reads the lock of each object it has not read before and returns what it
// found; complete is false when a lock could not be read, and the error is the listing's.
func (r *Reader) pollBucket(ctx context.Context, l Location, t Target, seen map[string]bool) (*bucketPoll, bool, error) {
	bucket := t.Store.Bucket
	objects, err := t.Client.List(ctx, r.Platform.Cluster+"/")
	if err != nil {
		return nil, false, err
	}
	p := &bucketPoll{
		newest: map[string]float64{}, runs: map[string]string{}, labels: map[string]map[string]string{},
		interval: map[string]float64{}, wrong: map[string]float64{}, unread: map[string]int64{}, found: map[string]bool{},
		records: map[string]recordOf{}, tiers: map[string]string{}, latest: map[string]api.VisiblePoint{},
		sizes: measure(objects, cmp.Or(r.Growth, GrowthWindow), r.Now()), logical: map[string]int64{}, listed: r.Now(),
		live: map[string]int64{}, days: t.Store.Days,
	}
	if t.Role == Objects {
		p.reuse = repository.ReuseDays * 24 * time.Hour
	}
	var reads []lockRead
	r.cache.Lock()
	for _, o := range objects {
		ds := dataSetOf(o.Key)
		if ds == "" {
			continue
		}
		p.found[ds] = true
		id := l.Name + "/" + bucket + "/" + o.Key
		seen[id] = true
		kind, done := r.checked[id]
		if !done {
			reads = append(reads, lockRead{id: id, key: o.Key, dataSet: ds, written: o.LastModified})
			continue
		}
		if kind != "" {
			p.wrong[l.Name+"|"+ds+"|"+kind]++
		}
	}
	r.cache.Unlock()
	complete := r.readLocks(ctx, l, t.Client, bucket, t.Store.Days, reads, p)
	if t.Role == Objects {
		// the objects store: its objects' locks only; the points' polls list it for their references
		return p, complete, nil
	}
	if t.Role == Records {
		// the records' store: each data set's newest record of each type
		for _, o := range objects {
			d, kind, run, ok := repository.ParseRecordKey(o.Key)
			if !ok || d.Cluster != r.Platform.Cluster {
				continue
			}
			k := l.Name + "|" + d.String() + "|" + kind
			if have, seen := p.records[k]; !seen || run > have.run {
				p.records[k] = recordOf{key: o.Key, run: run}
			}
		}
		return p, complete, nil
	}
	listed := make(map[string]store.Object, len(objects))
	for _, o := range objects {
		listed[o.Key] = o
	}
	// the objects repository is listed after the backups: a run writes its objects before its manifest, so every
	// manifest this listing holds finds its objects in the later one
	stored := r.storedObjects(ctx, l)
	sizes := repository.NewSizeIndex(nil, stored)
	for d, backups := range repository.Catalog(objects) {
		if d.Cluster != r.Platform.Cluster {
			continue
		}
		s := pointListing{reader: r, location: l, client: t.Client, bucket: bucket, objects: listed, stored: stored, runs: backups, sizes: sizes}
		if !s.observe(ctx, p, r.last[l.Name+"/"+bucket]) {
			complete = false
		}
	}
	return p, complete, nil
}

// LockReads is how many object locks one bucket's poll reads at once. After a restart the reader knows no lock and reads
// every object's: one request after the other, a large repository's first poll took as many round trips as it holds
// objects.
const LockReads = 16

// lockRead is an object, or one version of it, whose lock a poll has not read before.
type lockRead struct {
	id, key, version string // version "" reads the current object
	dataSet          string
	written          time.Time
}

// readLocks reads the locks of reads, LockReads at a time, keeps each one read and counts it into p: a deviation as wrong,
// a lock it could not read as unread; false when it could not read one.
func (r *Reader) readLocks(ctx context.Context, l Location, client store.Store, bucket string, days int, reads []lockRead, p *bucketPoll) bool {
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
	r.cache.Lock()
	defer r.cache.Unlock()
	for i, read := range reads {
		at := l.Name + "|" + read.dataSet
		if errs[i] != nil {
			r.Log.Warn("lock check failed", "location", l.Name, "bucket", bucket, "error", errs[i].Error())
			complete = false
			p.unread[at]++
			continue
		}
		r.checked[read.id] = kinds[i]
		if kinds[i] != "" {
			r.Log.Warn("object lock is not its repository's", "location", l.Name, "dataSet", read.dataSet, "kind", kinds[i])
			p.wrong[at+"|"+kinds[i]]++
		}
	}
	return complete
}

// readRecord reads a record once and keeps its measurements; nil when it cannot be read or carries no tier (a record
// of the old format), which then has no series.
func (r *Reader) readRecord(ctx context.Context, l Location, client store.Store, bucket, key string) *restoreRecord {
	id := l.Name + "/" + bucket + "/" + key
	if rec, have := r.records[id]; have {
		return rec
	}
	if client == nil {
		return nil // no key for the store (Target.Err): the caller keeps what was served
	}
	data, err := client.Get(ctx, key, "", "", 1<<20)
	if err != nil {
		r.Log.Warn("record read failed", "location", l.Name, "bucket", bucket, "error", err.Error())
		return nil
	}
	var rec restoreRecord
	if err := json.Unmarshal(data, &rec); err != nil || rec.Tier == "" {
		r.records[id] = nil
		return nil
	}
	r.records[id] = &rec
	return &rec
}

// serveRestores replaces the restore series with the newest records' measurements, keyed location|data set|type.
func (r *Reader) serveRestores(restores map[string]*restoreRecord) {
	if r.restoreTime == nil {
		return
	}
	values := map[*metrics.Family]map[string]float64{r.restoreTime: {}, r.restoreAge: {}, r.restorePassed: {}, r.restoreFinished: {}}
	labels := map[string]map[string]string{}
	for k, rec := range restores {
		parts := strings.Split(k, "|")
		labels[k] = map[string]string{"location": parts[0], "dataset": parts[1], "type": parts[2], "tier": rec.Tier}
		values[r.restoreTime][k], values[r.restoreAge][k] = rec.RTOSeconds, rec.DataAgeSeconds
		values[r.restorePassed][k], values[r.restoreFinished][k] = boolValue(rec.Result == "PASS"), float64(rec.Finished.Unix())
	}
	for f, v := range values {
		f.Replace(v, labels)
	}
}

// Unread says of each location that this poll read none of its repositories, as when the reader's key cannot be read:
// every series it measured last stays, and yoink_reader_up turns 0, which a poll that never runs would not do; the
// findings keep what the last poll found and name the locations as unlisted.
func (r *Reader) Unread(locations ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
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
