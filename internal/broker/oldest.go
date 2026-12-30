package broker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/parallel"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// OldestRequest asks for a data set's oldest kept points, one per set of frozen declarations, for the replacement
// checks.
type OldestRequest struct {
	Namespace string `json:"namespace"`
	DataSet   string `json:"dataSet"`
}

// OldestPoint is the oldest kept point of one set of frozen declarations: its ID, its run and what its catalog froze.
type OldestPoint struct {
	Point     string                     `json:"point"`
	Run       string                     `json:"run"`
	Procedure *procedure.FrozenProcedure `json:"procedure,omitempty"`
	Runtimes  []procedure.FrozenRuntime  `json:"runtimes,omitempty"`
}

// OldestAnswer holds the points, oldest first, why the broker cannot tell which points are kept (Why), or which point it
// could not read (Failed): it names the run alone, and the broker's log says the cause.
type OldestAnswer struct {
	Points []OldestPoint `json:"points,omitempty"`
	Why    string        `json:"why,omitempty"`
	Failed string        `json:"failed,omitempty"`
}

// catalogReads is how many catalogs a listing of the oldest points reads at once: it reads one per kept point.
const catalogReads = 8

// oldestPoints names, among the points pickPoint picks from, the oldest of each distinct procedure generation and set of
// runtimes their catalogs froze, so the coordinator finds the oldest point a replacement takes over however few Backups
// the cluster still holds. It serves the coordinator only.
func (s *Server) oldestPoints(ctx context.Context, in OldestRequest) (OldestAnswer, error) {
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: in.Namespace, Name: in.DataSet}
	if err := d.Validate(); err != nil {
		return OldestAnswer{}, refuse(http.StatusBadRequest, "name", "%v", err)
	}
	c, backups, why, err := s.keptPoints(ctx, d)
	if err != nil || why != "" {
		return OldestAnswer{Why: why}, err
	}
	type read struct {
		retired  bool
		key      string
		point    OldestPoint
		checksum string
		err      error
	}
	reads := make([]read, len(backups))
	err = parallel.Each(ctx, len(backups), catalogReads, func(ctx context.Context, i int) error {
		r := &reads[i]
		data, err := c.Get(ctx, backups[i].Dir+repository.CatalogName, "", "", maxCatalog)
		if err != nil {
			r.err = err
			return nil
		}
		if r.retired, r.err = retiredFormat(data); r.retired || r.err != nil {
			return nil
		}
		var catalog enrollment.CaptureCatalog
		if r.err = json.Unmarshal(data, &catalog); r.err != nil {
			return nil
		}
		r.point.Procedure, r.point.Runtimes = procedure.Frozen(catalog)
		key, err := json.Marshal(r.point)
		r.key, r.err, r.checksum = string(key), err, fmt.Sprintf("sha256:%x", sha256.Sum256(data))
		return nil
	})
	if err != nil {
		return OldestAnswer{}, err
	}
	var answer OldestAnswer
	seen := map[string]bool{}
	for i, b := range backups {
		r := reads[i]
		// an unreadable point could be the oldest of any declaration: no other is named in its place
		unreadable := func(what string, err error) (OldestAnswer, error) {
			s.Log.Error("oldest", "dataSet", d.String(), "run", b.Run, "unreadable", what, "error", err)
			return OldestAnswer{Failed: fmt.Sprintf("the %s of the point of run %s cannot be read", what, b.Run)}, nil
		}
		if r.err != nil {
			return unreadable("catalog", r.err)
		}
		if r.retired || seen[r.key] {
			continue
		}
		data, err := c.Get(ctx, b.Dir+repository.ManifestName, "", "", maxManifest)
		if err != nil {
			return unreadable("manifest", err)
		}
		m, _, err := repository.ReadManifestCompact(data)
		if err != nil {
			return unreadable("manifest", err)
		}
		if m.Kind != repository.KindProcedure || m.Payload.Format != repository.PointArchive {
			continue
		}
		if m.Checks["catalog"] != r.checksum {
			return unreadable("catalog", fmt.Errorf("it differs from the manifest"))
		}
		seen[r.key] = true
		r.point.Point, r.point.Run = repository.PointID(data), b.Run
		answer.Points = append(answer.Points, r.point)
	}
	s.Log.Info("oldest", "dataSet", d.String(), "points", len(answer.Points))
	return answer, nil
}
