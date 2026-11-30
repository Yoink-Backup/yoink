package broker

import (
	"context"
	"net/http"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Stored asks what the objects repository holds of several objects a seal's run would store, by the IDs it derived
// (repository.DerivedObjectID): an earlier attempt of the data set may have stored them.
type Stored struct {
	DataSet string   `json:"dataSet"`
	Run     string   `json:"run"`
	IDs     []string `json:"ids"`
}

// StoredObject is what the objects repository holds of one ID: the object's record, which its seal writes after its
// last part and which only the namespace's key opens, or, without a record, whether any part of it exists.
type StoredObject struct {
	Record []byte `json:"record,omitempty"`
	Used   bool   `json:"used,omitempty"`
}

// StoredAnswer holds what is stored per ID and the namespace's identity, which opens the records.
type StoredAnswer struct {
	Objects  map[string]StoredObject `json:"objects"`
	Identity string                  `json:"identity"`
}

// MaxRecord bounds a stored object's record.
const MaxRecord = 64 << 10

// stored answers a seal of its own current run what the objects repository holds of the IDs, with one check of the
// run: the record of each, or whether its first part exists without one.
func (s *Server) stored(ctx context.Context, namespace string, in Stored) (StoredAnswer, error) {
	if len(in.IDs) == 0 || len(in.IDs) > MaxUploads {
		return StoredAnswer{}, refuse(http.StatusBadRequest, "objects", "%d objects: 1 to %d a request", len(in.IDs), MaxUploads)
	}
	for _, id := range in.IDs {
		if !repository.IsObjectID(id) {
			return StoredAnswer{}, refuse(http.StatusBadRequest, "name", "%q is no object ID", id)
		}
	}
	d, err := s.dataSet(ctx, namespace, in.DataSet)
	if err != nil {
		return StoredAnswer{}, err
	}
	if err := s.fresh(in.Run); err != nil {
		return StoredAnswer{}, err
	}
	c, err := s.writer(s.Config.ObjectBucket)
	if err != nil {
		return StoredAnswer{}, err
	}
	answer := StoredAnswer{Objects: make(map[string]StoredObject, len(in.IDs))}
	for _, id := range in.IDs {
		key, _ := d.ObjectRecordKey(id)
		record, err := c.Get(ctx, key, "", "", MaxRecord)
		switch {
		case err == nil:
			answer.Objects[id] = StoredObject{Record: record}
			continue
		case store.StatusOf(err) != http.StatusNotFound:
			return StoredAnswer{}, store.Keyless(err)
		}
		part, _ := d.ObjectPartKey(repository.ObjectPartName(id, 0))
		_, err = c.Head(ctx, part, "")
		switch {
		case err == nil:
			answer.Objects[id] = StoredObject{Used: true}
		case store.StatusOf(err) != http.StatusNotFound:
			return StoredAnswer{}, store.Keyless(err)
		default:
			answer.Objects[id] = StoredObject{}
		}
	}
	master, err := s.master()
	if err != nil {
		return StoredAnswer{}, err
	}
	identity, err := repository.NamespaceIdentity(master, s.Config.Cluster, namespace)
	if err != nil {
		return StoredAnswer{}, err
	}
	answer.Identity = identity.String()
	s.Log.Info("stored", "dataSet", d.String(), "run", in.Run, "objects", len(in.IDs))
	return answer, nil
}
