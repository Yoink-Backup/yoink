package reader

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Preserved copies (Preservation) are measured apart from the repositories: nothing of them counts toward a data set's
// age, copies, sizes or findings. Where a plan declares a preservation class, each poll lists the Preservations and, of
// each copy that is Preserved and whose status.until is not reached, lists what the copy's prefix holds and reads the lock
// of every object it has not read before. The promise judged is the status's: at least status.objects objects of
// status.bytes, each locked in compliance mode until status.until.
//
// A poll does this last, after everything of the repositories is served, and for at most Reader.PreservationBudget: a
// large copy or a bucket that hangs must not delay the ages and findings a missing backup is paged from. What it has read
// by then is kept, and the copy tried longest ago comes first, so that the next polls go on from there and one copy that
// takes all the time does not keep the others from their turn.

// preservationSeries are the series of the preservations.
type preservationSeries struct {
	failed, since, complete, wrong, measured, listed *metrics.Family
}

func (s *preservationSeries) register(reg *metrics.Registry) {
	s.failed = reg.New("yoink_preservation_failed", "gauge", "1 for a preservation that ended Refused or NotPreserved (phase), until it is deleted.")
	s.since = reg.New("yoink_preservation_copying_since_timestamp_seconds", "gauge", "When a preservation that is not finished yet was requested.")
	s.complete = reg.New("yoink_preservation_complete", "gauge", "Whether a preserved copy holds as many objects and bytes as when it was Preserved (1) or fewer (0), until status.until.")
	s.wrong = reg.New("yoink_preservation_lock_wrong", "gauge", "Objects of a preserved copy whose lock is not compliance mode until status.until.")
	s.measured = reg.New("yoink_preservation_measured_timestamp_seconds", "gauge", "When a preserved copy was last listed and every one of its locks known; the reader's first sight of it before that.")
	s.listed = reg.New("yoink_preservations_listed_timestamp_seconds", "gauge", "When the Preservations were last listed; the reader's first try before that.")
}

// preservedCopy is what the reader knows of one Preserved preservation's copy.
type preservedCopy struct {
	measured time.Time
	tried    uint64          // when it was last measured or tried to, in preservationState.turn's order
	listed   bool            // complete and wrong are of a listing
	complete bool            //
	wrong    int             // the listed objects whose lock is wrong
	locks    map[lockID]bool // whether the lock of each listed object read so far is wrong
}

type preservationState struct {
	items  []v1alpha2.Preservation // the last list
	listed time.Time
	copies map[string]*preservedCopy // by UID
	turn   uint64
}

// pollPreservations measures the preservations and serves their series. A failed list keeps the last one's series and
// measures nothing, so that their times age.
func (r *Reader) pollPreservations(ctx context.Context) {
	series := &r.preservationSeries
	if series.listed == nil {
		return
	}
	if r.PreservationAPI == nil || !r.Placement.Preserves() {
		r.preservations = preservationState{}
		for _, f := range []*metrics.Family{series.failed, series.since, series.complete, series.wrong, series.measured, series.listed} {
			f.Replace(nil, nil)
		}
		return
	}
	s := &r.preservations
	if s.copies == nil {
		s.copies, s.listed = map[string]*preservedCopy{}, r.Now()
	}
	if r.PreservationBudget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.PreservationBudget)
		defer cancel()
	}
	items, err := r.listPreservations(ctx)
	if err != nil {
		r.Log.Warn("list preservations failed", "error", err.Error())
	} else {
		s.items, s.listed = items, r.Now()
	}
	failed, since, complete, wrong, measured := map[string]float64{}, map[string]float64{}, map[string]float64{}, map[string]float64{}, map[string]float64{}
	labels, failedLabels := map[string]map[string]string{}, map[string]map[string]string{}
	held := map[string]bool{}
	type due struct {
		k      string
		p      *v1alpha2.Preservation
		status v1alpha2.PreservationStatus
		until  time.Time
		c      *preservedCopy
	}
	var copies []due
	for i := range s.items {
		p := &s.items[i]
		k := p.Namespace + "/" + p.Name
		labels[k] = map[string]string{"namespace": p.Namespace, "preservation": p.Name, "dataset": p.Spec.DataSetRef.Name}
		var status v1alpha2.PreservationStatus
		if p.Status != nil {
			status = *p.Status
		}
		switch status.Phase {
		case api.PreservationRefused, api.PreservationNotPreserved:
			failed[k] = 1
			failedLabels[k] = map[string]string{"namespace": p.Namespace, "preservation": p.Name, "dataset": p.Spec.DataSetRef.Name, "phase": string(status.Phase)}
		case api.PreservationPreserved:
			until, parseErr := time.Parse(time.RFC3339, status.Until)
			// after its promise the copy expires, which is no finding
			if parseErr == nil && !r.Now().Before(until) {
				continue
			}
			held[string(p.UID)] = true
			c := s.copies[string(p.UID)]
			if c == nil {
				c = &preservedCopy{measured: r.Now(), locks: map[lockID]bool{}}
				s.copies[string(p.UID)] = c
			}
			if parseErr != nil {
				until = time.Time{}
			}
			copies = append(copies, due{k, p, status, until, c})
		default:
			since[k] = float64(p.CreationTimestamp.Unix())
		}
	}
	slices.SortStableFunc(copies, func(a, b due) int { return cmp.Compare(a.c.tried, b.c.tried) })
	for _, d := range copies {
		// a copy whose turn does not come keeps its place for the next poll
		if err == nil && !d.until.IsZero() && ctx.Err() == nil {
			s.turn++
			d.c.tried = s.turn
			r.measureCopy(ctx, d.p, d.status, d.until, d.c)
		}
		measured[d.k] = float64(d.c.measured.Unix())
		if d.c.listed {
			complete[d.k], wrong[d.k] = boolValue(d.c.complete), float64(d.c.wrong)
		}
	}
	for uid := range s.copies {
		if !held[uid] {
			delete(s.copies, uid)
		}
	}
	series.failed.Replace(failed, failedLabels)
	series.since.Replace(since, labels)
	series.complete.Replace(complete, labels)
	series.wrong.Replace(wrong, labels)
	series.measured.Replace(measured, labels)
	series.listed.Set(nil, float64(s.listed.Unix()))
}

