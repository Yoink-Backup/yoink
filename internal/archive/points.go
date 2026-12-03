package archive

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// ErrPointNotFound is the answer of Points that the API turns into Kubernetes' NotFound.
var ErrPointNotFound = errors.New("no such recovery point")

// PointsTTL is how long Points keeps a namespace's listing: the repositories change only when a backup is sealed or
// copied, and the console asks often.
const PointsTTL = 60 * time.Second

// Limits of what one point's clear objects may hold, as the broker reads them.
const (
	maxManifest = repository.MaxManifest
	maxCatalog  = 1 << 20
	maxEvidence = 4 << 20
)

// readers bounds how many points one request reads at once.
const readers = 16

// Repository is one store the cluster's points lie in: its site and bucket.
type Repository struct {
	Site   string
	Bucket string
	// Objects is the objects store of the same site, where the objects that points reference lie; empty, a point that
	// references objects is Unverified there.
	Objects string
}

// DataSetLookup says whether a DataSet of a name exists in a namespace now, and its UID.
type DataSetLookup interface {
	DataSet(ctx context.Context, namespace, name string) (uid string, exists bool, err error)
}

// Points reads the cluster's recovery points from its repositories: each listing under <cluster>/<namespace>/, each
// point's manifest, clear catalog and (for a get) file list, and the manifest's lock. It never reads a part, only lists
// them. It keeps a namespace's listing for PointsTTL; whether a point's DataSet exists it asks at every request.
type Points struct {
	Cluster      string
	Repositories []Repository
	// Open opens a bucket of a site with the catalog identity's key, read at each use, so a rotated key needs no
	// restart. The identity may only list and read the repositories.
	Open     func(site, bucket string) (store.Store, error)
	DataSets DataSetLookup
	Now      func() time.Time

	mu        sync.Mutex
	cache     map[string]keptPoints
	nextSweep time.Time
	scanning  map[string]*pointScan
}

type keptPoints struct {
	at     time.Time
	points []RecoveryPoint
}

func (k keptPoints) expired(at time.Time) bool { return at.Sub(k.at) >= PointsTTL }

// A pointScan shares one repository read among callers waiting for the same namespace.
type pointScan struct {
	done     chan struct{}
	points   []RecoveryPoint
	err      error
	canceled bool
}

func (p *Points) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// List reads the points of a namespace, or of every namespace for "", without their files, sorted by namespace and
// name.
func (p *Points) List(ctx context.Context, namespace string) ([]RecoveryPoint, error) {
	points, err := p.listed(ctx, namespace)
	if err != nil {
		return nil, err
	}
	out := make([]RecoveryPoint, len(points))
	for i := range points {
		out[i] = *points[i].DeepCopy()
	}
	return out, p.addDataSets(ctx, out)
}

// listed shares only repository facts. Each caller resolves its DataSets separately in List.
func (p *Points) listed(ctx context.Context, namespace string) ([]RecoveryPoint, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		at := p.now()
		// Reclaim listings even when their namespaces are never requested again.
		if !at.Before(p.nextSweep) {
			maps.DeleteFunc(p.cache, func(_ string, kept keptPoints) bool { return kept.expired(at) })
			p.nextSweep = at.Add(PointsTTL)
		}
		if kept, ok := p.cache[namespace]; ok && !kept.expired(at) {
			p.mu.Unlock()
			return kept.points, nil
		}
		if scan := p.scanning[namespace]; scan != nil {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-scan.done:
				if scan.canceled {
					continue // the caller doing the scan left; a remaining caller can take over
				}
				return scan.points, scan.err
			}
		}
		scan := &pointScan{done: make(chan struct{})}
		if p.scanning == nil {
			p.scanning = map[string]*pointScan{}
		}
		p.scanning[namespace] = scan
		p.mu.Unlock()

		prefix := p.Cluster + "/"
		if namespace != "" {
			prefix += namespace + "/"
		}
		scan.points, scan.err = p.scan(ctx, prefix, nil, false)
		scan.canceled = scan.err != nil && ctx.Err() != nil
		p.mu.Lock()
		if scan.err == nil {
			if p.cache == nil {
				p.cache = map[string]keptPoints{}
			}
			p.cache[namespace] = keptPoints{at: at, points: scan.points}
		}
		delete(p.scanning, namespace)
		close(scan.done)
		p.mu.Unlock()
		return scan.points, scan.err
	}
}

