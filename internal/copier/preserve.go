package copier

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A preservation (Preservation) is a second, complete copy of one point in a preservation class of its plan, everything
// below <cluster>/<namespace>/<uid>/ of the class's bucket (repository.PreservationPrefix): its record first, then the
// point's objects and the objects it references, and its manifest last. Nothing is written unless one store holds the
// whole point, since every written byte stays locked; what a pass leaves is found in the bucket's listing and written by
// the next. It counts as Preserved only once a fresh listing holds the whole point and the lock of every object of the
// copy, read back, is compliance mode for at least the class's days.

// maxMessage is the length of a status message the CRD takes.
const maxMessage = 1024

// preservation is one request as a pass works on it.
type preservation struct {
	v1alpha2.Preservation
	object *unstructured.Unstructured
	status v1alpha2.PreservationStatus
}

// refusal is why a copy cannot be completed: final, where any other error is retried.
type refusal string

func (r refusal) Error() string { return string(r) }

// pointSource is a place a point can be read from: the listing of its points and of the objects they reference.
type pointSource struct{ points, objects *listing }

// preserves reports whether this pass has preservations to make: the placement declares a class.
func (c *Copier) preserves() bool { return c.API != nil && c.Placement.Preserves() }

func (c *Copier) readPreservations(ctx context.Context) ([]*preservation, error) {
	list, err := c.API.Resource(api.Preservations).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list preservations: %w", err)
	}
	out := make([]*preservation, 0, len(list.Items))
	for i := range list.Items {
		p := &preservation{object: &list.Items[i]}
		if err := kruntime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, &p.Preservation); err != nil {
			return nil, fmt.Errorf("preservation %s/%s: %w", list.Items[i].GetNamespace(), list.Items[i].GetName(), err)
		}
		if p.Preservation.Status != nil {
			p.status = *p.Preservation.Status
		}
		out = append(out, p)
	}
	// the oldest request first, whose point is the nearest to its end
	slices.SortFunc(out, func(a, b *preservation) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name))
	})
	return out, nil
}

// preservations works on every unfinished preservation the pass read the first time: its later rounds judge by the
// listings of then, which need not hold the point of a request made since, so that one is the next pass's. A
// preservation counts as deferred when the pass's share ended before it did.
func (c *Copier) preservations(ctx context.Context) (Result, error) {
	all, err := c.readPreservations(ctx)
	if err != nil {
		return Result{Failed: 1}, err
	}
	if c.requests == nil {
		c.requests = make(map[types.UID]bool, len(all))
		for _, p := range all {
			c.requests[p.UID] = true
		}
	}
	var res Result
	var errs []error
	for _, p := range all {
		if !c.requests[p.UID] || api.PreservationFinished(p.status.Phase) {
			continue
		}
		// before the pass lists any store: preservations are its first part
		c.keepSizes = true
		if c.spent() {
			res.Deferred++
			continue
		}
		before := p.status.DeepCopy()
		r, err := c.preserve(ctx, p, all)
		res.merge(r)
		var final refusal
		switch {
		case errors.As(err, &final):
			// nothing written is no promise broken
			p.status.Phase = api.PreservationRefused
			if p.status.Bucket != "" {
				p.status.Phase = api.PreservationNotPreserved
			}
			p.status.Message, p.status.Until, p.status.LockCheck = string(final), "", nil
		case err != nil:
			p.status.Phase, p.status.Message = api.PreservationCopying, err.Error()
			res.Failed++
			errs = append(errs, fmt.Errorf("preservation %s/%s: %w", p.Namespace, p.Name, err))
		}
		if len(p.status.Message) > maxMessage {
			p.status.Message = strings.ToValidUTF8(p.status.Message[:maxMessage], "")
		}
		if reflect.DeepEqual(before, &p.status) {
			continue
		}
		c.Log.Info("preservation", "namespace", p.Namespace, "name", p.Name, "phase", p.status.Phase, "message", p.status.Message)
		if err := c.saveStatus(ctx, p); err != nil {
			errs = append(errs, err)
			continue
		}
		c.recordEvent(ctx, p)
	}
	return res, errors.Join(errs...)
}

func (c *Copier) saveStatus(ctx context.Context, p *preservation) error {
	status, err := kruntime.DefaultUnstructuredConverter.ToUnstructured(&p.status)
	if err != nil {
		return err
	}
	p.object.Object["status"] = status
	if _, err := c.API.Resource(api.Preservations).Namespace(p.Namespace).UpdateStatus(ctx, p.object, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("status of preservation %s/%s: %w", p.Namespace, p.Name, err)
	}
	return nil
}

