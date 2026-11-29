package reader

import (
	"context"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archivebucket"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/s3"
)

// pollArchive measures an archive bucket in its own bucket, with a client of the bucket's site: when its newest object
// arrived, under today's and yesterday's dates of every source, beside the copier's window as its interval, and the lock
// of each of those versions, against the retention its copy keeps too. A version is read with a HEAD of that version,
// never its body. When nothing arrived under those dates, the newest stays what it was, so its age grows: from the last
// poll, or after a restart from the newest earlier date that holds a version, up to the copier's scan.
func (r *Reader) pollArchive(ctx context.Context, l Location, t Target, seen map[string]bool) (*bucketPoll, bool, error) {
	client, a := t.Client, archive{t.Archive, t.Store}
	ds := a.DataSet(r.Platform.Cluster).String()
	key := l.Name + "|" + ds
	p := &bucketPoll{
		newest: map[string]float64{}, runs: map[string]string{}, labels: map[string]map[string]string{},
		interval: map[string]float64{}, wrong: map[string]float64{}, unread: map[string]int64{}, found: map[string]bool{ds: true},
		records: map[string]recordOf{}, tiers: map[string]string{},
	}
	dirs, err := client.Prefixes(ctx, a.store.Bucket, a.Prefix)
	if err != nil {
		return nil, false, err
	}
	today := r.Now().UTC().Truncate(24 * time.Hour)
	var newest time.Time
	complete := true
	for _, dir := range dirs {
		for _, date := range []time.Time{today.Add(-24 * time.Hour), today} {
			versions, err := client.ListVersions(ctx, a.store.Bucket, archivebucket.DatePrefix(dir, date))
			if err != nil {
				return nil, false, err
			}
			for _, v := range versions {
				if v.DeleteMarker {
					continue
				}
				if v.LastModified.After(newest) {
					newest = v.LastModified
				}
				if !r.judgeVersion(ctx, client, l, a, v, seen, p, key) {
					complete = false
				}
			}
		}
	}
	if newest.IsZero() {
		if previous := r.last[l.Name+"/"+a.store.Bucket]; previous != nil && previous.newest[key] > 0 {
			newest = time.Unix(int64(previous.newest[key]), 0).UTC()
		} else if newest, err = earlierNewest(ctx, client, a, dirs, today); err != nil {
			return nil, false, err
		}
	}
	if !newest.IsZero() {
		p.newest[key] = float64(newest.Unix())
		p.labels[key] = map[string]string{"dataset": ds, "location": l.Name}
		p.interval[key] = archivebucket.Interval.Seconds()
	}
	return p, complete, nil
}

// archive is an archive bucket with its store.
type archive struct {
	*config.ArchiveBucket
	store placement.Store
}

// earlierNewest is the newest arrival under the newest date before yesterday that holds a version, within the scan.
func earlierNewest(ctx context.Context, client *s3.Client, a archive, dirs []string, today time.Time) (time.Time, error) {
	for back := 2; back <= archivebucket.ScanDays; back++ {
		var newest time.Time
		for _, dir := range dirs {
			versions, err := client.ListVersions(ctx, a.store.Bucket, archivebucket.DatePrefix(dir, today.AddDate(0, 0, -back)))
			if err != nil {
				return time.Time{}, err
			}
			for _, v := range versions {
				if !v.DeleteMarker && v.LastModified.After(newest) {
					newest = v.LastModified
				}
			}
		}
		if !newest.IsZero() {
			return newest, nil
		}
	}
	return time.Time{}, nil
}

// judgeVersion reads one version's lock once; false when it could not.
func (r *Reader) judgeVersion(ctx context.Context, client *s3.Client, l Location, a archive, v s3.Version, seen map[string]bool, p *bucketPoll, key string) bool {
	id := l.Name + "/" + a.store.Bucket + "/" + v.Key + "?" + v.VersionID
	seen[id] = true
	kind, done := r.checked[id]
	if !done {
		h, err := client.HeadVersion(ctx, a.store.Bucket, v.Key, v.VersionID)
		if err != nil {
			r.Log.Warn("lock check failed", "location", l.Name, "bucket", a.store.Bucket, "error", err.Error())
			p.unread[key]++
			return false
		}
		kind = Judge(h, v.LastModified, a.store.Days, r.Tolerance)
		r.checked[id] = kind
		if kind != "" {
			r.Log.Warn("object lock is not its repository's", "location", l.Name, "dataSet", a.DataSet(r.Platform.Cluster).String(), "kind", kind)
		}
	}
	if kind != "" {
		p.wrong[key+"|"+kind]++
	}
	return true
}
