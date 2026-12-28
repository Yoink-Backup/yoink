// Package copier is the backup platform's copier: it writes every copy of a point that its tier's plan (package
// placement) names beyond the capture copy, unchanged, ciphertext and manifests alike, with an identity of its own
// that no backup job's grant comes from. Each copy reads from the first of its sources that holds the complete point
// and is written with the copier's key of the copy's site. It writes each object with its checksum and
// If-None-Match: * and without lock headers: the store's bucket gives the copy its default COMPLIANCE retention from
// the copier's write, so the copy carries the lock its store requires whatever a worker did to its upload's lock.
// Sending lock headers would rest on the object storage accepting them from a key without a retention right. It never
// deletes and never replaces an object.
//
// A point is copied once its manifest is at a source, which the worker writes last: its other objects first, then each
// object it references into the copy's site's objects store, then its manifest, so a copy counts there only once it is
// complete, as at its source. A manifest whose referenced objects would be unlocked at the copy's site before the
// manifest waits: a later run stores those objects again. No lock is checked or extended: the copier's own write
// starts a copy's lock.
//
// Where a plan declares a preservation class, a pass first makes the preservations people ask for (preserve.go).
//
// A point is copied into a copy only while it is younger than the days the copy's store and the source's store lock
// for (config.Expired, from the run's start, which its key names). Past that, a lifecycle rule may have removed it
// from one store and not yet from the other, and writing it again would lock it for the store's days once more. A
// record is judged so from when its source was written. Preservations are not bound by this.
//
// The copier routes a point by the tier its manifest names; a tier that is gone takes the cluster's default tier, and
// the point counts as unplanned. Copies fail independently: a copy that fails holds back only the copies that read
// from it alone. The records at the capture site go to every record copy of every plan.
package copier

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Copier copies one cluster's points along their plans.
type Copier struct {
	Platform  config.Platform
	Placement placement.Placement
	// Store opens a store with the copier's key of the store's site.
	Store func(site string, st placement.Store) (store.Store, error)
	Log   *slog.Logger
	Now   func() time.Time // nil uses the current time
	// Deadline is when the pass starts no more work (zero: none). Each part of the pass (each plan's copy, the records)
	// gets an equal share of the time left when it starts, so no backlog of one keeps the others from their copies;
	// what a part leaves counts as deferred and the next pass takes it.
	Deadline time.Time
	// CopyWorkers is how many stored objects the copier streams into their copies at once (DefaultCopyWorkers for 0).
	CopyWorkers int
	// API reads the Preservations and records their status, where the placement declares a preservation class; nil makes
	// none.
	API dynamic.Interface
	// Events records finished preservations on their data sets; nil records none.
	Events typedcorev1.EventsGetter
	// Tolerance is how much earlier than its write time plus the class's days a preserved object's lock may end
	// (config.LockTolerance for 0).
	Tolerance time.Duration

	keepSizes bool // the pass works on a preservation, which looks sizes up in the listings
	// requests are the preservations the pass read first, by UID, which alone it works on (nil before)
	requests map[types.UID]bool

	until time.Time   // the current part's share ends
	over  atomic.Bool // the current part's share is spent

	listings  map[string]*listing // store name => its objects, as listed and as the copier wrote them
	unplanned map[string]bool     // manifest keys routed by the default tier in this pass
}

func (c *Copier) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Result counts what one pass did.
type Result struct {
	Copied, Present, Waiting, Failed int
	// Deferred counts the work the pass did not start because its time was spent: the next pass takes it.
	Deferred int
	// Progress counts the objects of preservations that were written or whose lock was read.
	Progress int
	// Unplanned counts the points whose tier is gone, which the copier copied by the default tier's plan.
	Unplanned int
	// Expired counts the points and records a copy lacks and no longer gets, since their retention ran out.
	Expired int
}

func (r *Result) merge(o Result) {
	r.Copied += o.Copied
	r.Present += o.Present
	r.Waiting += o.Waiting
	r.Failed += o.Failed
	r.Deferred += o.Deferred
	r.Unplanned += o.Unplanned
	r.Progress += o.Progress
	r.Expired += o.Expired
}