// recordEvent records a finished preservation on its data set. The record of it is the preservation and its copy: an
// Event that cannot be sent is only logged.
func (c *Copier) recordEvent(ctx context.Context, p *preservation) {
	if c.Events == nil || !api.PreservationFinished(p.status.Phase) {
		return
	}
	kind, message := corev1.EventTypeWarning, p.status.Message
	if p.status.Phase == api.PreservationPreserved {
		kind, message = corev1.EventTypeNormal, "locked until "+p.status.Until
	}
	now := metav1.NewTime(c.now())
	// sent at once, not through a recorder's queue, which the end of the copier's Job would drop
	_, err := c.Events.Events(p.Namespace).Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{GenerateName: p.Spec.DataSetRef.Name + ".", Namespace: p.Namespace},
		InvolvedObject: corev1.ObjectReference{APIVersion: api.Group + "/" + api.Version, Kind: "DataSet", Namespace: p.Namespace, Name: p.Spec.DataSetRef.Name},
		Type:           kind, Reason: p.status.Phase, Source: corev1.EventSource{Component: "backup-copier"},
		Message:        fmt.Sprintf("preservation %s of point %s for %s: %s", p.Name, p.Spec.Point, p.Spec.RequestedBy, message),
		FirstTimestamp: now, LastTimestamp: now, Count: 1,
	}, metav1.CreateOptions{})
	if err != nil {
		c.Log.Warn("event not recorded", "namespace", p.Namespace, "name", p.Name, "error", err.Error())
	}
}

// preserve writes what a preservation lacks and then checks its copy, setting its status. A refusal is final; any other
// error is retried by the next pass.
func (c *Copier) preserve(ctx context.Context, p *preservation, all []*preservation) (Result, error) {
	ds := repository.DataSet{Cluster: c.Platform.Cluster, Namespace: p.Namespace, Name: p.Spec.DataSetRef.Name}
	if err := ds.Validate(); err != nil {
		return Result{}, refusal(err.Error())
	}
	class := string(p.Spec.Class)
	// what is written already, which the bucket tells and not the status, which a pass that was ended never saved
	target, dst, err := c.begun(ctx, p, class)
	if err != nil {
		return Result{}, err
	}
	if dst != nil {
		p.status.Bucket = target.Store.Region + "/" + target.Store.Bucket
	}
	sources, unlisted := c.pointSources(ctx, p, all)
	if dst != nil {
		sources = append([]pointSource{{dst, dst}}, sources...)
	}
	m, data, err := findPoint(ctx, ds, p.Spec.Point, p.status.Run, sources)
	switch {
	case err != nil:
		return Result{}, err
	case m == nil && unlisted != nil:
		return Result{}, unlisted
	case m == nil:
		return Result{}, refusal("no store of the cluster holds the point " + p.Spec.Point + " of " + ds.Namespace + "/" + ds.Name)
	}
	p.status.Run = m.Run
	if _, chained := repository.ChainOf(m); chained {
		return Result{}, refusal("the point continues a chain of points, whose restore needs the earlier ones: a single point of a chain cannot be preserved")
	}
	if dst == nil {
		plan, _, err := c.Placement.PlanOf(m.Tier)
		if err != nil {
			return Result{}, err
		}
		declared, ok := plan.PreservationClass(class)
		if !ok {
			return Result{}, refusal(fmt.Sprintf("plan %s of the point's tier %s declares no preservation class %s", plan.Name, m.Tier, class))
		}
		if declared.Err != nil {
			return Result{}, fmt.Errorf("preservation class %s: %w", class, declared.Err)
		}
		target = declared.Target
		if dst, err = c.preservationListing(ctx, p, target); err != nil {
			return Result{}, err
		}
	}
	dir, err := ds.BackupDir(m.Run)
	if err != nil {
		return Result{}, err
	}
	var res Result
	// the manifest is written last: a copy that lists it was once whole
	whole := false
	if dst.has(dir + repository.ManifestName) {
		if whole, err = holds(ctx, pointSource{dst, dst}, m, dir, sources); err != nil {
			return res, err
		}
	}
	if !whole {
		from, err := wholeSource(ctx, m, dir, sources)
		if err != nil {
			return res, err
		}
		if from == nil {
			if unlisted != nil {
				return res, unlisted
			}
			return res, refusal("no store holds the whole point: every part its manifest names and every object it references")
		}
		written, left, err := c.writePreservation(ctx, p, m, data, *from, dst)
		res.Progress += written
		if written > 0 {
			p.status.Bucket = target.Store.Region + "/" + target.Store.Bucket
		}
		if err != nil {
			return res, err
		}
		if left > 0 {
			res.Deferred = 1
			p.status.Phase, p.status.Message = api.PreservationCopying, fmt.Sprintf("copying: %d objects left for the next passes", left)
			return res, nil
		}
	}
	// a fresh listing, never the copier's own account of what it wrote
	if dst, err = c.preservationListing(ctx, p, target); err != nil {
		return res, err
	}
	if whole, err = holds(ctx, pointSource{dst, dst}, m, dir, sources); err != nil {
		return res, err
	}
	if !whole || !dst.has(dir+repository.ManifestName) {
		return res, errors.New("the preservation bucket does not list the whole copy")
	}
	checked, err := c.checkLocks(ctx, p, target.Store, dst)
	res.merge(checked)
	return res, err
}

