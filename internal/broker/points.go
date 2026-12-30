package broker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// FetchWorker is the per-namespace account of the coordinator's fetch Jobs, which read the procedure point an open
// Restore asks for.
const FetchWorker = "yoink-fetch"

type fetchWorkerContextKey struct{}

// FetchablePoints resolves the procedure-bound DataSet whose point an open Restore of the namespace asks for at the
// site its schedule names, empty for one that names none, and where that point lies.
type FetchablePoints interface {
	Fetchable(ctx context.Context, namespace, dataSet, point, site string) (Source, error)
}

// CatalogRequest asks for the frozen catalog of one procedure point: of the cluster's own data set, or with Import of
// the data set of another cluster that the import lists (Namespace and DataSet then name that data set). With Site it
// is the copy at that site, which an open Restore must ask for there.
type CatalogRequest struct {
	Namespace string `json:"namespace"`
	DataSet   string `json:"dataSet"`
	Point     string `json:"point"`
	Import    string `json:"import,omitempty"`
	Site      string `json:"site,omitempty"`
}

// Limits of what a catalog answer carries, as stored: a manifest, a catalog and a file list. MaxCatalogAnswer bounds
// the encoded answer, whose byte fields JSON sends as base64.
const (
	maxManifest      = repository.MaxManifest
	maxCatalog       = 1 << 20
	maxEvidence      = 4 << 20
	MaxCatalogAnswer = (maxManifest+maxCatalog+maxEvidence)*4/3 + 64<<10
)

// CatalogAnswer holds the point's run, its manifest, its catalog and its file list exactly as stored: the manifest's
// SHA-256 is the point's ID and vouches for the catalog's and the file list's.
type CatalogAnswer struct {
	Run      string `json:"run"`
	Manifest []byte `json:"manifest"`
	Catalog  []byte `json:"catalog"`
	Evidence []byte `json:"evidence"`
	Site     string `json:"site,omitempty"` // the request's, as in ReadAnswer
}

// findPoint finds the run of a data set whose manifest has the point's SHA-256, newest first: a scheduled test asks for
// the newest point, which it then finds with one read. read is readCompact where the broker uses the point's
// references, and repository.ReadManifestHeader where it only answers with the manifest.
func (s *Server) findPoint(ctx context.Context, c store.Store, d repository.DataSet, point string,
	read func([]byte) (*repository.Manifest, error)) (repository.Backup, []byte, *repository.Manifest, error) {
	if !strings.HasPrefix(point, "sha256:") || len(point) != len("sha256:")+64 {
		return repository.Backup{}, nil, nil, refuse(http.StatusBadRequest, "point", "a point is named by its manifest's sha256:<hex>")
	}
	objects, err := c.List(ctx, d.Prefix()+"backups/")
	if err != nil {
		return repository.Backup{}, nil, nil, err
	}
	backups := slices.Clone(repository.Catalog(objects)[d])
	slices.SortFunc(backups, func(a, b repository.Backup) int { return strings.Compare(b.Run, a.Run) })
	for _, b := range backups {
		data, err := c.Get(ctx, b.Dir+repository.ManifestName, "", "", maxManifest)
		if err != nil {
			return repository.Backup{}, nil, nil, err
		}
		if repository.PointID(data) != point {
			continue
		}
		m, err := read(data)
		if err != nil {
			return repository.Backup{}, nil, nil, fmt.Errorf("the manifest of %s: %w", b.Dir, err)
		}
		if m.Kind != repository.KindProcedure || m.Payload.Format != repository.PointArchive {
			return repository.Backup{}, nil, nil, refuse(http.StatusConflict, "point", "%s is no procedure point", point)
		}
		return b, data, m, nil
	}
	return repository.Backup{}, nil, nil, refuse(http.StatusNotFound, "no-backup", "%s has no point %s", d, point)
}

