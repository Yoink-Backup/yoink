package offline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Yoink-Backup/yoink/internal/dsse"
	"github.com/Yoink-Backup/yoink/internal/release"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

type repositoryPoint struct {
	Version  int                `json:"version"`
	DataSet  repository.DataSet `json:"dataSet"`
	Run      string             `json:"run"`
	Size     int64              `json:"manifestSize"`
	Checksum string             `json:"manifestSHA256"`
}

// Verify the explicit selector before requesting a provider or escrow credential.
func readPointSelection(path string, keys []string, namespace, name, cluster, run string, when time.Time, selection string) (*repositoryPoint, error) {
	if path == "" && len(keys) == 0 && selection == "" {
		return nil, nil
	}
	if path == "" || len(keys) == 0 || !when.IsZero() {
		return nil, usageError{errors.New("exact point selection needs --point and --point-key and cannot use --at")}
	}
	raw, err := dsse.Read(path, "application/vnd.yoink.repository-point.v1+json", keys)
	if err != nil {
		return nil, err
	}
	if err := matchSelectedPoint(raw, selection); err != nil {
		return nil, err
	}
	var p repositoryPoint
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&p); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing signed point data")
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	if p.DataSet.Namespace != namespace || p.DataSet.Name != name || (cluster != "" && cluster != p.DataSet.Cluster) || (run != "" && run != p.Run) {
		return nil, errors.New("signed point differs from requested DataSet, cluster or run")
	}
	return &p, nil
}

func (p repositoryPoint) validate() error {
	if p.Version != 1 || p.Size <= 0 || p.Size > repository.PartSize+(1<<20) {
		return errors.New("invalid signed repository point")
	}
	sum, err := base64.StdEncoding.Strict().DecodeString(p.Checksum)
	if err != nil || len(sum) != sha256.Size || base64.StdEncoding.EncodeToString(sum) != p.Checksum {
		return errors.New("invalid manifest checksum")
	}
	if err := p.DataSet.Validate(); err != nil {
		return err
	}
	if _, err := repository.RunTime(p.Run); err != nil {
		return err
	}
	return nil
}

// An exact point can still be recovered when every current catalog entry is hidden.
// A site with a missing manifest may still supply parts authenticated by another site's manifest.
func (e *Env) readAttested(ctx context.Context, sites []site, p repositoryPoint) (selectedPoint, error) {
	point := selectedPoint{attested: true}
	dir, err := p.DataSet.BackupDir(p.Run)
	if err != nil {
		return point, err
	}
	backup := repository.Backup{DataSet: p.DataSet, Run: p.Run, Dir: dir}
	for _, site := range sites {
		if err := ctx.Err(); err != nil {
			return point, err
		}
		if site.accessErr != nil {
			fmt.Fprintf(e.Err, "warning: unavailable site %s: %v\n", site, site.accessErr)
			continue
		}
		point.copies = append(point.copies, pointCopy{site.location, site.client, backup})
		data, err := retainedVersion(ctx, site.client, site.bucket, dir+repository.ManifestName, p.Size, p.Checksum)
		if err != nil {
			fmt.Fprintf(e.Err, "warning: signed manifest unavailable at %s: %v\n", site, err)
			continue
		}
		if point.manifest != nil {
			continue
		}
		m, err := repository.ReadManifest(data)
		if err != nil {
			return point, err
		}
		if m.DataSet != p.DataSet || m.Run != p.Run {
			return point, errors.New("authenticated manifest identity differs from signed selector")
		}
		point.data, point.manifest = data, m
	}
	if err := ctx.Err(); err != nil {
		return point, err
	}
	if point.manifest == nil {
		return point, errors.New("no readable version matches the signed manifest at any requested site")
	}
	if advice := release.FormatAdvice(point.manifest.Format); advice != "" {
		fmt.Fprintln(e.Err, "warning: "+advice)
	}
	return point, nil
}

func (point selectedPoint) retainedPayload(dir string) repository.Getter {
	parts := make(map[string]repository.Part, len(point.manifest.Payload.Parts))
	for _, p := range point.manifest.Payload.Parts {
		parts[p.Name] = p
	}
	return func(ctx context.Context, name string) ([]byte, error) {
		p, ok := parts[name]
		if !ok {
			return nil, errors.New("part is absent from authenticated manifest")
		}
		return point.copies.readVersion(ctx, dir+name, p.Size, p.SHA256)
	}
}

// Recovery replicas have independent version IDs. A part missing at one site may still exist at another.
type pointSites []pointCopy

func (sites pointSites) readVersion(ctx context.Context, key string, size int64, checksum string) ([]byte, error) {
	var failures []error
	for _, site := range sites {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := retainedVersion(ctx, site.client, site.bucket, key, size, checksum)
		if err == nil {
			return data, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", site.location, err))
	}
	return nil, fmt.Errorf("no matching retained version at the requested sites: %w", errors.Join(failures...))
}

// objectPartReader tries the site that supplied the preceding verified part first.
// Each object has its own reader, so independent restores keep their configured site order.
type objectPartReader struct {
	sites     pointSites
	preferred int
}

func (r *objectPartReader) read(ctx context.Context, key string, size int64, checksum string) ([]byte, error) {
	var failures []error
	for offset := range r.sites {
		i := (r.preferred + offset) % len(r.sites)
		site := r.sites[i]
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if site.objects == "" {
			failures = append(failures, fmt.Errorf("%s: the objects repository of %s is not named: add --object-bucket %s/<bucket>, or objectBucket to its store profile", site.location, site.region, site.region))
			continue
		}
		data, err := retainedVersion(ctx, site.client, site.objects, key, size, checksum)
		if err == nil {
			r.preferred = i
			return data, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", site.location, err))
	}
	return nil, fmt.Errorf("no matching retained object version at the requested sites: %w", errors.Join(failures...))
}
