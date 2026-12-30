package broker

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A bucket data set's objects lie outside its runs, under objects/<id>/<part> of its place in the objects
// repository (Config.ObjectBucket, class r60): each version of a source object once per reuse window
// (repository.ReuseDays). The worker uploads a part with a grant of /v1/upload (the run's, If-None-Match) and reads parts
// back by version with /v1/objects. Nobody extends a lock: the objects repository's own lock outlasts every run that may
// reference a copy, and the writer key never deletes.

// ObjectRef names one version of an object's part in the data set's place.
type ObjectRef struct {
	Name      string `json:"name"` // objects/<id>/<nnnnn>.age
	VersionID string `json:"versionId"`
}

// Objects asks for a read grant of each of these parts. A Restore's fetch Job (the fetch account) names the
// procedure point an open Restore of its namespace asks for, and gets grants only of parts that point references, at
// the site the Restore names (Read).
type Objects struct {
	DataSet string      `json:"dataSet"`
	Point   string      `json:"point,omitempty"`
	Site    string      `json:"site,omitempty"`
	Objects []ObjectRef `json:"objects"`
}

// ObjectsAnswer holds a read grant per part, by name, and the namespace's key that decrypts them.
type ObjectsAnswer struct {
	Grants   map[string]store.Grant `json:"grants"`
	Identity string                 `json:"identity"`
	Site     string                 `json:"site,omitempty"` // the request's, as in ReadAnswer
}

// MaxObjects bounds the parts of one read request.
const MaxObjects = 500

func (s *Server) refs(d repository.DataSet, objects []ObjectRef) ([]string, error) {
	if len(objects) == 0 || len(objects) > MaxObjects {
		return nil, refuse(http.StatusBadRequest, "objects", "%d parts: 1 to %d a request", len(objects), MaxObjects)
	}
	keys := make([]string, len(objects))
	for i, o := range objects {
		key, err := d.ObjectPartKey(o.Name)
		if err != nil || o.VersionID == "" {
			return nil, refuse(http.StatusBadRequest, "name", "%q (version %q) is no part of %s", o.Name, o.VersionID, d.String())
		}
		keys[i] = key
	}
	return keys, nil
}

func (s *Server) objects(ctx context.Context, namespace string, in Objects) (ObjectsAnswer, error) {
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: namespace, Name: in.DataSet}
	if err := d.Validate(); err != nil {
		return ObjectsAnswer{}, refuse(http.StatusBadRequest, "name", "%v", err)
	}
	if in.Point == "" {
		return ObjectsAnswer{}, refuse(http.StatusBadRequest, "point", "the fetch account names the point whose objects it reads")
	}
	src, err := s.fetchable(ctx, namespace, in.DataSet, in.Point, in.Site)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	if src.Import != "" {
		return s.importedObjects(ctx, src, in)
	}
	c, err := s.backupsAt(in.Site)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	objects, err := s.objectsAt(in.Site)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	// a copy's references are read from that copy's own manifest
	key := "local\x00" + in.Site + "\x00" + s.Config.BackupBucket + "\x00" + d.Cluster + "\x00" + d.String() + "\x00" + in.Point
	refs := s.points.get(key, s.Now())
	if refs == nil {
		var references []repository.Reference
		_, _, m, err := s.findPoint(ctx, c, d, in.Point, readCompact(&references))
		if err != nil {
			return ObjectsAnswer{}, err
		}
		counts, err := partCounts(m, references, in.Point)
		if err != nil {
			return ObjectsAnswer{}, err
		}
		refs = &pointRefs{dataSet: d, counts: counts}
		s.points.put(key, refs, s.Now())
	}
	if err := referencedParts(refs.counts, in); err != nil {
		return ObjectsAnswer{}, err
	}
	keys, err := s.refs(d, in.Objects)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	answer := ObjectsAnswer{Grants: map[string]store.Grant{}, Site: in.Site}
	for i, key := range keys {
		g, err := objects.GrantGet(key, s.versionAt(in.Site, in.Objects[i].VersionID), s.Config.ReadFor)
		if err != nil {
			return ObjectsAnswer{}, err
		}
		answer.Grants[in.Objects[i].Name] = g
	}
	master, err := s.master()
	if err != nil {
		return ObjectsAnswer{}, err
	}
	id, err := repository.NamespaceIdentity(master, s.Config.Cluster, namespace)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	answer.Identity = id.String()
	return answer, nil
}