// Once writes what the plans' copies lack: the preservations people ask for, then every plan's copies in the plan's
// order, then the records.
func (c *Copier) Once(ctx context.Context) (Result, error) {
	c.listings, c.unplanned, c.keepSizes, c.requests = map[string]*listing{}, map[string]bool{}, false, nil
	var total Result
	errs := c.Placement.Errors()
	// the pass's parts: the preservations, whose points near their end, each plan's copies, then the records
	var parts []func() (Result, error)
	if c.preserves() {
		parts = append(parts, func() (Result, error) { return c.preservations(ctx) })
	}
	for _, plan := range c.Placement.Plans() {
		for _, cp := range plan.Copies {
			if cp.Captured() {
				continue
			}
			parts = append(parts, func() (Result, error) {
				began := c.now()
				res, err := c.copyPoints(ctx, plan, cp)
				c.logCopy(plan.Name, cp.Name, cp.Site.Name, res, began)
				return res, err
			})
		}
	}
	parts = append(parts, func() (Result, error) { return c.records(ctx) })
	for _, res := range c.rounds(parts, &errs) {
		total.merge(res)
	}
	total.Unplanned = len(c.unplanned)
	return total, errors.Join(errs...)
}

// rounds runs the pass's parts in order, each with an equal share of the time left when it starts, and then, while
// the pass has time left, the parts that deferred work again, each with its share of what is left: a part that needs
// less than its share leaves the rest to the backlogs. It returns each part's result over its rounds: what it copied
// and failed in all of them, what it found present in its first and what it left in its last. A part that failed
// runs no further round.
func (c *Copier) rounds(parts []func() (Result, error), errs *[]error) []Result {
	results := make([]Result, len(parts))
	pending := make([]int, len(parts))
	for i := range parts {
		pending[i] = i
	}
	for round := 0; len(pending) > 0; round++ {
		var deferred []int
		progress := false
		for n, i := range pending {
			c.share(len(pending) - n)
			res, err := parts[i]()
			*errs = append(*errs, err)
			r := &results[i]
			r.Copied, r.Failed, r.Unplanned = r.Copied+res.Copied, r.Failed+res.Failed, r.Unplanned+res.Unplanned
			r.Waiting, r.Deferred = res.Waiting, res.Deferred
			if round == 0 {
				r.Present, r.Expired = res.Present, res.Expired
			}
			r.Progress += res.Progress
			progress = progress || res.Copied > 0 || res.Progress > 0
			if err == nil && res.Failed == 0 && res.Deferred > 0 {
				deferred = append(deferred, i)
			}
		}
		// another round only while time is left and the last one moved something
		if c.Deadline.IsZero() || !c.now().Before(c.Deadline) || !progress {
			break
		}
		pending = deferred
	}
	return results
}

// logCopy logs what a pass did for one copy at its site, and how long it took since it began.
func (c *Copier) logCopy(plan, copyName, site string, r Result, began time.Time) {
	c.Log.Info("copy", "plan", plan, "copy", copyName, "site", site,
		"copied", r.Copied, "present", r.Present, "waiting", r.Waiting, "failed", r.Failed, "deferred", r.Deferred, "expired", r.Expired,
		"seconds", int(c.now().Sub(began).Seconds()))
}

// listing is one store's objects below the cluster's prefix.
type listing struct {
	mu        sync.Mutex // the object workers' writes
	client    store.Store
	store     placement.Store
	objects   map[string]time.Time            // key => when it was written there
	sizes     map[string]int64                // key => listed size, only where the pass works on a preservation (keepSizes)
	sorted    []string                        // the listed keys, sorted once (below)
	manifests map[string]*repository.Manifest // checked manifests from this store only
}

func (l *listing) has(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.objects[key]
	return ok
}

// add records the copier's write of a key.
func (l *listing) add(key string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.objects[key]; ok {
		return
	}
	l.objects[key] = at
	if l.sorted != nil {
		i, _ := slices.BinarySearch(l.sorted, key)
		l.sorted = slices.Insert(l.sorted, i, key)
	}
}

// below are the keys that start with prefix, sorted: the listing's and the copier's writes since.
func (l *listing) below(prefix string) []string {
	if l.sorted == nil {
		l.sorted = slices.Sorted(maps.Keys(l.objects))
	}
	i, _ := slices.BinarySearch(l.sorted, prefix)
	j := i
	for j < len(l.sorted) && strings.HasPrefix(l.sorted[j], prefix) {
		j++
	}
	return l.sorted[i:j]
}

