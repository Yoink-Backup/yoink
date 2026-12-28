package reader

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type cachedManifest struct {
	where string // location/bucket
	tag   string
	value manifest
}

// manifest is what the reader keeps of a point's manifest: its references as bytes beside it, a large one's being
// most of it.
type manifest struct {
	*repository.Manifest // without its references
	refs                 []repository.Reference
}

func visibility(state string) float64 {
	switch state {
	case repository.CopyVisible:
		return 1
	case repository.CopyMissingParts:
		return 0
	default:
		return -1
	}
}

// pointListing describes one DataSet within one successful current-object listing.
type pointListing struct {
	reader     *Reader
	location   Location
	client     store.Store
	bucket     string
	objects    map[string]store.Object
	stored     map[string]*repository.ObjectIndex // the objects repository's, by data set's prefix; nil when it was not listed
	runs       []repository.Backup
	counts     map[string]int
	witnessErr error
}

var errManifestRead = errors.New("manifest read failed")

func serviceReadFailure(err error) bool {
	code := store.StatusOf(err)
	return errors.Is(err, errManifestRead) && (code == 0 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500)
}

// manifest reads a point's manifest, from the cache when it holds the listed one. keep caches what it reads and keeps
// it for the next poll: the manifests of the points the poll looks at, not the witnesses legacyCounts reads, which
// are many and each as large as its point's references.
func (s *pointListing) manifest(ctx context.Context, b repository.Backup, cacheOnly, keep bool) (manifest, error) {
	key := b.Dir + repository.ManifestName
	if s.objects[key].Size > repository.MaxManifest {
		return manifest{}, errors.New("manifest exceeds the supported size")
	}
	tag := s.objects[key].ETag
	where := s.location.Name + "/" + s.bucket
	id := where + "/" + key
	s.reader.cache.Lock()
	entry, ok := s.reader.manifests[id]
	if ok && keep {
		s.reader.read[id] = true
	}
	s.reader.cache.Unlock()
	if ok && tag != "" && entry.tag == tag {
		return entry.value, nil
	}
	if cacheOnly {
		return manifest{}, errors.New("manifest has no matching cached content")
	}
	data, err := s.client.Get(ctx, key, "", tag, repository.MaxManifest)
	if err != nil {
		return manifest{}, fmt.Errorf("%w: %w", errManifestRead, err)
	}
	read, refs, err := repository.ReadManifestCompact(data)
	if err != nil {
		return manifest{}, err
	}
	if read.DataSet != b.DataSet || read.Run != b.Run {
		return manifest{}, errors.New("manifest differs from its storage path")
	}
	m := manifest{read, refs}
	if tag != "" && keep {
		s.reader.cache.Lock()
		s.reader.manifests[id] = cachedManifest{where, tag, m}
		s.reader.read[id] = true
		s.reader.cache.Unlock()
	}
	return m, nil
}

// Older manifests can use counts from another currently listed manifest that names the same immutable object ID.
func (s *pointListing) legacyCounts(ctx context.Context, cacheOnly bool) (map[string]int, error) {
	if s.counts != nil {
		return s.counts, s.witnessErr
	}
	s.counts = map[string]int{}
	for i := len(s.runs) - 1; i >= 0; i-- {
		m, err := s.manifest(ctx, s.runs[i], cacheOnly, false)
		if err != nil {
			// A broken or inaccessible sibling provides no witness for any ID. A transport or
			// service failure stops new GETs, but other matching cached manifests still count.
			if s.witnessErr == nil {
				s.witnessErr = err
			}
			if serviceReadFailure(err) {
				cacheOnly = true
			}
			continue
		}
		m.WithReferences(m.refs).AddReferenceCounts(s.counts)
	}
	return s.counts, s.witnessErr
}

// references are m's against the objects repository's index.
func (s *pointListing) references(m manifest) repository.IndexedReferences {
	index := s.stored[m.DataSet.Prefix()]
	if index == nil {
		index = &repository.ObjectIndex{}
	}
	return repository.IndexedReferences{Refs: m.refs, Index: index}
}

func (s *pointListing) visibility(ctx context.Context, b repository.Backup, cacheOnly bool) (string, manifest, error) {
	m, err := s.manifest(ctx, b, cacheOnly, true)
	if err != nil {
		return repository.CopyUnverified, manifest{}, err
	}
	state, err := repository.CopyStateOf(m.Manifest, b.Dir, s.objects, s.references(m), s.stored != nil, func() (map[string]int, error) { return s.legacyCounts(ctx, cacheOnly) })
	if state != repository.CopyVisible {
		return state, manifest{}, err
	}
	return state, m, nil
}

func (s *pointListing) observe(ctx context.Context, p *bucketPoll, previous *bucketPoll) bool {
	latest := s.runs[len(s.runs)-1]
	key := s.location.Name + "|" + latest.DataSet.String()
	cacheOnly := false
	complete := true
	for i := len(s.runs) - 1; i >= 0; i-- {
		b := s.runs[i]
		if cacheOnly && (previous == nil || previous.runs[key] != b.Run) {
			continue
		}
		state, m, err := s.visibility(ctx, b, cacheOnly)
		if i == len(s.runs)-1 {
			p.latest[key] = api.VisiblePoint{Run: b.Run, State: state}
		}
		if err != nil {
			if !cacheOnly {
				// it turns the location's reader_up to 0: say which point and why
				s.reader.Log.Warn("point not read", "location", s.location.Name, "bucket", s.bucket,
					"dataSet", b.DataSet.String(), "run", b.Run, "error", err.Error())
			}
			// A service outage limits fallback to the cached candidate. A key-specific
			// failure still permits an independent read of an older run after a restart.
			complete = false
			cacheOnly = cacheOnly || serviceReadFailure(err)
			continue
		}
		if state != repository.CopyVisible {
			continue
		}
		p.newest[key], p.runs[key] = float64(b.Modified.Unix()), b.Run
		p.labels[key] = map[string]string{"dataset": b.DataSet.String(), "location": s.location.Name}
		p.tiers[key] = m.Tier
		p.logical[key] = m.LogicalBytes()
		// unknown, never smaller, where a point references objects that were not listed
		if len(m.refs) == 0 || s.stored != nil {
			references := s.references(m)
			_, p.live[key] = references.Index.Count(references.Refs)
		}
		if m.IntervalSeconds > 0 {
			p.interval[key] = float64(m.IntervalSeconds)
		}
		break
	}
	return complete
}