// readPoint grants the reads of one procedure point. The fetch account reads only the point an open Restore of its
// namespace asks for.
func (s *Server) readPoint(ctx context.Context, namespace string, in Read) (ReadAnswer, error) {
	if in.Point == "" || in.Checkpoint || in.Run != "" {
		return ReadAnswer{}, refuse(http.StatusBadRequest, "read", "the fetch account reads one point by its ID")
	}
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: namespace, Name: in.DataSet}
	if err := d.Validate(); err != nil {
		return ReadAnswer{}, refuse(http.StatusBadRequest, "name", "%v", err)
	}
	src, err := s.fetchable(ctx, namespace, in.DataSet, in.Point, in.Site)
	if err != nil {
		return ReadAnswer{}, err
	}
	if src.Import != "" {
		return s.readImported(ctx, src, in.Point)
	}
	c, err := s.backupsAt(in.Site)
	if err != nil {
		return ReadAnswer{}, err
	}
	b, data, m, err := s.findPoint(ctx, c, d, in.Point, repository.ReadManifestHeader)
	if err != nil {
		return ReadAnswer{}, err
	}
	answer, err := s.readAnswer(c, namespace, d, b, data, m)
	answer.Site = in.Site
	return answer, err
}

// catalog serves a procedure point's frozen catalog to the coordinator's ServiceAccount (Config.Coordinator) only: the
// declarations its restore steps run from, before anything is decrypted.
func (s *Server) catalog(w http.ResponseWriter, r *http.Request) {
	coordinatorOnly(s, w, r, "catalog", s.pointCatalog)
}

// coordinatorOnly serves one request of the coordinator's ServiceAccount (Config.Coordinator), and nobody else's.
func coordinatorOnly[In, Out any](s *Server, w http.ResponseWriter, r *http.Request, grant string, f func(context.Context, In) (Out, error)) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		http.Error(w, "no bearer token", http.StatusUnauthorized)
		return
	}
	namespace, account, err := s.Reviewer.Review(r.Context(), token)
	if err != nil {
		ref := tokenRefusal(err)
		s.count(s.refused, ref.reason)
		http.Error(w, ref.err.Error(), ref.status)
		return
	}
	if s.Config.Coordinator == "" || namespace+"/"+account != s.Config.Coordinator {
		s.count(s.refused, grant+"-reader")
		http.Error(w, namespace+"/"+account+" is not the coordinator", http.StatusForbidden)
		return
	}
	var in In
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		http.Error(w, "the request is no point request", http.StatusBadRequest)
		return
	}
	answer, err := f(r.Context(), in)
	var ref *refusal
	switch {
	case errors.As(err, &ref):
		s.count(s.refused, ref.reason)
		http.Error(w, ref.err.Error(), ref.status)
	case err != nil:
		s.Log.Error(grant+" failed", "error", err.Error())
		http.Error(w, "the broker failed", http.StatusInternalServerError)
	default:
		s.count(s.grants, grant)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}
}

// ChainLink is one point's place in a chain: its run and where it starts and ends.
type ChainLink struct {
	Run  string `json:"run"`
	From string `json:"from"`
	To   string `json:"to"`
}

// ChainAnswer is a chain around a point: the point's own bounds (none when the request named no point) and the bounds
// of the procedure point before it, the newest one when the request named no point; nil when there is none.
type ChainAnswer struct {
	Point    *ChainLink `json:"point,omitempty"`
	Previous *ChainLink `json:"previous,omitempty"`
	Site     string     `json:"site,omitempty"` // the request's, as in ReadAnswer
}