// begun finds the copy a preservation has written to already, in a class of its name of any plan.
func (c *Copier) begun(ctx context.Context, p *preservation, class string) (placement.Target, *listing, error) {
	for _, plan := range c.Placement.Plans() {
		declared, ok := plan.PreservationClass(class)
		if !ok || declared.Err != nil {
			continue
		}
		l, err := c.preservationListing(ctx, p, declared.Target)
		if err != nil {
			return placement.Target{}, nil, err
		}
		if len(l.objects) > 0 {
			return declared.Target, l, nil
		}
	}
	return placement.Target{}, nil, nil
}

// preservationListing lists a preservation's part of its class's bucket, with keys as the repositories have them.
func (c *Copier) preservationListing(ctx context.Context, p *preservation, t placement.Target) (*listing, error) {
	client, err := c.Store(t.Site.Name, t.Store)
	if err != nil {
		return nil, fmt.Errorf("store %s: %w", t.Store.Name, err)
	}
	below := store.Below(client, repository.PreservationPrefix(c.Platform.Cluster, p.Namespace, string(p.UID)))
	return newListing(ctx, below, t.Store, "", true)
}

// pointSources are the places the point may be read from: every copy of every plan, and the other preservations of the
// point that are Preserved. The error says that one of them could not be listed.
func (c *Copier) pointSources(ctx context.Context, p *preservation, all []*preservation) ([]pointSource, error) {
	var sources []pointSource
	var unlisted []error
	seen := map[string]bool{}
	for _, plan := range c.Placement.Plans() {
		for _, cp := range plan.Copies {
			if seen[cp.Store.Name] {
				continue
			}
			seen[cp.Store.Name] = true
			points, err := c.list(ctx, cp.Site.Name, cp.Store)
			if err != nil {
				unlisted = append(unlisted, err)
				continue
			}
			s := pointSource{points: points}
			if cp.Site.Objects.Bucket != "" {
				if s.objects, err = c.list(ctx, cp.Site.Name, cp.Site.Objects); err != nil {
					unlisted = append(unlisted, err)
					continue
				}
			}
			sources = append(sources, s)
		}
	}
	for _, o := range all {
		if o.status.Phase != api.PreservationPreserved || o.Namespace != p.Namespace || o.Spec.DataSetRef != p.Spec.DataSetRef || o.Spec.Point != p.Spec.Point {
			continue
		}
		_, l, err := c.begun(ctx, o, string(o.Spec.Class))
		if err != nil {
			unlisted = append(unlisted, err)
		} else if l != nil {
			sources = append(sources, pointSource{l, l})
		}
	}
	return sources, errors.Join(unlisted...)
}