// Get reads one point of a namespace with its files, fresh from the repositories.
func (p *Points) Get(ctx context.Context, namespace, name string) (*RecoveryPoint, error) {
	dataSet, run, err := ParsePointName(name)
	if err != nil {
		return nil, ErrPointNotFound
	}
	d := repository.DataSet{Cluster: p.Cluster, Namespace: namespace, Name: dataSet}
	if d.Validate() != nil {
		return nil, ErrPointNotFound
	}
	// the data set's whole place: its run's parts, the objects it references and its other manifests' counts
	points, err := p.scan(ctx, d.Prefix(), func(b repository.Backup) bool { return b.DataSet == d && b.Run == run }, true)
	if err != nil {
		return nil, err
	}
	if len(points) != 1 {
		return nil, ErrPointNotFound
	}
	return &points[0], p.addDataSets(ctx, points)
}

// addDataSets says of each point whether its DataSet exists now, asking once per DataSet.
func (p *Points) addDataSets(ctx context.Context, points []RecoveryPoint) error {
	type found struct {
		uid    string
		exists bool
	}
	asked := map[string]found{}
	for i := range points {
		ds := &points[i].Spec.DataSet
		key := points[i].Namespace + "/" + ds.Name
		f, ok := asked[key]
		if !ok {
			uid, exists, err := p.DataSets.DataSet(ctx, points[i].Namespace, ds.Name)
			if err != nil {
				return fmt.Errorf("the DataSet %s: %w", key, err)
			}
			f = found{uid, exists}
			asked[key] = f
		}
		ds.Exists, ds.UID = f.exists, f.uid
	}
	return nil
}

// listing is one repository's listing under a prefix.
type listing struct {
	repo    Repository
	client  store.Store
	objects map[string]store.Object
	// stored is the listing of the region's objects repository, nil when it has none
	stored  map[string]store.Object
	backups map[repository.DataSet][]repository.Backup

	mu        sync.Mutex
	manifests map[string]readManifest
	// sizes measures each copy. Older manifests share the part counts recorded by their data set at this site.
	sizes      *repository.SizeIndex
	partCounts map[repository.DataSet]referenceCounts
}

type referenceCounts func() (map[string]int, error)

type readManifest struct {
	raw []byte
	m   *repository.Manifest
	err error
}

// manifest reads a backup's manifest once per listing.
func (l *listing) manifest(ctx context.Context, b repository.Backup) ([]byte, *repository.Manifest, error) {
	key := b.Dir + repository.ManifestName
	l.mu.Lock()
	r, ok := l.manifests[key]
	l.mu.Unlock()
	if ok {
		return r.raw, r.m, r.err
	}
	r.raw, r.err = l.client.Get(ctx, key, "", "", maxManifest)
	if r.err == nil {
		r.m, r.err = repository.ReadManifest(r.raw)
	}
	if r.err == nil && (r.m.DataSet != b.DataSet || r.m.Run != b.Run) {
		r.err = errors.New("the manifest differs from its place")
	}
	l.mu.Lock()
	l.manifests[key] = r
	l.mu.Unlock()
	return r.raw, r.m, r.err
}

// counts are the part counts the data set's manifests in this listing record for their references, newest first, and
// the first error of a manifest that could not be read: what the age reader takes for an older manifest's references.
func (l *listing) counts(ctx context.Context, d repository.DataSet) (map[string]int, error) {
	out := map[string]int{}
	var first error
	runs := l.backups[d]
	for i := len(runs) - 1; i >= 0; i-- {
		_, m, err := l.manifest(ctx, runs[i])
		if err != nil {
			first = cmp.Or(first, err)
			continue
		}
		m.AddReferenceCounts(out)
	}
	return out, first
}

