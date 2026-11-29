package offline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Yoink-Backup/yoink/internal/release"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
)

type pointCopy struct {
	location
	client *s3.Client
	backup repository.Backup
}

type selectedPoint struct {
	attested bool
	manifest *repository.Manifest
	data     []byte
	copies   pointSites
}

// selectCopies resolves time across all visible repositories before trying any payload.
// Run IDs are UTC timestamps in the historical format, scoped by cluster and DataSet.
func (e *Env) selectCopies(ctx context.Context, locations []site, namespace, name, cluster, run string, when time.Time) ([]pointCopy, error) {
	var copies []pointCopy
	var latest time.Time
	var discoveredCluster string
	var failed int
	for _, loc := range locations {

		prefix := ""
		if cluster != "" {
			d := repository.DataSet{Cluster: cluster, Namespace: namespace, Name: name}
			if err := d.Validate(); err != nil {
				return nil, err
			}
			prefix = d.Prefix()
		}
		objects, err := loc.list(ctx, prefix)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			fmt.Fprintf(e.Err, "warning: could not list %s: %v\n", loc, err)
			failed++
			continue
		}
		for ds, backups := range repository.Catalog(objects) {
			if ds.Namespace != namespace || ds.Name != name || (cluster != "" && ds.Cluster != cluster) {
				continue
			}
			if discoveredCluster != "" && ds.Cluster != discoveredCluster {
				return nil, fmt.Errorf("%s/%s has backups of several clusters: name one with --cluster", namespace, name)
			}
			discoveredCluster = ds.Cluster
			for _, b := range backups {
				if (run != "" && run != b.Run) || (!when.IsZero() && b.Time.After(when)) || b.Time.Before(latest) {
					continue
				}
				if b.Time.After(latest) {
					copies = nil
					latest = b.Time
				}
				copies = append(copies, pointCopy{loc.location, loc.client, b})
			}
		}
	}
	if failed == len(locations) {
		return nil, errors.New("none of the requested repositories could be listed")
	}
	if failed > 0 {
		if cluster == "" {
			return nil, errors.New("partial catalog: name the DataSet's cluster with --cluster")
		}
		fmt.Fprintln(e.Err, "warning: partial catalog; freshness and copy coverage cannot be confirmed at every site")
	}
	if len(copies) == 0 {
		return nil, fmt.Errorf("no complete backup matches the requested point for %s/%s in the reachable repositories", namespace, name)
	}
	return copies, nil
}

// Replication copies exact manifest bytes. Disagreement between readable manifests
// for the selected ID must be reported before writing anything to the restore target.
func (e *Env) readPoint(ctx context.Context, copies []pointCopy) (selectedPoint, error) {
	var point selectedPoint
	var lastErr error
	for _, c := range copies {
		data, err := repository.BucketGetter(c.client, c.bucket, c.backup)(ctx, repository.ManifestName)
		var m *repository.Manifest
		if err == nil {
			m, err = repository.ReadManifest(data)
		}
		if err == nil && (m.Run != c.backup.Run || m.DataSet != c.backup.DataSet) {
			return point, fmt.Errorf("manifest identity differs from catalog at %s for %s", c.location, c.backup.Dir)
		}
		if err != nil {
			if ctx.Err() != nil {
				return point, ctx.Err()
			}
			lastErr = err
			fmt.Fprintf(e.Err, "warning: unreadable manifest for %s at %s: %v\n", c.backup.Dir, c.location, err)
			continue
		}
		if point.manifest != nil && !bytes.Equal(point.data, data) {
			return point, fmt.Errorf("conflicting manifests for %s at %s and %s", c.backup.Dir,
				point.copies[0].location, c.location)
		}
		if point.manifest == nil {
			point.manifest, point.data = m, data
		}
		point.copies = append(point.copies, c)
	}
	if point.manifest == nil {
		return point, fmt.Errorf("no readable manifest for %s: %w", copies[0].backup.Dir, lastErr)
	}
	if advice := release.FormatAdvice(point.manifest.Format); advice != "" {
		fmt.Fprintln(e.Err, "warning: "+advice)
	}
	return point, nil
}