// pointChain serves the coordinator a chained data set's links around a point (repository.Chain), read from the
// manifests alone: before a capture, where the newest point ends; before a restore, where the point and the one before
// it start and end. A point of the chain that records no chain counts as starting and ending at the empty word.
func (s *Server) pointChain(ctx context.Context, in CatalogRequest) (ChainAnswer, error) {
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: in.Namespace, Name: in.DataSet}
	if err := d.Validate(); err != nil {
		return ChainAnswer{}, refuse(http.StatusBadRequest, "name", "%v", err)
	}
	if in.Point != "" && (!strings.HasPrefix(in.Point, "sha256:") || len(in.Point) != len("sha256:")+64) {
		return ChainAnswer{}, refuse(http.StatusBadRequest, "point", "a point is named by its manifest's sha256:<hex>")
	}
	c, err := s.copyFor(ctx, in)
	if err != nil {
		return ChainAnswer{}, err
	}
	objects, err := c.List(ctx, d.Prefix()+"backups/")
	if err != nil {
		return ChainAnswer{}, err
	}
	backups := slices.Clone(repository.Catalog(objects)[d])
	slices.SortFunc(backups, func(a, b repository.Backup) int { return strings.Compare(b.Run, a.Run) })
	answer := ChainAnswer{Site: in.Site}
	found := in.Point == ""
	for _, b := range backups {
		data, err := c.Get(ctx, b.Dir+repository.ManifestName, "", "", maxManifest)
		if err != nil {
			return ChainAnswer{}, err
		}
		// checked whole: deltas are built on these bounds, and the manifest goes to nobody who would check it
		m, _, err := repository.ReadManifestCompact(data)
		if err != nil {
			return ChainAnswer{}, fmt.Errorf("the manifest of %s: %w", b.Dir, err)
		}
		if m.Kind != repository.KindProcedure || m.Payload.Format != repository.PointArchive {
			continue
		}
		chain, _ := repository.ChainOf(m)
		link := &ChainLink{Run: b.Run, From: chain.From, To: chain.To}
		if found {
			answer.Previous = link
			break
		}
		if repository.PointID(data) == in.Point {
			answer.Point, found = link, true
		}
	}
	if !found {
		return ChainAnswer{}, refuse(http.StatusNotFound, "no-backup", "%s has no point %s", d, in.Point)
	}
	return answer, nil
}

// copyFor opens the repository whose copy of a point the coordinator asks about: the capture site's, or that of the site
// the request names, where an open Restore must ask for the point.
func (s *Server) copyFor(ctx context.Context, in CatalogRequest) (store.Store, error) {
	if in.Site != "" {
		if _, err := s.fetchable(ctx, in.Namespace, in.DataSet, in.Point, in.Site); err != nil {
			return nil, err
		}
	}
	return s.backupsAt(in.Site)
}

func (s *Server) pointCatalog(ctx context.Context, in CatalogRequest) (CatalogAnswer, error) {
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: in.Namespace, Name: in.DataSet}
	if err := d.Validate(); err != nil {
		return CatalogAnswer{}, refuse(http.StatusBadRequest, "name", "%v", err)
	}
	var (
		c    store.Store
		b    repository.Backup
		data []byte
		m    *repository.Manifest
		err  error
	)
	if in.Import != "" {
		// another cluster's point, through an import that lists its data set
		place, err := s.importPlace(ctx, in.Import, in.Namespace+"/"+in.DataSet, "")
		if err != nil {
			return CatalogAnswer{}, err
		}
		p, err := s.importedPoint(ctx, place, in.Namespace+"/"+in.DataSet, in.Point)
		if err != nil {
			return CatalogAnswer{}, err
		}
		c, b, data, m, d = p.backups, p.backup, p.manifest, p.m, p.dataSet
	} else {
		if c, err = s.copyFor(ctx, in); err != nil {
			return CatalogAnswer{}, err
		}
		if b, data, m, err = s.findPoint(ctx, c, d, in.Point, repository.ReadManifestHeader); err != nil {
			return CatalogAnswer{}, err
		}
	}
	catalog, err := c.Get(ctx, b.Dir+repository.CatalogName, "", "", maxCatalog)
	if err != nil {
		return CatalogAnswer{}, err
	}
	if fmt.Sprintf("sha256:%x", sha256.Sum256(catalog)) != m.Checks["catalog"] {
		return CatalogAnswer{}, refuse(http.StatusConflict, "catalog", "the catalog of %s differs from its manifest", in.Point)
	}
	evidence, err := c.Get(ctx, b.Dir+repository.EvidenceName, "", "", maxEvidence)
	if err != nil {
		return CatalogAnswer{}, err
	}
	if fmt.Sprintf("sha256:%x", sha256.Sum256(evidence)) != m.Checks["evidence"] {
		return CatalogAnswer{}, refuse(http.StatusConflict, "evidence", "the file list of %s differs from its manifest", in.Point)
	}
	s.Log.Info("catalog", "dataSet", d.String(), "run", b.Run)
	return CatalogAnswer{Run: b.Run, Manifest: data, Catalog: catalog, Evidence: evidence, Site: in.Site}, nil
}

