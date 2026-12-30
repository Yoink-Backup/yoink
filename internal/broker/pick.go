package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/drill"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// PickRequest asks for one of a data set's kept points for a restore test: the oldest (Select api.SelectOldest) or one
// by chance (api.SelectRandom). The same seed picks the same point, and the points whose run started before Before come
// first, so that points made later change no choice.
type PickRequest struct {
	Namespace string    `json:"namespace"`
	DataSet   string    `json:"dataSet"`
	Select    string    `json:"select"`
	Seed      string    `json:"seed"`
	Before    time.Time `json:"before"`
}

// PickAnswer is the picked point's ID and run, why no point qualifies (Why), or which point the pick could not read
// (Failed): it names the run alone, and the broker's log says the cause.
type PickAnswer struct {
	Point  string `json:"point,omitempty"`
	Run    string `json:"run,omitempty"`
	Why    string `json:"why,omitempty"`
	Failed string `json:"failed,omitempty"`
}

// keptPoints lists, oldest first, a data set's points of the capture site's repository that it surely keeps for
// drill.TestMargin more: a point's objects are locked for LockDays from its run, after which the storage may remove
// them. why is why the broker cannot tell which those are.
func (s *Server) keptPoints(ctx context.Context, d repository.DataSet) (c store.Store, kept []repository.Backup, why string, err error) {
	if s.Config.LockDays <= 0 {
		return nil, nil, "the broker is not told how long the backups' repository keeps a point (--backup-lock-days), so no older point is known to outlast its restore test", nil
	}
	if c, err = s.writer(s.Config.BackupBucket); err != nil {
		return nil, nil, "", err
	}
	objects, err := c.List(ctx, d.Prefix()+"backups/")
	if err != nil {
		return nil, nil, "", err
	}
	for _, b := range repository.Catalog(objects)[d] {
		if b.Time.AddDate(0, 0, s.Config.LockDays).After(s.Now().Add(drill.TestMargin)) {
			kept = append(kept, b)
		}
	}
	return c, kept, "", nil
}

// pickPoint picks a restorable procedure point for a restore test among the kept points (keptPoints). It serves the
// coordinator only, and answers with the point's name alone.
func (s *Server) pickPoint(ctx context.Context, in PickRequest) (PickAnswer, error) {
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: in.Namespace, Name: in.DataSet}
	if err := d.Validate(); err != nil {
		return PickAnswer{}, refuse(http.StatusBadRequest, "name", "%v", err)
	}
	if in.Seed == "" || (in.Select != api.SelectOldest && in.Select != api.SelectRandom) {
		return PickAnswer{}, refuse(http.StatusBadRequest, "pick", "a pick names its seed and selects the oldest or a random point")
	}
	c, kept, why, err := s.keptPoints(ctx, d)
	if err != nil || why != "" {
		return PickAnswer{Why: why}, err
	}
	// oldest first
	var older, newer []repository.Backup
	for _, b := range kept {
		switch {
		case in.Select == api.SelectOldest || b.Time.Before(in.Before):
			older = append(older, b)
		default:
			newer = append(newer, b)
		}
	}
	if in.Select == api.SelectRandom {
		run := func(b repository.Backup) string { return b.Run }
		older, newer = drill.Shuffle(older, in.Seed, run), drill.Shuffle(newer, in.Seed, run)
	}
	for _, b := range append(older, newer...) {
		// a point that cannot be read is what its restore test should reveal: no other is picked in its place
		unreadable := func(what string, err error) (PickAnswer, error) {
			s.Log.Error("pick", "dataSet", d.String(), "run", b.Run, "unreadable", what, "error", err)
			return PickAnswer{Failed: fmt.Sprintf("the %s of the point of run %s cannot be read", what, b.Run)}, nil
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
		catalog, err := c.Get(ctx, b.Dir+repository.CatalogName, "", "", maxCatalog)
		if err != nil {
			return unreadable("catalog", err)
		}
		retired, err := retiredFormat(catalog)
		if err != nil {
			return unreadable("catalog", err)
		}
		if retired {
			continue
		}
		s.Log.Info("pick", "dataSet", d.String(), "select", in.Select, "run", b.Run)
		return PickAnswer{Point: repository.PointID(data), Run: b.Run}, nil
	}
	return PickAnswer{Why: fmt.Sprintf("no complete point of a restorable format stays kept for another %s: the backups' repository keeps a point %d days from its run",
		drill.TestMargin, s.Config.LockDays)}, nil
}

// retiredFormat reports whether a point was captured in a format no restore reads any more: an artifact of type
// versionedObjectSet in the frozen procedure of its catalog.
func retiredFormat(data []byte) (bool, error) {
	var catalog struct {
		Procedure struct {
			Spec struct {
				Artifacts map[string]struct {
					Type string `json:"type"`
				} `json:"artifacts"`
			} `json:"spec"`
		} `json:"procedure"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return false, err
	}
	for _, a := range catalog.Procedure.Spec.Artifacts {
		if a.Type == "versionedObjectSet" {
			return true, nil
		}
	}
	return false, nil
}
