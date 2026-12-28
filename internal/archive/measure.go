package archive

// The states and sizes of a data set's copies, from the listings of its repositories and its manifests. An archive
// server answers from a small, fixed amount of memory however many objects its repositories hold, so a listing is
// walked and never kept whole, a manifest is dropped as soon as it is measured, and one data set at a time is in
// memory, across every request.

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sync/semaphore"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// manifestBudget bounds the bytes of the manifests read at once; a larger manifest is read alone.
const manifestBudget = 8 << 20

// a manifest this large references some tens of thousands of objects: their listing is worth dividing
const shardedManifest = 1 << 20

// openRepository is a repository with its stores, opened for one scan.
type openRepository struct {
	repo    Repository
	client  store.Store
	objects store.Store // the region's objects repository, nil when it has none
}

func (p *Points) open() ([]openRepository, error) {
	out := make([]openRepository, len(p.Repositories))
	for i, repo := range p.Repositories {
		client, err := p.Open(repo.Site, repo.Bucket)
		if err != nil {
			return nil, err
		}
		out[i] = openRepository{repo: repo, client: client}
		if repo.Objects != "" {
			if out[i].objects, err = p.Open(repo.Site, repo.Objects); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// listedRun is what one points repository holds of a run.
type listedRun struct {
	dir      string
	bytes    int64     // of all its objects
	manifest int64     // the manifest's size
	complete bool      // it has a manifest
	parts    []runPart // its sealed parts
}

type runPart struct {
	name string // below the run's directory
	size int64
}

// dataSetRuns are a data set's runs by run ID, each by repository in Repositories' order, nil where one lacks it.
type dataSetRuns map[string][]*listedRun

// runs walks every points repository under prefix into the runs that have a manifest.
func (p *Points) runs(ctx context.Context, repos []openRepository, prefix string) (map[repository.DataSet]dataSetRuns, error) {
	sets := map[repository.DataSet]dataSetRuns{}
	names := map[string]string{} // every run names its parts alike
	for i, r := range repos {
		err := store.Walk(ctx, r.client, prefix, func(o store.Object) error {
			b, name, ok := repository.ParseRunKey(o.Key)
			if !ok || b.DataSet.Cluster != p.Cluster {
				return nil
			}
			runs := sets[b.DataSet]
			if runs == nil {
				// the parsed names are slices of the key, which is not kept
				d := repository.DataSet{Cluster: p.Cluster, Namespace: strings.Clone(b.DataSet.Namespace), Name: strings.Clone(b.DataSet.Name)}
				runs = dataSetRuns{}
				sets[d] = runs
			}
			copies := runs[b.Run]
			if copies == nil {
				copies = make([]*listedRun, len(repos))
				runs[strings.Clone(b.Run)] = copies
			}
			run := copies[i]
			if run == nil {
				run = &listedRun{dir: b.Dir}
				copies[i] = run
			}
			run.bytes = store.AddBytes(run.bytes, o.Size)
			switch {
			case name == repository.ManifestName:
				run.complete, run.manifest = true, o.Size
			case strings.HasPrefix(name, "data/"):
				kept, ok := names[name]
				if !ok {
					kept = strings.Clone(name)
					names[kept] = kept
				}
				run.parts = append(run.parts, runPart{name: kept, size: o.Size})
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("list the repository %s in %s: %w", r.repo.Bucket, r.repo.Site, err)
		}
	}
	for d, runs := range sets {
		maps.DeleteFunc(runs, func(_ string, copies []*listedRun) bool {
			for i, run := range copies {
				if run != nil && !run.complete {
					copies[i] = nil
				}
			}
			return !slices.ContainsFunc(copies, func(run *listedRun) bool { return run != nil })
		})
		if len(runs) == 0 {
			delete(sets, d)
		}
	}
	return sets, nil
}

// foundPoint is a measured point and where the rest of it is read from: each copy's repository and directory, and the
// copy whose manifest gave the facts (facts nil when none could be read).
type foundPoint struct {
	point     RecoveryPoint
	repo      []int
	dir       []string
	facts     *manifestFacts
	factsRepo int
	factsDir  string
}

// manifestFacts is what a point keeps of its manifest.
type manifestFacts struct {
	id, kind, tier, program, digest, madeBy, catalog, evidence string

	size, dataBytes   int64
	started, finished metav1.Time
}

func factsOf(raw []byte, m *repository.Manifest) *manifestFacts {
	f := &manifestFacts{
		id: repository.PointID(raw), kind: m.Kind, tier: m.Tier, program: m.Program, size: m.Payload.Size, dataBytes: m.DataBytes(),
		madeBy: m.Checks["backup"], catalog: m.Checks["catalog"], evidence: m.Checks["evidence"],
		started: metav1.Time{Time: m.Started.UTC()}, finished: metav1.Time{Time: m.Finished.UTC()},
	}
	if sum, err := base64.StdEncoding.DecodeString(m.Payload.SHA256); err == nil && len(sum) > 0 {
		f.digest = "sha256:" + hex.EncodeToString(sum)
	}
	return f
}

// measuredCopy is a copy as its repository's listings and manifest show it.
type measuredCopy struct {
	copy    PointCopy
	facts   *manifestFacts
	ordinal int // among the manifests counted against the objects repository, when the copy has a size
}

// measure reads the manifests of a data set and returns its points that want takes. Every manifest is read, so that a
// copy's unique bytes leave out every object another point shares.
func (p *Points) measure(ctx context.Context, repos []openRepository, d repository.DataSet, runs dataSetRuns, want func(repository.Backup) bool) ([]*foundPoint, error) {
	wanted := map[string]bool{}
	for run := range runs {
		wanted[run] = want == nil || want(repository.Backup{DataSet: d, Run: run})
	}
	if !slices.Contains(slices.Collect(maps.Values(wanted)), true) {
		return nil, nil
	}
	release, err := p.turn(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	ids := slices.Sorted(maps.Keys(runs))
	copies := make([]map[string]*measuredCopy, len(repos))
	for i, r := range repos {
		if copies[i], err = measureCopies(ctx, r, i, d, runs, ids, wanted); err != nil {
			return nil, err
		}
	}
	var out []*foundPoint
	for _, run := range ids {
		if !wanted[run] {
			continue
		}
		f := &foundPoint{}
		point := &f.point
		point.Namespace, point.Name, point.Spec.Run, point.Spec.DataSet.Name = d.Namespace, PointName(d.Name, run), run, d.Name
		point.Labels = map[string]string{LabelDataSet: d.Name}
		for i, listed := range runs[run] {
			if listed == nil {
				continue
			}
			c := copies[i][run]
			point.Spec.Copies = append(point.Spec.Copies, c.copy)
			if c.copy.Size != nil {
				point.Spec.StoredBytes = store.AddBytes(point.Spec.StoredBytes, c.copy.Size.StoredBytes)
			}
			f.repo, f.dir = append(f.repo, i), append(f.dir, listed.dir)
			if f.facts == nil && c.facts != nil {
				f.facts, f.factsRepo, f.factsDir = c.facts, i, listed.dir
			}
		}
		f.describe()
		out = append(out, f)
	}
	return out, nil
}

// describe writes the manifest's facts into the point; without a readable manifest it has its run's time only.
func (f *foundPoint) describe() {
	point, m := &f.point, f.facts
	if m == nil {
		if t, err := repository.RunTime(point.Spec.Run); err == nil {
			point.CreationTimestamp = metav1.NewTime(t)
		}
		return
	}
	s := &point.Spec
	point.Labels[LabelKind] = m.kind
	s.ID, s.Kind, s.Tier, s.Program, s.Size = m.id, m.kind, m.tier, m.program, m.size
	s.DataBytes = m.dataBytes
	s.LogicalBytes = store.AddBytes(s.Size, s.DataBytes)
	s.Started, s.Finished = &m.started, &m.finished
	point.CreationTimestamp = m.finished
	s.Digest = m.digest
	if m.madeBy != "" {
		s.MadeBy = &PointMaker{Kind: "Backup", Name: m.madeBy}
	}
}

// turn waits until no other data set is being measured and takes the turn; the caller gives it back with release.
func (p *Points) turn(ctx context.Context) (release func(), err error) {
	p.mu.Lock()
	if p.measuring == nil {
		p.measuring = make(chan struct{}, 1)
	}
	measuring := p.measuring
	p.mu.Unlock()
	select {
	case measuring <- struct{}{}:
		return func() { <-measuring }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// measureCopies reads one repository's manifests of a data set and returns the copies that are wanted, by run.
func measureCopies(ctx context.Context, r openRepository, i int, d repository.DataSet, runs dataSetRuns, ids []string, wanted map[string]bool) (map[string]*measuredCopy, error) {
	ids = slices.DeleteFunc(slices.Clone(ids), func(run string) bool { return runs[run][i] == nil })
	if len(ids) == 0 {
		return nil, nil
	}
	var stored *repository.ObjectIndex
	if r.objects != nil {
		sharded := slices.ContainsFunc(ids, func(run string) bool { return runs[run][i].manifest >= shardedManifest })
		var err error
		if stored, err = repository.ListObjectIndex(ctx, r.objects, d.Prefix()+"objects/", sharded); err != nil {
			return nil, fmt.Errorf("list the objects repository %s in %s: %w", r.repo.Objects, r.repo.Site, err)
		}
	}
	// the part counts the data set's manifests record for their references, newest first, and the first error of a
	// manifest that could not be read: what the age reader takes for an older manifest's references. Only such a
	// manifest has them read again.
	known := sync.OnceValues(func() (map[string]int, error) {
		counts := map[string]int{}
		var first error
		for _, run := range slices.Backward(ids) {
			_, m, refs, err := readManifest(ctx, r.client, d, run, runs[run][i])
			if err != nil {
				first = cmp.Or(first, err)
				continue
			}
			m.WithReferences(refs).AddReferenceCounts(counts)
		}
		return counts, first
	})
	out := map[string]*measuredCopy{}
	unread := false // a manifest nobody could read may share any object
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, readers)
	budget := semaphore.NewWeighted(manifestBudget)
	for _, run := range ids {
		listed := runs[run][i]
		weight := min(max(listed.manifest, 1), manifestBudget)
		if budget.Acquire(ctx, weight) != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { budget.Release(weight); <-slots }()
			raw, m, refs, err := readManifest(ctx, r.client, d, run, listed)
			mu.Lock()
			defer mu.Unlock()
			c := &measuredCopy{copy: PointCopy{Site: r.repo.Site, Bucket: r.repo.Bucket, State: repository.CopyUnverified}}
			if wanted[run] {
				out[run] = c
			}
			if err != nil {
				unread = true
				return
			}
			var referenced int64
			if stored != nil {
				c.ordinal, referenced = stored.Count(refs)
			}
			if !wanted[run] {
				return
			}
			c.facts = factsOf(raw, m)
			c.copy.State, _ = repository.CopyStateOf(m, listed.dir, listed.objects(m), repository.IndexedReferences{Refs: refs, Index: stored}, stored != nil, known)
			// a point that references objects has no size where they were not listed: unknown, never smaller
			if len(refs) == 0 || stored != nil {
				c.copy.Size = &PointCopySize{StoredBytes: store.AddBytes(listed.bytes, referenced), OwnBytes: listed.bytes, ReferencedBytes: referenced}
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if unread {
		return out, nil
	}
	var exclusive []int64
	if stored != nil {
		exclusive = stored.Exclusive()
	}
	for _, c := range out {
		if c.copy.Size == nil {
			continue
		}
		unique := c.copy.Size.OwnBytes
		if stored != nil {
			unique = store.AddBytes(unique, exclusive[c.ordinal])
		}
		c.copy.Size.UniqueBytes = &unique
	}
	return out, nil
}

// readManifest reads a run's manifest, its references compact beside it.
func readManifest(ctx context.Context, client store.Store, d repository.DataSet, run string, listed *listedRun) ([]byte, *repository.Manifest, []repository.Reference, error) {
	raw, err := client.Get(ctx, listed.dir+repository.ManifestName, "", "", maxManifest)
	if err != nil {
		return nil, nil, nil, err
	}
	m, refs, err := repository.ReadManifestCompact(raw)
	if err != nil {
		return nil, nil, nil, err
	}
	if m.DataSet != d || m.Run != run {
		return nil, nil, nil, errors.New("the manifest differs from its place")
	}
	return raw, m, refs, nil
}

// objects are the run's listed objects that the manifest names as parts, by key.
func (r *listedRun) objects(m *repository.Manifest) map[string]store.Object {
	out := make(map[string]store.Object, len(m.Payload.Parts))
	for _, p := range r.parts {
		out[r.dir+p.name] = store.Object{Size: p.size}
	}
	return out
}