// importedObjects grants the reads of an imported point's referenced parts from the objects repository of the
// import's repository that holds the point, with the import's credential, and hands over the namespace's key from it.
func (s *Server) importedObjects(ctx context.Context, src Source, in Objects) (ObjectsAnswer, error) {
	place, err := s.importPlace(ctx, src.Import, src.DataSet, src.To)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	// kept only while the import still lists the repository the point was found in
	key := "import\x00" + src.Import + "\x00" + place.Spec.SourceCluster + "\x00" + src.DataSet + "\x00" + in.Point
	p := s.points.get(key, s.Now())
	if p == nil || !slices.Contains(place.Spec.Repositories, p.repo) {
		found, err := s.importedPoint(ctx, place, src.DataSet, in.Point)
		if err != nil {
			return ObjectsAnswer{}, err
		}
		counts, err := partCounts(found.m, found.references, in.Point)
		if err != nil {
			return ObjectsAnswer{}, err
		}
		p = &pointRefs{dataSet: found.dataSet, repo: found.repo, counts: counts}
		s.points.put(key, p, s.Now())
	}
	if err := referencedParts(p.counts, in); err != nil {
		return ObjectsAnswer{}, err
	}
	keys, err := s.refs(p.dataSet, in.Objects)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	if p.repo.ObjectBucket == "" {
		return ObjectsAnswer{}, refuse(http.StatusConflict, "objects", "the import names no objects repository of %s", p.repo.Bucket)
	}
	objects, err := s.openImport(p.repo, p.repo.ObjectBucket, place.Credentials)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	id, err := importIdentity(place, p.dataSet.Namespace)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	answer := ObjectsAnswer{Grants: map[string]store.Grant{}, Identity: id}
	for i, key := range keys {
		g, err := objects.GrantGet(key, in.Objects[i].VersionID, s.Config.ReadFor)
		if err != nil {
			return ObjectsAnswer{}, err
		}
		answer.Grants[in.Objects[i].Name] = g
	}
	return answer, nil
}

// readCompact is repository.ReadManifest for findPoint with the references put compact into refs.
func readCompact(refs *[]repository.Reference) func([]byte) (*repository.Manifest, error) {
	return func(data []byte) (m *repository.Manifest, err error) {
		m, *refs, err = repository.ReadManifestCompact(data)
		return m, err
	}
}

// partCounts are the part counts of the objects a point's manifest references (readCompact).
func partCounts(m *repository.Manifest, refs []repository.Reference, point string) (objectCounts, error) {
	if len(m.ReferencePartCounts) != len(refs) {
		return nil, refuse(http.StatusConflict, "objects", "point %s records no part counts of its objects", point)
	}
	return newObjectCounts(refs, m.ReferencePartCounts), nil
}

// referencedParts admits a fetch account's request for the parts of the point an open Restore of its namespace asks
// for: every part must be one the point's manifest references, within its recorded part count (counts, partCounts).
func referencedParts(counts objectCounts, in Objects) error {
	for _, o := range in.Objects {
		id, ok := repository.ObjectIDOf("/" + o.Name)
		var n int
		if !ok || !repository.IsObjectPartName(o.Name) {
			return refuse(http.StatusBadRequest, "name", "%q is no object part", o.Name)
		}
		if _, err := fmt.Sscanf(path.Base(o.Name), "%05d.age", &n); err != nil {
			return refuse(http.StatusBadRequest, "name", "%q is no object part", o.Name)
		}
		if count, ok := counts.of(id); !ok || n >= count {
			return refuse(http.StatusForbidden, "objects", "point %s references no part %s", in.Point, o.Name)
		}
	}
	return nil
}
