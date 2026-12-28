package archive

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

// scanTimeout ends a scan that no repository answers; a large one takes minutes at most.
const scanTimeout = 10 * time.Minute

// patience is how long a list waits for a scan before it answers ErrStillReading: less than the minute the Kubernetes
// API server gives a request.
const patience = 45 * time.Second

// ErrStillReading is the answer to a list whose scan goes on: ask again, and the same scan answers.
var ErrStillReading = errors.New("the repositories are still being read; ask again")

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
	// Log takes the scans that failed, whose callers may all have gone; nil is slog.Default().
	Log *slog.Logger

	mu        sync.Mutex
	cache     map[string]keptPoints
	nextSweep time.Time
	scanning  map[string]*pointScan
	measuring chan struct{} // held while one data set's objects and manifests are in memory
}

type keptPoints struct {
	at     time.Time
	points []RecoveryPoint
}

func (k keptPoints) expired(at time.Time) bool { return at.Sub(k.at) >= PointsTTL }

// A pointScan shares one repository read among callers asking for the same namespace.
type pointScan struct {
	done   chan struct{}
	points []RecoveryPoint
	err    error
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

// listed shares only repository facts. Each caller resolves its DataSets separately in List. A scan is not its
// callers': large repositories take longer to read than a request is allowed, so it goes on when they leave and keeps
// its listing for the next one.
func (p *Points) listed(ctx context.Context, namespace string) ([]RecoveryPoint, error) {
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
	scan := p.scanning[namespace]
	if scan == nil {
		scan = &pointScan{done: make(chan struct{})}
		if p.scanning == nil {
			p.scanning = map[string]*pointScan{}
		}
		p.scanning[namespace] = scan
		go p.share(context.WithoutCancel(ctx), namespace, scan)
	}
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(patience):
		return nil, ErrStillReading
	case <-scan.done:
		return scan.points, scan.err
	}
}

// share reads a namespace's points for every caller of the scan and keeps them from the moment they are read.
func (p *Points) share(ctx context.Context, namespace string, scan *pointScan) {
	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	prefix := p.Cluster + "/"
	if namespace != "" {
		prefix += namespace + "/"
	}
	started := time.Now()
	scan.points, scan.err = p.scan(ctx, prefix, nil, false)
	// Logged once the scan is no longer shared, so that who reads the line can ask anew.
	defer func() {
		if scan.err != nil {
			cmp.Or(p.Log, slog.Default()).Error("reading the recovery points failed", "namespace", namespace, "duration", time.Since(started).Round(time.Millisecond), "error", store.Keyless(scan.err))
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	if scan.err == nil {
		if p.cache == nil {
			p.cache = map[string]keptPoints{}
		}
		p.cache[namespace] = keptPoints{at: p.now(), points: scan.points}
	}
	delete(p.scanning, namespace)
	close(scan.done)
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

// scan reads the points under a prefix of every repository that want takes (nil: every one), with their files if
// asked. It keeps of a listing only what the points it returns need: the points repositories' listings as their runs,
// and an objects repository's one data set at a time (measure).
func (p *Points) scan(ctx context.Context, prefix string, want func(repository.Backup) bool, files bool) ([]RecoveryPoint, error) {
	repos, err := p.open()
	if err != nil {
		return nil, err
	}
	sets, err := p.runs(ctx, repos, prefix)
	if err != nil {
		return nil, err
	}
	var found []*foundPoint
	for _, d := range slices.SortedFunc(maps.Keys(sets), func(a, b repository.DataSet) int { return strings.Compare(a.Prefix(), b.Prefix()) }) {
		points, err := p.measure(ctx, repos, d, sets[d], want)
		if err != nil {
			return nil, err
		}
		found = append(found, points...)
	}
	out := make([]RecoveryPoint, len(found))
	errs := make([]error, len(found))
	var wg sync.WaitGroup
	slots := make(chan struct{}, readers)
	for i, f := range found {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			out[i], errs[i] = read(ctx, repos, f, files)
		})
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

// read completes a measured point with what is read per point: each copy's lock, the registration and, if asked, the
// file list.
func read(ctx context.Context, repos []openRepository, f *foundPoint, files bool) (RecoveryPoint, error) {
	point := f.point
	for i := range point.Spec.Copies {
		c := &point.Spec.Copies[i]
		if info, err := repos[f.repo[i]].client.Head(ctx, f.dir[i]+repository.ManifestName, ""); err == nil && !info.Lock.Until.IsZero() {
			c.LockedUntil = &metav1.Time{Time: info.Lock.Until.UTC()}
		}
	}
	if f.facts == nil {
		return point, nil
	}
	client, dir := repos[f.factsRepo].client, f.factsDir
	if pin := f.facts.catalog; pin != "" {
		// a catalog that cannot be read or is not the one the manifest pins says nothing about the registration
		if raw, err := client.Get(ctx, dir+repository.CatalogName, "", "", maxCatalog); err == nil && repository.Digest(raw) == pin {
			point.Spec.Registration = registration(raw)
		}
	}
	if pin := f.facts.evidence; files && pin != "" {
		raw, err := client.Get(ctx, dir+repository.EvidenceName, "", "", maxEvidence)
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
