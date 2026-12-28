package reader_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// madeStore is a repository whose listings are made up as they are asked for, so that the heap holds of them what its
// reader keeps: r60 holds one data set's objects, r30 one point, which references them.
type madeStore struct {
	store.Store
	bucket   string
	days     int
	objects  int
	manifest []byte
	at       time.Time
}

const madeRun = "20261124t040000z"

func (s madeStore) Walk(_ context.Context, prefix string, each func(store.Object) error) error {
	d := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"}
	give := func(key string, size int64, at time.Time) error {
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		return each(store.Object{Key: key, Size: size, LastModified: at, ETag: fmt.Sprintf(`"%032x"`, len(key)), MD5: fmt.Sprintf("%032x", len(key))})
	}
	switch {
	case strings.HasSuffix(s.bucket, "-r60"):
		for i := range s.objects {
			if err := give(fmt.Sprintf("%sobjects/%032x/00000.age", d.Prefix(), i), 1<<20, s.at); err != nil {
				return err
			}
		}
	case strings.HasSuffix(s.bucket, "-r30"):
		dir, err := d.BackupDir(madeRun)
		if err != nil {
			return err
		}
		if err := give(dir+"data/00000.age", 3, s.at); err != nil {
			return err
		}
		return give(dir+repository.ManifestName, int64(len(s.manifest)), s.at)
	}
	return nil
}

func (s madeStore) List(ctx context.Context, prefix string) ([]store.Object, error) {
	var out []store.Object
	err := s.Walk(ctx, prefix, func(o store.Object) error {
		out = append(out, o)
		return nil
	})
	return out, err
}

func (s madeStore) Head(context.Context, string, string) (store.Info, error) {
	return store.Info{LastModified: s.at, Lock: store.Lock{Mode: store.Compliance, Until: s.at.AddDate(0, 0, s.days)}}, nil
}

func (s madeStore) Get(context.Context, string, string, string, int64) ([]byte, error) {
	return bytes.Clone(s.manifest), nil
}

// A poll holds of an objects repository's listing a few tens of bytes per object, and of its locks still to read their
// keys: two sites of 100,000 objects, referenced by a point each, stay under 56 MiB over a first and a second poll.
func TestAPollDoesNotHoldItsListings(t *testing.T) {
	const bound, objects, references = 56 << 20, 100000, 60000
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	d := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"}
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	m := repository.Manifest{Format: 1, Kind: "bucket", DataSet: d, Run: madeRun, Tier: "T2", IntervalSeconds: 86400, Recipients: []string{"age1x"},
		Payload: repository.Payload{Parts: []repository.Part{{Name: "data/00000.age", Size: 3, SHA256: "x"}}}}
	for i := range references {
		m.References, m.ReferencePartCounts = append(m.References, fmt.Sprintf("%032x", i)), append(m.ReferencePartCounts, 1)
	}
	manifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	m.References, m.ReferencePartCounts = nil, nil
	locations, err := reader.Locations(placementtest.Read(t, placementtest.Pair()), func(_ string, st placement.Store) (store.Store, error) {
		days, err := strconv.Atoi(st.Bucket[strings.LastIndex(st.Bucket, "-r")+2:])
		return madeStore{bucket: st.Bucket, days: days, objects: objects, manifest: manifest, at: at}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &reader.Reader{Platform: platform, Tolerance: 15 * time.Minute, Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Locations: locations}
	runtime.GC()
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	base, peak := sample[0].Value.Uint64(), uint64(0)
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			metrics.Read(sample)
			if now := sample[0].Value.Uint64(); now > base {
				peak = max(peak, now-base)
			}
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	r.Poll(t.Context())
	r.Poll(t.Context())
	close(done)
	<-stopped
	f := r.Findings().DataSets[d.Namespace+"/"+d.Name]["region-a"]
	if f.LatestPoint == nil || f.LatestPoint.State != repository.CopyVisible || f.Unread != 0 || len(f.Wrong) > 0 && f.Wrong["shorter"]+f.Wrong["longer"] > 0 {
		t.Fatalf("findings: %+v", f)
	}
	t.Logf("peak heap %.1f MiB", float64(peak)/(1<<20))
	if peak > bound {
		t.Errorf("the polls held %.1f MiB, more than %d MiB", float64(peak)/(1<<20), bound>>20)
	}
}