// list lists a store once per pass, with the copier's key of the site.
func (c *Copier) list(ctx context.Context, site string, st placement.Store) (*listing, error) {
	if l, ok := c.listings[st.Name]; ok {
		return l, nil
	}
	client, err := c.Store(site, st)
	if err != nil {
		return nil, fmt.Errorf("store %s: %w", st.Name, err)
	}
	l, err := newListing(ctx, client, st, c.Platform.Cluster+"/", c.keepSizes)
	if err != nil {
		return nil, err
	}
	c.listings[st.Name] = l
	return l, nil
}

// newListing lists the objects of a store below prefix, with their sizes where asked.
func newListing(ctx context.Context, client store.Store, st placement.Store, prefix string, sizes bool) (*listing, error) {
	objects, err := client.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", st.Bucket, err)
	}
	l := &listing{client: client, store: st, objects: map[string]time.Time{}, manifests: map[string]*repository.Manifest{}}
	for _, o := range objects {
		l.objects[o.Key] = o.LastModified
	}
	if sizes {
		l.sizes = make(map[string]int64, len(objects))
		for _, o := range objects {
			l.sizes[o.Key] = o.Size
		}
	}
	return l, nil
}

// source is a copy a point can be read from.
type source struct {
	copy placement.Copy
	l    *listing
}

// copyPoints writes into one copy every point of its plan that a source holds complete and it lacks.
func (c *Copier) copyPoints(ctx context.Context, plan placement.Plan, cp placement.Copy) (Result, error) {
	dst, err := c.list(ctx, cp.Site.Name, cp.Store)
	if err != nil {
		return Result{Failed: 1}, err
	}
	var sources []source
	var errs []error
	for _, name := range cp.From {
		from, _ := plan.Copy(name)
		l, err := c.list(ctx, from.Site.Name, from.Store)
		if err != nil {
			// a source that cannot be listed holds back only the points no other source holds
			c.Log.Warn("source not listed", "copy", cp.Name, "source", from.Name, "error", err.Error())
			errs = append(errs, err)
			continue
		}
		sources = append(sources, source{from, l})
	}
	// the points the sources hold: their manifests, oldest first, each once
	var manifests []string
	seen := map[string]bool{}
	for _, s := range sources {
		for key := range s.l.objects {
			if strings.HasSuffix(key, "/"+repository.ManifestName) && !seen[key] {
				if _, ok := parseBackupDir(key); ok {
					seen[key] = true
					manifests = append(manifests, key)
				}
			}
		}
	}
	slices.Sort(manifests)
	var res Result
	now := c.now()
	for _, key := range manifests {
		if dst.has(key) {
			res.Present++
			continue
		}
		// before the share's end and any request: a point past its retention is no work left over
		held := retaining(cp, sources, key, now)
		if len(held) == 0 {
			res.Expired++
			continue
		}
		if c.spent() {
			res.Deferred++
			continue
		}
		r, err := c.copyPoint(ctx, plan, cp, dst, held, key)
		res.merge(r)
		if err != nil {
			errs = append(errs, err)
		}
	}
	if res.Failed > 0 {
		errs = append(errs, fmt.Errorf("copy %s of plan %s in %s: %d points not copied", cp.Name, plan.Name, cp.Store.Bucket, res.Failed))
	}
	return res, errors.Join(errs...)
}

// retaining are the sources that hold a point's manifest and from which the copy may still take it (config.Expired).
func retaining(cp placement.Copy, sources []source, key string, now time.Time) []source {
	run, _ := parseBackupDir(key)
	var out []source
	for _, s := range sources {
		if s.l.has(key) && !config.Expired(run.Time, min(cp.Store.Days, s.copy.Store.Days), now) {
			out = append(out, s)
		}
	}
	return out
}

// parseBackupDir reads a manifest's key into its backup's directory: <cluster>/<ns>/<data set>/backups/<date>/<run>/.
func parseBackupDir(key string) (repository.Backup, bool) {
	b := repository.Catalog([]store.Object{{Key: key}})
	for _, backups := range b {
		if len(backups) == 1 {
			return backups[0], true
		}
	}
	return repository.Backup{}, false
}