// findPoint reads the manifest whose digest is the point's ID, of the run when it is known, else of every run of the
// data set, newest first; nil when no source holds it.
func findPoint(ctx context.Context, ds repository.DataSet, point, run string, sources []pointSource) (*repository.Manifest, []byte, error) {
	var keys []string
	if run != "" {
		dir, err := ds.BackupDir(run)
		if err != nil {
			return nil, nil, err
		}
		keys = []string{dir + repository.ManifestName}
	} else {
		seen := map[string]bool{}
		for _, s := range sources {
			for _, key := range s.points.below(ds.Prefix() + "backups/") {
				if !seen[key] && strings.HasSuffix(key, "/"+repository.ManifestName) {
					seen[key] = true
					keys = append(keys, key)
				}
			}
		}
		slices.Sort(keys)
		slices.Reverse(keys)
	}
	var unread error
	for _, key := range keys {
		for _, s := range sources {
			if !s.points.has(key) {
				continue
			}
			data, err := s.points.client.Get(ctx, key, "", "", repository.MaxManifest)
			if err != nil {
				unread = err
				continue
			}
			if repository.PointID(data) != point {
				break
			}
			m, err := repository.ReadManifest(data)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", key, err)
			}
			if want, _ := m.DataSet.BackupDir(m.Run); m.DataSet != ds || want+repository.ManifestName != key {
				return nil, nil, fmt.Errorf("%s: manifest outside its data set or run", key)
			}
			return m, data, nil
		}
	}
	return nil, nil, unread
}

// holds reports whether a source's listings hold the whole point (repository.CopyState). The part counts an older
// manifest does not record come from the other manifests of the sources and, for a copy that lists its manifest, which
// was written after all of them, from its own listing.
func holds(ctx context.Context, s pointSource, m *repository.Manifest, dir string, sources []pointSource) (bool, error) {
	// what CopyState looks up: the point's parts and the parts of the objects it references, not the whole repository
	parts := make(map[string]store.Object, len(m.Payload.Parts))
	for _, p := range m.Payload.Parts {
		if size, ok := s.points.sizes[dir+p.Name]; ok {
			parts[dir+p.Name] = store.Object{Size: size}
		}
	}
	var stored repository.Sizes
	if s.objects != nil {
		stored = repository.Sizes{}
		for _, id := range m.References {
			for _, key := range objectKeys(s.objects, m.DataSet, id) {
				stored[key] = s.objects.sizes[key]
			}
		}
	}
	known := func() (map[string]int, error) {
		counts := map[string]int{}
		for _, other := range sources {
			found, err := other.points.referenceCounts(ctx, m.DataSet)
			if err != nil {
				return nil, err
			}
			for id, n := range found {
				counts[id] = n
			}
		}
		if s.points == s.objects && s.points.has(dir+repository.ManifestName) {
			for _, id := range m.References {
				if counts[id] == 0 {
					counts[id] = len(objectKeys(s.objects, m.DataSet, id))
				}
			}
		}
		return counts, nil
	}
	state, err := repository.CopyState(m, dir, parts, stored, known)
	if state == repository.CopyUnverified && err != nil {
		return false, err
	}
	return state == repository.CopyVisible, nil
}

func wholeSource(ctx context.Context, m *repository.Manifest, dir string, sources []pointSource) (*pointSource, error) {
	for _, s := range sources {
		if !s.points.has(dir+repository.ManifestName) || (len(m.References) > 0 && s.objects == nil) {
			continue
		}
		whole, err := holds(ctx, s, m, dir, sources)
		if err != nil {
			return nil, err
		}
		if whole {
			return &s, nil
		}
	}
	return nil, nil
}