// readNewestPoint grants a seal the reads of its DataSet's newest procedure point, whose chunks it may reuse
// (worker/previous.go); it names no run, point or time, and the seal account reads nothing else.
func (s *Server) readNewestPoint(ctx context.Context, namespace string, in Read) (ReadAnswer, error) {
	if in.Point != "" || in.Run != "" {
		return ReadAnswer{}, refuse(http.StatusBadRequest, "read", "the seal account reads only its data set's newest point")
	}
	d, err := s.dataSet(ctx, namespace, in.DataSet)
	if err != nil {
		return ReadAnswer{}, err
	}
	c, err := s.writer(s.Config.BackupBucket)
	if err != nil {
		return ReadAnswer{}, err
	}
	objects, err := c.List(ctx, d.Prefix()+"backups/")
	if err != nil {
		return ReadAnswer{}, err
	}
	backups := slices.Clone(repository.Catalog(objects)[d])
	slices.SortFunc(backups, func(a, b repository.Backup) int { return strings.Compare(b.Run, a.Run) })
	for _, b := range backups {
		data, err := c.Get(ctx, b.Dir+repository.ManifestName, "", "", maxManifest)
		if err != nil {
			return ReadAnswer{}, err
		}
		m, err := repository.ReadManifestHeader(data)
		if err != nil {
			return ReadAnswer{}, fmt.Errorf("the manifest of %s: %w", b.Dir, err)
		}
		if m.Kind != repository.KindProcedure || m.Payload.Format != repository.PointArchive {
			continue
		}
		return s.readAnswer(c, namespace, d, b, data, m)
	}
	return ReadAnswer{}, refuse(http.StatusNotFound, "no-backup", "%s has no point", d)
}

// readCheckpoint grants a seal the reads of the segments of its DataSet's newest checkpoint: of the newest unfinished
// run before the seal's own current run and after the DataSet's newest point (repository.NewestCheckpoint), whose
// files its capture may carry (worker/checkpoint.go). The seal account reads it as it reads the newest point: for a
// DataSet of its namespace with a Backup that is capturing or finished its capture.
func (s *Server) readCheckpoint(ctx context.Context, namespace string, in Read) (ReadAnswer, error) {
	if in.Point != "" {
		return ReadAnswer{}, refuse(http.StatusBadRequest, "read", "a checkpoint is no point")
	}
	if err := s.fresh(in.Run); err != nil {
		return ReadAnswer{}, err
	}
	d, err := s.dataSet(ctx, namespace, in.DataSet)
	if err != nil {
		return ReadAnswer{}, err
	}
	c, err := s.writer(s.Config.BackupBucket)
	if err != nil {
		return ReadAnswer{}, err
	}
	objects, err := c.List(ctx, d.Prefix()+"backups/")
	if err != nil {
		return ReadAnswer{}, err
	}
	cp, ok := repository.NewestCheckpoint(objects, d, in.Run)
	if !ok {
		return ReadAnswer{}, refuse(http.StatusNotFound, "no-checkpoint", "%s has no checkpoint after its newest point", d)
	}
	segments := cp.Segments[:min(len(cp.Segments), repository.MaxCheckpointSegments)]
	answer, err := s.readGrants(c, namespace, cp.Run, cp.Dir, segments)
	if err != nil {
		return ReadAnswer{}, err
	}
	s.Log.Info("read checkpoint", "dataSet", d.String(), "run", cp.Run, "segments", len(answer.Parts))
	return answer, nil
}