// copyPoint copies one point from the first of the sources, which all hold its manifest, that holds it complete, if its
// tier's plan is this one. A source
// whose manifest cannot be read is passed over: the point fails only when no source serves it.
func (c *Copier) copyPoint(ctx context.Context, plan placement.Plan, cp placement.Copy, dst *listing, sources []source, key string) (Result, error) {
	dir := strings.TrimSuffix(key, repository.ManifestName)
	var unread []error
	for _, s := range sources {
		m, err := s.l.manifest(ctx, key)
		if err != nil {
			c.Log.Warn("manifest not read", "key", key, "source", s.copy.Name, "error", err.Error())
			unread = append(unread, err)
			continue
		}
		route, fallback, err := c.Placement.PlanOf(m.Tier)
		if err != nil || route.Name != plan.Name {
			// another plan's point, or one whose tier's plan cannot be followed (Placement.Errors names it)
			return Result{}, nil
		}
		if fallback {
			c.unplanned[key] = true
		}
		var complete bool
		for _, p := range m.Payload.Parts {
			if complete = s.l.has(dir + p.Name); !complete {
				break
			}
		}
		if !complete {
			continue // a source that lacks a part: the next one may hold them all
		}
		return c.copyFrom(ctx, cp, dst, s, key, m)
	}
	if len(unread) > 0 {
		return Result{Failed: 1}, errors.Join(unread...)
	}
	// no source holds the point complete yet
	return Result{Waiting: 1}, nil
}

// copyFrom copies one point's objects, then the objects it references, then its manifest.
func (c *Copier) copyFrom(ctx context.Context, cp placement.Copy, dst *listing, s source, key string, m *repository.Manifest) (Result, error) {
	dir := strings.TrimSuffix(key, repository.ManifestName)
	var res Result
	var keys []string
	for _, k := range s.l.below(dir) {
		if k != key && !dst.has(k) {
			keys = append(keys, k)
		}
	}
	if err := c.copyObjects(ctx, s.l, dst, keys); err != nil {
		return Result{Failed: 1}, err
	}
	if len(m.References) != 0 {
		ok, failed, err := c.copyReferences(ctx, cp, s.copy, m)
		if errors.Is(err, errUnlockedFirst) {
			c.Log.Warn("manifest held back", "key", key, "copy", cp.Name, "error", err)
			return Result{Waiting: 1}, nil
		}
		if failed > 0 {
			// the manifest waits for the objects that failed; the others are copied
			return Result{Waiting: 1, Failed: failed}, err
		}
		if err != nil {
			c.Log.Warn("references not copied", "key", key, "copy", cp.Name, "error", err.Error())
			return Result{Failed: 1}, err
		}
		if !ok {
			return Result{Waiting: 1}, nil
		}
	}
	for _, p := range m.Payload.Parts {
		if !dst.has(dir + p.Name) {
			return Result{Waiting: 1}, nil
		}
	}
	data, err := s.l.client.Get(ctx, key, "", "", repository.MaxManifest)
	if err != nil {
		return Result{Failed: 1}, err
	}
	switch err := c.copyObject(ctx, s.l, dst, key, data); {
	case errors.Is(err, errPresent):
		res.Present++
	case err != nil:
		return Result{Failed: 1}, err
	default:
		res.Copied++
	}
	return res, nil
}

var errPresent = errors.New("present")

// copyObjects copies the keys from a source into a store on the object workers and returns the errors of those that
// failed, joined.
func (c *Copier) copyObjects(ctx context.Context, src, dst *listing, keys []string) error {
	errs := make([]error, len(keys))
	each(len(keys), c.copyWorkers(), func(i int) { errs[i] = c.copyObject(ctx, src, dst, keys[i], nil) })
	return errors.Join(errs...)
}

