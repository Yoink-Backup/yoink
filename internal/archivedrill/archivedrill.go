// Package archivedrill is the restore test of an archive bucket's copies (package archivebucket): at each copy of its
// plan beyond the bucket, it fetches the newest point that holds any version, decrypts it with the
// namespace's key, which the broker hands only to the drill, and checks every version the tar holds against its source version by size and SHA-256,
// in memory, so no decrypted byte is written anywhere. It writes a dated record of type drill into the data set's place
// of the records' repository, through the broker's grant, as every restore test does, and prints only counts.
package archivedrill

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archivebucket"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// Drill tests the copies of a cluster's archive buckets.
type Drill struct {
	Cluster string
	// Client is a client of a store with the drill's key of a site: the copy's own site, or the archive bucket's
	// source site (config.Source.KeySite)
	Client func(site string, st placement.Store) (*s3.Client, error)
	Broker *broker.DrillClient
	HTTP   *http.Client // uploads the record with the broker's grant
	// Version is this program's, which the record names
	Version string
	Now     func() time.Time
	Out     io.Writer
}

// searchDays is how many days of copies back the drill looks for one that holds a version.
const searchDays = 3

// archive is an archive bucket with the clients of its source and of the copy the drill tests.
type archive struct {
	*config.ArchiveBucket
	source       *s3.Client
	sourceBucket string
	remote       *s3.Client
	remoteBucket string
}

// Run tests the newest point of one archive bucket at every copy of its plan beyond the bucket itself, the copy the
// copier makes the points in (config.Source.Made) and those it copies them on to, and records each test, naming the
// copy's site; the error says which failed and why.
func (d *Drill) Run(ctx context.Context, s config.Source) ([]worker.Record, error) {
	var recs []worker.Record
	var errs []error
	last := ""
	for _, cp := range s.Plan.Copies {
		if cp.Captured() {
			continue
		}
		rec, err := d.runCopy(ctx, s, cp, last)
		recs, last = append(recs, rec), rec.Run
		if err != nil {
			errs = append(errs, fmt.Errorf("copy %s at %s: %w", cp.Name, cp.Site.Name, err))
		}
	}
	return recs, errors.Join(errs...)
}

// runCopy tests the newest point at one copy and records it, under a run after the previous record's.
func (d *Drill) runCopy(ctx context.Context, s config.Source, cp placement.Copy, previous string) (worker.Record, error) {
	ds := s.DataSet
	started := d.Now().UTC()
	if at, err := repository.RunTime(previous); err == nil && !started.After(at.Add(time.Second-1)) {
		started = at.Add(time.Second) // each record has a run of its own
	}
	rec := worker.Record{
		Schema: api.RecordSchema, Type: "drill", Version: d.Version, Run: repository.NewRun(started), Cluster: ds.Cluster,
		Namespace: ds.Namespace, DataSet: ds.Name, Tier: s.Archive.Tier, Site: cp.Site.Name, Started: started, CopyDeleted: true,
	}
	a := archive{ArchiveBucket: s.Archive, sourceBucket: s.Capture.Store.Bucket, remoteBucket: cp.Store.Bucket}
	var err error
	if a.source, err = d.Client(s.KeySite, s.Capture.Store); err == nil {
		a.remote, err = d.Client(cp.Site.Name, cp.Store)
	}
	if err == nil {
		err = d.test(ctx, a, ds, &rec)
	}
	rec.Finished = d.Now().UTC()
	rec.RTOSeconds = rec.Finished.Sub(started).Seconds()
	rec.Result = "PASS"
	if err != nil {
		rec.Result = "FAIL"
	}
	if werr := d.writeRecord(ctx, ds, rec); werr != nil {
		return rec, errors.Join(err, fmt.Errorf("the record: %w", werr))
	}
	fmt.Fprintf(d.Out, "drill %s at %s run %s: %s\n", ds, cp.Site.Name, rec.Run, rec.Result)
	return rec, err
}

// check adds a check to the record and passes on its error.
func check(rec *worker.Record, name string, err error, detail string) error {
	c := worker.Check{Name: name, Result: "PASS", Detail: detail}
	if err != nil {
		c.Result = "FAIL"
		if c.Detail == "" {
			c.Detail = err.Error()
		}
	}
	rec.Checks = append(rec.Checks, c)
	return err
}