// count reads every manifest of the data set in the listing into its size index, once, so that a copy's unique bytes
// leave out every object another point shares. A manifest that cannot be read leaves the data set's unique bytes
// unknown.
func (l *listing) count(ctx context.Context, d repository.DataSet) {
	if _, counted := l.partCounts[d]; counted {
		return
	}
	l.partCounts[d] = sync.OnceValues(func() (map[string]int, error) { return l.counts(ctx, d) })
	runs := l.backups[d]
	manifests := make([]*repository.Manifest, len(runs))
	var wg sync.WaitGroup
	slots := make(chan struct{}, readers)
	for i, b := range runs {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if _, m, err := l.manifest(ctx, b); err == nil {
				manifests[i] = m
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}
	for _, m := range manifests {
		if m == nil {
			l.sizes.Uncounted(d)
			continue
		}
		l.sizes.Count(m)
	}
}

// scan reads the points under a prefix of every repository that want takes (nil: every one), with their files if
// asked.
func (p *Points) scan(ctx context.Context, prefix string, want func(repository.Backup) bool, files bool) ([]RecoveryPoint, error) {
	listings := make([]*listing, len(p.Repositories))
	type place struct {
		d   repository.DataSet
		run string
	}
	found := map[place][]repository.Backup{} // by repository, in Repositories' order; a zero Backup where it lacks one
	for i, repo := range p.Repositories {
		client, err := p.Open(repo.Site, repo.Bucket)
		if err != nil {
			return nil, err
		}
		objects, err := client.List(ctx, prefix)
		if err != nil {
			return nil, fmt.Errorf("list the repository %s in %s: %w", repo.Bucket, repo.Site, err)
		}
		l := &listing{repo: repo, client: client, objects: map[string]store.Object{}, backups: repository.Catalog(objects), manifests: map[string]readManifest{}}
		for _, o := range objects {
			l.objects[o.Key] = o
		}
		if repo.Objects != "" {
			objectsStore, err := p.Open(repo.Site, repo.Objects)
			if err != nil {
				return nil, err
			}
			stored, err := objectsStore.List(ctx, prefix)
			if err != nil {
				return nil, fmt.Errorf("list the objects repository %s in %s: %w", repo.Objects, repo.Site, err)
			}
			l.stored = make(map[string]store.Object, len(stored))
			for _, o := range stored {
				l.stored[o.Key] = o
			}
		}
		l.sizes, l.partCounts = repository.NewSizeIndex(l.objects, l.stored), map[repository.DataSet]referenceCounts{}
		listings[i] = l
		for d, backups := range l.backups {
			for _, b := range backups {
				if d.Cluster != p.Cluster || (want != nil && !want(b)) {
					continue
				}
				k := place{d, b.Run}
				if found[k] == nil {
					found[k] = make([]repository.Backup, len(p.Repositories))
				}
				found[k][i] = b
			}
		}
	}
	// every listing counts the manifests of each data set it reads a point of, before any point is measured
	for k, copies := range found {
		for i, b := range copies {
			if b.Dir != "" {
				listings[i].count(ctx, k.d)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
		}
	}
	out := make([]RecoveryPoint, 0, len(found))
	errs := make([]error, 0, len(found))
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, readers)
	for _, copies := range found {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			point, err := p.read(ctx, listings, copies, files)
			mu.Lock()
			defer mu.Unlock()
			out, errs = append(out, point), append(errs, err)
		}()
	}
	wg.Wait()
	// Individual unreadable objects leave a copy unverified. Cancellation invalidates the entire scan.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b RecoveryPoint) int {
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	return out, nil
}