// copyObject writes one object into a store, whose bucket locks it: a given body as it is, else the source's object
// streamed (streamObject). An object the store holds already with the same bytes counts as written, as errPresent for
// a given body, and one with other bytes fails the copy (putOnce).
func (c *Copier) copyObject(ctx context.Context, src, dst *listing, key string, body []byte) error {
	given := body != nil
	if !given {
		switch err := c.streamObject(ctx, src, dst, key); {
		case err == nil:
			return nil
		case store.StatusOf(err) != http.StatusPreconditionFailed:
			c.Log.Warn("copy failed", "store", dst.store.Name, "key", key, "error", err.Error())
			return err
		}
		// written already: whether with the same bytes, the object read whole tells (putOnce)
	}
	if body == nil {
		var err error
		body, err = src.client.Get(ctx, key, "", "", repository.PartSize+1<<20)
		if err != nil {
			c.Log.Warn("read failed", "store", src.store.Name, "key", key, "error", err.Error())
			return err
		}
	}
	before := c.now()
	present, err := putOnce(ctx, dst.client, key, body)
	if err != nil {
		c.Log.Warn("copy failed", "store", dst.store.Name, "key", key, "error", err.Error())
		return err
	}
	if present {
		// written earlier by another pass, with the same bytes: its write, and so its lock's start, is unknown until
		// the next listing
		if given {
			return errPresent
		}
		return nil
	}
	dst.add(key, before)
	return nil
}

// streamObject streams an object from a source into a store without holding it: under the SHA-256 the source stored
// it with, which the store verifies, or, when the source keeps none, one the copier reads the object once more for.
// An object that changed between the two reads fails; one the store holds already answers its 412.
func (c *Copier) streamObject(ctx context.Context, src, dst *listing, key string) error {
	body, size, checksum, err := store.OpenSummed(ctx, src.client, key)
	if err != nil {
		c.Log.Warn("read failed", "store", src.store.Name, "key", key, "error", err.Error())
		return err
	}
	defer body.Close()
	before := c.now()
	if _, err := dst.client.PutStream(ctx, key, body, size, checksum, true); err != nil {
		return err
	}
	dst.add(key, before)
	return nil
}

// manifest reads and checks a manifest in this store once per pass.
func (l *listing) manifest(ctx context.Context, key string) (*repository.Manifest, error) {
	if m, ok := l.manifests[key]; ok {
		return m, nil
	}
	data, err := l.client.Get(ctx, key, "", "", repository.MaxManifest)
	if err != nil {
		return nil, err
	}
	m, err := repository.ReadManifest(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	if want, _ := m.DataSet.BackupDir(m.Run); want != strings.TrimSuffix(key, repository.ManifestName) {
		return nil, fmt.Errorf("%s: manifest outside its data set or run", key)
	}
	l.manifests[key] = m
	return m, nil
}

// records copies the records at the capture site to every record copy of every plan.
func (c *Copier) records(ctx context.Context) (Result, error) {
	type pair struct{ from, to placement.Target }
	var pairs []pair
	seen := map[string]bool{}
	for _, plan := range c.Placement.Plans() {
		from, _ := plan.CapturedRecords(c.Placement.CaptureSite)
		for _, to := range plan.Records {
			if to.Store.Name == from.Store.Name || seen[from.Store.Name+"\x00"+to.Store.Name] {
				continue
			}
			seen[from.Store.Name+"\x00"+to.Store.Name] = true
			pairs = append(pairs, pair{from, to})
		}
	}
	var res Result
	var errs []error
	for _, p := range pairs {
		src, err := c.list(ctx, p.from.Site.Name, p.from.Store)
		if err != nil {
			res.Failed++
			errs = append(errs, err)
			continue
		}
		dst, err := c.list(ctx, p.to.Site.Name, p.to.Store)
		if err != nil {
			res.Failed++
			errs = append(errs, err)
			continue
		}
		days, now := min(p.from.Store.Days, p.to.Store.Days), c.now()
		keys := slices.Sorted(func(yield func(string) bool) {
			for k, written := range src.objects {
				if dst.has(k) {
					continue
				}
				if config.Expired(written, days, now) {
					res.Expired++
					continue
				}
				if !yield(k) {
					return
				}
			}
		})
		if c.spent() {
			res.Deferred += len(keys)
			continue
		}
		errs := make([]error, len(keys))
		each(len(keys), c.copyWorkers(), func(i int) { errs[i] = c.copyObject(ctx, src, dst, keys[i], nil) })
		failed := 0
		for _, err := range errs {
			if err != nil {
				failed++
			}
		}
		res.Copied += len(keys) - failed
		c.Log.Info("records", "site", p.to.Site.Name, "bucket", p.to.Store.Bucket, "copied", len(keys)-failed, "failed", failed)
		if failed > 0 {
			res.Failed += failed
			errs = append(errs, fmt.Errorf("%s: %d records not copied", p.to.Store.Bucket, failed))
		}
	}
	return res, errors.Join(errs...)
}