func objectKeys(l *listing, ds repository.DataSet, id string) []string {
	var keys []string
	for _, key := range l.below(ds.Prefix() + "objects/" + id + "/") {
		if repository.IsObjectKey(key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// writePreservation writes what the copy lacks, its record first and its manifest last, while the pass's share lasts. It
// answers how many objects it wrote and how many it left.
func (c *Copier) writePreservation(ctx context.Context, p *preservation, m *repository.Manifest, manifest []byte, from pointSource, dst *listing) (written, left int, err error) {
	if !dst.has(repository.PreservationRecordName) {
		record, err := json.MarshalIndent(repository.PreservationRecord{Cluster: c.Platform.Cluster, Namespace: p.Namespace,
			Name: p.Name, UID: string(p.UID), DataSet: p.Spec.DataSetRef.Name, Point: p.Spec.Point, Run: m.Run,
			Class: string(p.Spec.Class), Reason: p.Spec.Reason, RequestedBy: p.Spec.RequestedBy, Created: p.CreationTimestamp.UTC()}, "", " ")
		if err != nil {
			return 0, 0, err
		}
		if _, err := putOnce(ctx, dst.client, repository.PreservationRecordName, record); err != nil {
			return 0, 0, err
		}
		dst.add(repository.PreservationRecordName, c.now())
		written++
	}
	dir, err := m.DataSet.BackupDir(m.Run)
	if err != nil {
		return written, 0, err
	}
	type object struct {
		from *listing
		key  string
	}
	var missing []object
	for _, key := range from.points.below(dir) {
		if key != dir+repository.ManifestName && !dst.has(key) {
			missing = append(missing, object{from.points, key})
		}
	}
	for _, id := range m.References {
		for _, key := range objectKeys(from.objects, m.DataSet, id) {
			if !dst.has(key) {
				missing = append(missing, object{from.objects, key})
			}
		}
	}
	errs := make([]error, len(missing))
	var done, skipped atomic.Int64
	each(len(missing), c.copyWorkers(), func(i int) {
		if c.spent() {
			skipped.Add(1)
			return
		}
		if errs[i] = c.copyObject(ctx, missing[i].from, dst, missing[i].key, nil); errs[i] == nil {
			done.Add(1)
		}
	})
	written += int(done.Load())
	if err := errors.Join(errs...); err != nil {
		return written, int(skipped.Load()), err
	}
	if left := int(skipped.Load()); left > 0 {
		return written, left + 1, nil // and the manifest
	}
	switch err := c.copyObject(ctx, from.points, dst, dir+repository.ManifestName, manifest); {
	case errors.Is(err, errPresent):
	case err != nil:
		return written, 1, err
	default:
		written++
	}
	return written, 0, nil
}

// lockRead is the lock read back of one object.
type lockRead struct {
	done bool
	info store.Info
	err  error
}

// checkLocks reads back the lock of every object of a copy, in the order of their keys, from where the last pass left
// it, and sets the copy Preserved once every one holds. One that cannot be read, or an object without a lock, leaves the
// copy unfinished; a lock too short or of another mode ends it.
func (c *Copier) checkLocks(ctx context.Context, p *preservation, st placement.Store, dst *listing) (Result, error) {
	keys := dst.below("")
	var through string
	var until time.Time
	if check := p.status.LockCheck; check != nil {
		through = check.Through
		if t, err := time.Parse(time.RFC3339, check.Until); err == nil {
			until = t
		}
	}
	start, found := slices.BinarySearch(keys, through)
	if found {
		start++
	}
	rest := keys[start:]
	reads := make([]lockRead, len(rest))
	var stop atomic.Bool
	each(len(rest), c.copyWorkers(), func(i int) {
		if stop.Load() || c.spent() {
			return
		}
		info, err := dst.client.Head(ctx, rest[i], "")
		reads[i] = lockRead{done: true, info: info, err: err}
		if err != nil || info.Lock.Mode != store.Compliance {
			stop.Store(true)
		}
	})
	var res Result
	for i, r := range reads {
		key := rest[i]
		if !r.done {
			break
		}
		if r.err != nil {
			return res, fmt.Errorf("the lock of %s could not be read: %w", key, r.err)
		}
		if r.info.Lock.Mode == "" {
			return res, fmt.Errorf("%s has no lock that can be read: the bucket has no default retention, or the copier's key may not read it", key)
		}
		want := config.RetainUntil(dst.objects[key], st.Days)
		if r.info.Lock.Mode != store.Compliance || r.info.Lock.Until.Before(want.Add(-cmp.Or(c.Tolerance, config.LockTolerance))) {
			return res, refusal(fmt.Sprintf("%s is locked until %s in mode %s, not in compliance mode until %s as the class's %d days require",
				key, r.info.Lock.Until.UTC().Format(time.RFC3339), r.info.Lock.Mode, want.Format(time.RFC3339), st.Days))
		}
		if until.IsZero() || r.info.Lock.Until.Before(until) {
			until = r.info.Lock.Until
		}
		res.Progress++
		p.status.LockCheck = &v1alpha2.PreservationLockCheck{Through: key, Until: until.UTC().Format(time.RFC3339)}
	}
	if start+res.Progress < len(keys) {
		res.Deferred = 1
		p.status.Phase, p.status.Message = api.PreservationCopying, fmt.Sprintf("checking locks: %d of %d objects read", start+res.Progress, len(keys))
		return res, nil
	}
	p.status.Phase, p.status.Message, p.status.LockCheck = api.PreservationPreserved, "", nil
	p.status.Until = until.UTC().Format(time.RFC3339)
	p.status.Objects, p.status.Bytes = int64(len(keys)), 0
	for _, size := range dst.sizes {
		p.status.Bytes = store.AddBytes(p.status.Bytes, size)
	}
	return res, nil
}