// read makes one point from its copies (a zero Backup where a repository lacks one): its facts from the first copy
// whose manifest could be read, each copy's state and lock.
func (p *Points) read(ctx context.Context, listings []*listing, copies []repository.Backup, files bool) (RecoveryPoint, error) {
	var point RecoveryPoint
	var facts *listing
	var manifest *repository.Manifest
	var raw []byte
	var dir string
	for i, b := range copies {
		if b.Dir == "" {
			continue
		}
		l := listings[i]
		point.Namespace, point.Name, point.Spec.Run, point.Spec.DataSet.Name = b.DataSet.Namespace, PointName(b.DataSet.Name, b.Run), b.Run, b.DataSet.Name
		c := PointCopy{Site: l.repo.Site, Bucket: l.repo.Bucket, State: repository.CopyUnverified}
		data, m, err := l.manifest(ctx, b)
		if err == nil {
			c.State, _ = repository.CopyState(m, b.Dir, l.objects, l.stored, l.partCounts[b.DataSet])
			if manifest == nil {
				facts, manifest, raw, dir = l, m, data, b.Dir
			}
			if size, ok := l.sizes.Copy(m, b.Dir); ok {
				c.Size = &PointCopySize{StoredBytes: size.Stored(), OwnBytes: size.Own, ReferencedBytes: size.Referenced}
				if size.UniqueKnown {
					c.Size.UniqueBytes = &size.Unique
				}
				point.Spec.StoredBytes = store.AddBytes(point.Spec.StoredBytes, c.Size.StoredBytes)
			}
		}
		if info, err := l.client.Head(ctx, b.Dir+repository.ManifestName, ""); err == nil && !info.Lock.Until.IsZero() {
			c.LockedUntil = &metav1.Time{Time: info.Lock.Until.UTC()}
		}
		point.Spec.Copies = append(point.Spec.Copies, c)
	}
	point.Labels = map[string]string{LabelDataSet: point.Spec.DataSet.Name}
	if manifest == nil {
		if t, err := repository.RunTime(point.Spec.Run); err == nil {
			point.CreationTimestamp = metav1.NewTime(t)
		}
		return point, nil
	}
	m := manifest
	s := &point.Spec
	point.Labels[LabelKind] = m.Kind
	s.ID, s.Kind, s.Tier, s.Program, s.Engine, s.Size = repository.PointID(raw), m.Kind, m.Tier, m.Program, m.Engine, m.Payload.Size
	s.DataBytes = m.DataBytes()
	s.LogicalBytes = store.AddBytes(s.Size, s.DataBytes)
	s.Started, s.Finished = &metav1.Time{Time: m.Started.UTC()}, &metav1.Time{Time: m.Finished.UTC()}
	point.CreationTimestamp = *s.Finished
	if sum, err := base64.StdEncoding.DecodeString(m.Payload.SHA256); err == nil && len(sum) > 0 {
		s.Digest = "sha256:" + hex.EncodeToString(sum)
	}
	if backup := m.Checks["backup"]; backup != "" {
		s.MadeBy = &PointMaker{Kind: "Backup", Name: backup}
	}
	if pin := m.Checks["catalog"]; pin != "" {
		// a catalog that cannot be read or is not the one the manifest pins says nothing about the registration
		if raw, err := facts.client.Get(ctx, dir+repository.CatalogName, "", "", maxCatalog); err == nil && repository.Digest(raw) == pin {
			s.Registration = registration(raw)
		}
	}
	if pin := m.Checks["evidence"]; files && pin != "" {
		raw, err := facts.client.Get(ctx, dir+repository.EvidenceName, "", "", maxEvidence)
		if err != nil {
			return point, fmt.Errorf("read the file list of %s/%s: %w", point.Namespace, point.Name, err)
		}
		if repository.Digest(raw) != pin {
			return point, fmt.Errorf("the file list of %s/%s is not the one its manifest names", point.Namespace, point.Name)
		}
		var evidence []procedure.Input // as the seal writes it
		if err := json.Unmarshal(raw, &evidence); err != nil {
			return point, fmt.Errorf("the file list of %s/%s: %w", point.Namespace, point.Name, err)
		}
		point.Files = make([]PointFile, len(evidence))
		for i, f := range evidence {
			point.Files[i] = PointFile{Path: f.Path, Bytes: f.Bytes, SHA256: f.Digest}
		}
	}
	return point, nil
}

// registration reads the DataSet and subject a point's catalog was frozen for; nil when it names neither.
func registration(raw []byte) *PointRegistration {
	var c enrollment.CaptureCatalog
	if json.Unmarshal(raw, &c) != nil || c.DataSet == nil {
		return nil
	}
	r := &PointRegistration{DataSetUID: string(c.DataSet.GetUID())}
	ref, _, _ := unstructured.NestedStringMap(c.DataSet.Object, "spec", "subjectRef")
	r.Subject = PointSubject{APIVersion: ref["apiVersion"], Kind: ref["kind"], Name: ref["name"]}
	return r
}