func (d *Drill) test(ctx context.Context, a archive, ds repository.DataSet, rec *worker.Record) error {
	b, m, err := d.newest(ctx, a, ds)
	if err := check(rec, "fetch", err, ""); err != nil {
		return err
	}
	rec.Backup = b.Run
	rec.DataAgeSeconds = rec.Started.Sub(m.Started).Seconds()
	id, err := d.Broker.Identity(ctx, ds.Namespace, ds.Name)
	if err := check(rec, "key", err, ""); err != nil {
		return err
	}
	matched, total, err := d.compare(ctx, a, b, m, id)
	if err == nil && strconv.Itoa(total) != m.Checks["objects"] {
		err = fmt.Errorf("the copy holds %d versions, its manifest says %s", total, m.Checks["objects"])
	}
	detail := fmt.Sprintf("%d of %d versions match their source", matched, total)
	fmt.Fprintf(d.Out, "%s: run %s, %s\n", ds, b.Run, detail)
	if err == nil && matched != total {
		err = errors.New(detail)
	}
	return check(rec, "versions", err, detail)
}

// newest is the newest copy that holds any version, within the last days.
func (d *Drill) newest(ctx context.Context, a archive, ds repository.DataSet) (repository.Backup, *repository.Manifest, error) {
	today := d.Now().UTC().Truncate(24 * time.Hour)
	for back := 0; back < searchDays; back++ {
		prefix := ds.Prefix() + "backups/" + today.AddDate(0, 0, -back).Format("2006/01/02/")
		objects, err := a.remote.List(ctx, a.remoteBucket, prefix)
		if err != nil {
			return repository.Backup{}, nil, err
		}
		backups := repository.Catalog(objects)[ds]
		for i := len(backups) - 1; i >= 0; i-- {
			data, err := a.remote.Get(ctx, a.remoteBucket, backups[i].Dir+repository.ManifestName, 4<<20)
			if err != nil {
				return repository.Backup{}, nil, err
			}
			m, err := repository.ReadManifest(data)
			if err != nil {
				return repository.Backup{}, nil, fmt.Errorf("the manifest of run %s: %w", backups[i].Run, err)
			}
			if m.Kind == archivebucket.Kind && m.Checks["objects"] != "0" {
				return backups[i], m, nil
			}
		}
	}
	return repository.Backup{}, nil, fmt.Errorf("no copy of %s in the last %d days holds a version", ds, searchDays)
}

// compare decrypts the copy and checks each version against its source: how many match, of how many.
func (d *Drill) compare(ctx context.Context, a archive, b repository.Backup, m *repository.Manifest, id *age.X25519Identity) (int, int, error) {
	source := a.source
	pr, pw := io.Pipe()
	fetched := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, repository.BucketGetter(a.remote, a.remoteBucket, b), m, pw, id)
		_ = pw.CloseWithError(err)
		fetched <- err
	}()
	matched := 0
	total, _, err := archivebucket.Read(pr, func(e archivebucket.Entry, body io.Reader) error {
		copied := sha256.New()
		n, err := io.Copy(copied, body)
		if err != nil {
			return err
		}
		original, err := source.GetVersion(ctx, a.sourceBucket, e.Key, e.Version, e.Size+1)
		if err != nil {
			return fmt.Errorf("read a source version: %w", err)
		}
		if sum := sha256.Sum256(original); n == int64(len(original)) && string(sum[:]) == string(copied.Sum(nil)) {
			matched++
		}
		return nil
	})
	if err == nil {
		// the rest after the tar's end, so that the payload's own check at its end runs
		_, err = io.Copy(io.Discard, pr)
	}
	_ = pr.CloseWithError(err)
	if ferr := <-fetched; ferr != nil {
		return matched, total, ferr
	}
	return matched, total, err
}

func (d *Drill) writeRecord(ctx context.Context, ds repository.DataSet, rec worker.Record) error {
	body, err := json.MarshalIndent(rec, "", " ")
	if err != nil {
		return err
	}
	return d.Broker.WriteRecord(ctx, d.HTTP, ds.Namespace, ds.Name, rec.Run, body)
}