func (r *Reader) listPreservations(ctx context.Context) ([]v1alpha2.Preservation, error) {
	list, err := r.PreservationAPI.Resource(api.Preservations).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]v1alpha2.Preservation, len(list.Items))
	for i := range list.Items {
		if err := kruntime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// preservationStore is the store of the preservation class whose bucket a status names, "<region>/<bucket>".
func (r *Reader) preservationStore(bucket string) (placement.Target, bool) {
	for _, plan := range r.Placement.Plans() {
		for _, class := range plan.Preservation {
			if class.Err == nil && class.Store.Region+"/"+class.Store.Bucket == bucket {
				return class.Target, true
			}
		}
	}
	return placement.Target{}, false
}

// measureCopy lists a Preserved preservation's copy and reads the locks it has not read. What cannot be listed or read
// leaves c.measured where it was.
func (r *Reader) measureCopy(ctx context.Context, p *v1alpha2.Preservation, status v1alpha2.PreservationStatus, until time.Time, c *preservedCopy) {
	warn := func(msg string, err any) {
		r.Log.Warn(msg, "namespace", p.Namespace, "preservation", p.Name, "error", err)
	}
	target, ok := r.preservationStore(status.Bucket)
	if !ok {
		warn("preserved copy not measured", "no preservation class names its bucket "+status.Bucket)
		return
	}
	client, err := r.Open(target.Site.Name, target.Store)
	if err != nil {
		warn("preserved copy not measured", err.Error())
		return
	}
	client = store.Below(client, repository.PreservationPrefix(r.Platform.Cluster, p.Namespace, string(p.UID)))
	objects, err := client.List(ctx, "")
	if err != nil {
		warn("list failed", err.Error())
		return
	}
	var bytes int64
	locks := make(map[lockID]bool, len(objects))
	type unread struct {
		id  lockID
		key string
	}
	var reads []unread
	for _, o := range objects {
		bytes = store.AddBytes(bytes, o.Size)
		// a key written again is another object, whose lock is its own
		id := lockOf(o.Key + "\x00" + o.LastModified.UTC().Format(time.RFC3339Nano))
		if wrong, done := c.locks[id]; done {
			locks[id] = wrong
		} else {
			reads = append(reads, unread{id, o.Key})
		}
	}
	infos, errs := make([]store.Info, len(reads)), make([]error, len(reads))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(LockReads, len(reads)) {
		wg.Go(func() {
			for i := range next {
				infos[i], errs[i] = client.Head(ctx, reads[i].key, "")
			}
		})
	}
	for i := range reads {
		// what the budget leaves unread stays unread, and the next poll goes on there
		if ctx.Err() != nil {
			break
		}
		next <- i
	}
	close(next)
	wg.Wait()
	all := true
	for i, read := range reads {
		// a key that may not read retention gets no lock at all, which says nothing about the object's
		if errs[i] != nil || infos[i].Lock.Mode == "" {
			if all {
				var why any = "the answer carries no lock: the key may not read retention, or the object has none"
				if ctx.Err() != nil {
					why = "the poll's budget for preserved copies ran out"
				} else if errs[i] != nil {
					why = errs[i].Error()
				}
				warn("lock check failed", why)
			}
			all = false
			continue
		}
		kind := Judge(infos[i].Lock, until, 0, r.Tolerance)
		locks[read.id] = kind == "shorter" || kind == "mode"
	}
	c.locks, c.listed, c.wrong = locks, true, 0
	for _, wrong := range locks {
		if wrong {
			c.wrong++
		}
	}
	c.complete = int64(len(objects)) >= status.Objects && bytes >= status.Bytes
	if all {
		c.measured = r.Now()
	}
}
