package reader

import (
	"context"
	"time"
)

// pollSnapshots measures a snapshot repository in its own bucket: when its latest object, which the engine rewrites with
// every new state, was written, beside a day as its interval. When it cannot be found the newest stays what it was.
func (r *Reader) pollSnapshots(ctx context.Context, l Location, t Target) (*bucketPoll, bool, error) {
	client, sr, bucket := t.Client, t.Snapshot, t.Store.Bucket
	ds := sr.DataSet(r.Platform.Cluster).String()
	key := l.Name + "|" + ds
	p := &bucketPoll{
		newest: map[string]float64{}, runs: map[string]string{}, labels: map[string]map[string]string{},
		interval: map[string]float64{}, wrong: map[string]float64{}, unread: map[string]int64{}, found: map[string]bool{ds: true},
		records: map[string]recordOf{}, tiers: map[string]string{},
	}
	versions, err := client.ListVersions(ctx, bucket, sr.Prefix+sr.Latest)
	if err != nil {
		return nil, false, err
	}
	var newest time.Time
	for _, v := range versions {
		if v.Key == sr.Prefix+sr.Latest && v.Latest && !v.DeleteMarker {
			newest = v.LastModified
		}
	}
	if previous := r.last[l.Name+"/"+bucket]; newest.IsZero() && previous != nil && previous.newest[key] > 0 {
		newest = time.Unix(int64(previous.newest[key]), 0).UTC()
	}
	if !newest.IsZero() {
		p.newest[key] = float64(newest.Unix())
		p.labels[key] = map[string]string{"dataset": ds, "location": l.Name}
		p.interval[key] = (24 * time.Hour).Seconds()
	}
	return p, true, nil
}
