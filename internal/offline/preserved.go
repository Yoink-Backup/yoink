package offline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

// A preservation lies below <cluster>/<namespace>/<uid>/ of its class's bucket, its points and the objects they
// reference together (repository.PreservationPrefix).

// preservationsIn are the preservations whose records a site lists, as their prefixes.
func preservationsIn(ctx context.Context, s site) ([]string, error) {
	objects, err := s.list(ctx, "")
	if err != nil {
		return nil, err
	}
	var prefixes []string
	for _, o := range objects {
		if prefix, ok := strings.CutSuffix(o.Key, "/"+repository.PreservationRecordName); ok && strings.Count(prefix, "/") == 2 {
			prefixes = append(prefixes, prefix+"/")
		}
	}
	return prefixes, nil
}

// preservedSites narrows every site to one preservation's copy, of the namespace and, unless empty, the cluster; sites
// that do not hold it are left out.
func (e *Env) preservedSites(ctx context.Context, locations []site, cluster, namespace, uid string) ([]site, error) {
	var out []site
	var unlisted []error
	for _, l := range locations {
		prefixes, err := preservationsIn(ctx, l)
		if err != nil {
			terminal.Warn(e.Err, "could not list %s: %v", l, err)
			unlisted = append(unlisted, err)
			continue
		}
		for _, prefix := range prefixes {
			parts := strings.Split(prefix, "/")
			if (cluster != "" && parts[0] != cluster) || parts[1] != namespace || parts[2] != uid {
				continue
			}
			l.repo = store.Below(l.repo, prefix)
			l.objectStore = l.repo
			l.url = strings.TrimSuffix(l.url, "/") + "/" + prefix
			out = append(out, l)
			break
		}
	}
	if len(out) == 0 {
		return nil, errors.Join(append([]error{fmt.Errorf("no listed bucket holds preservation %s of namespace %s", uid, namespace)}, unlisted...)...)
	}
	return out, nil
}

// preservationStatus prints what preservation buckets hold, one line per preservation.
func (e *Env) preservationStatus(ctx context.Context, locations []site) error {
	table := terminal.Table{Header: []string{"PRESERVATION", "CLUSTER", "DATA SET", "RUN", "REGION", "BUCKET", "REQUESTED", "BY", "POINT COMPLETE", "REASON"}}
	failed := 0
	for _, l := range locations {
		prefixes, err := preservationsIn(ctx, l)
		if err != nil {
			terminal.Fail(e.Err, fmt.Errorf("%s: %v", l, err))
			failed++
			continue
		}
		for _, prefix := range prefixes {
			record, complete, err := readPreservation(ctx, store.Below(l.repo, prefix))
			if err != nil {
				terminal.Fail(e.Err, fmt.Errorf("%s: %s: %v", l, prefix, err))
				failed++
				continue
			}
			has := terminal.Cell{Text: "no", Tone: terminal.Caution}
			if complete {
				has = terminal.Cell{Text: "yes", Tone: terminal.Good}
			}
			// the record's words are printed quoted, so that none moves the terminal or forges a line
			row := terminal.Cells(record.UID, record.Cluster, record.Namespace+"/"+record.DataSet, record.Run, l.region, l.bucket,
				record.Created.Format(time.RFC3339), strconv.Quote(record.RequestedBy))
			table.Add(append(row, has, terminal.Cell{Text: strconv.Quote(record.Reason)})...)
		}
	}
	if err := table.Write(e.Out); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d buckets or preservations could not be read", failed)
	}
	return nil
}

// readPreservation reads a preservation's record and says whether its point's manifest, written last, lies beside it.
func readPreservation(ctx context.Context, s store.Store) (repository.PreservationRecord, bool, error) {
	var record repository.PreservationRecord
	body, err := s.Open(ctx, repository.PreservationRecordName, "")
	if err != nil {
		return record, false, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, 16<<10))
	if err != nil {
		return record, false, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, false, err
	}
	dir, err := repository.DataSet{Cluster: record.Cluster, Namespace: record.Namespace, Name: record.DataSet}.BackupDir(record.Run)
	if err != nil {
		return record, false, err
	}
	manifests, err := s.List(ctx, dir+repository.ManifestName)
	return record, len(manifests) > 0, err
}
