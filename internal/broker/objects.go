package broker

import (
	"context"
	"fmt"
	"net/http"
	"path"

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

// Objects asks for a read grant of each of these parts. A Restore's materialize Job (the fetch account) names the
// procedure point an open Restore of its namespace asks for, and gets grants only of parts that point references.
type Objects struct {
	DataSet string      `json:"dataSet"`
	Point   string      `json:"point,omitempty"`
	Objects []ObjectRef `json:"objects"`
}

// ObjectsAnswer holds a read grant per part, by name, and the namespace's key that decrypts them.
type ObjectsAnswer struct {
	Grants   map[string]store.Grant `json:"grants"`
	Identity string                 `json:"identity"`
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
	src, err := s.fetchable(ctx, namespace, in.DataSet, in.Point)
	if err != nil {
		return ObjectsAnswer{}, refuse(http.StatusForbidden, "data-set", "no open Restore of %s asks for %s: %v", d, in.Point, err)
	}
	if src.Import != "" {
		return s.importedObjects(ctx, src, in)
	}
	c, err := s.writer(s.Config.BackupBucket)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	objects, err := s.writer(s.Config.ObjectBucket)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	_, _, m, err := s.findPoint(ctx, c, d, in.Point)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	if err := referencedParts(m, in); err != nil {
		return ObjectsAnswer{}, err
	}
	keys, err := s.refs(d, in.Objects)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	answer := ObjectsAnswer{Grants: map[string]store.Grant{}}
	for i, key := range keys {
		g, err := objects.GrantGet(key, in.Objects[i].VersionID, s.Config.ReadFor)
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
	p, err := s.importedPoint(ctx, place, src.DataSet, in.Point)
	if err != nil {
		return ObjectsAnswer{}, err
	}
	if err := referencedParts(p.m, in); err != nil {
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

// referencedParts admits a fetch account's request for the parts of the point an open Restore of its namespace asks
// for: every part must be one the point's manifest references, within its recorded part count.
func referencedParts(m *repository.Manifest, in Objects) error {
	if len(m.ReferencePartCounts) != len(m.References) {
		return refuse(http.StatusConflict, "objects", "point %s records no part counts of its objects", in.Point)
	}
	counts := make(map[string]int, len(m.References))
	for i, id := range m.References {
		counts[id] = m.ReferencePartCounts[i]
	}
	for _, o := range in.Objects {
		id, ok := repository.ObjectIDOf("/" + o.Name)
		var n int
		if !ok || !repository.IsObjectPartName(o.Name) {
			return refuse(http.StatusBadRequest, "name", "%q is no object part", o.Name)
		}
		if _, err := fmt.Sscanf(path.Base(o.Name), "%05d.age", &n); err != nil {
			return refuse(http.StatusBadRequest, "name", "%q is no object part", o.Name)
		}
		if count, ok := counts[id]; !ok || n >= count {
			return refuse(http.StatusForbidden, "objects", "point %s references no part %s", in.Point, o.Name)
		}
	}
	return nil
}
