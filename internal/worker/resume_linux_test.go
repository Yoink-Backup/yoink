package worker_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// checkpointKeys are the checkpoint segments in the points repository.
func checkpointKeys(p *platform) []string {
	var out []string
	for _, k := range p.srv.Keys(siteABackups) {
		if strings.Contains(k, "/checkpoint/") {
			out = append(out, k)
		}
	}
	return out
}

// waitForCheckpoint waits until the points repository holds a checkpoint segment.
func waitForCheckpoint(t *testing.T, p *platform) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); len(checkpointKeys(p)) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the stream server wrote no checkpoint while the step wrote")
		}
	}
}

// carryAll carries every listed file.
func carryAll(carryable []dirtar.File) []member {
	var ms []member
	for _, f := range carryable {
		ms = append(ms, member{carry: &f})
	}
	return ms
}

// manifestOf is a sealed point's manifest.
func manifestOf(t *testing.T, p *platform, sealed worker.Sealed) *repository.Manifest {
	t.Helper()
	ds := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "orders"}
	key, err := ds.ObjectKey(sealed.Run, repository.ManifestName)
	if err != nil {
		t.Fatal(err)
	}
	m, err := repository.ReadManifest(p.srv.Object(siteABackups, key).Body)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The first capture of a directory too large for one run ends before its seal: its stream server leaves a checkpoint of
// the files it stored whole, while the step writes and when the stream breaks. The run is no point. The next capture
// lists those files to carry, carries them, writes only the rest and seals a complete point.
func TestADirectoryCaptureResumesFromTheFilesAnUnfinishedRunStored(t *testing.T) {
	p := streamPlatform(t)
	p.server.Now = runClock()
	p.server.Sealable = captured{"web-app/orders/orders-20261127t1200z": true, "web-app/orders/orders-20261128t1200z": true}
	bodies := map[string][]byte{"indices/a/blob": dumpLike(1, 3<<20), "indices/b/blob": dumpLike(2, 2<<20), "index-1": []byte("first index"),
		"indices/c/blob": dumpLike(3, 1<<20), "index-2": []byte("second index")}
	first := p.job(t, "web-app-seal")
	first.CheckpointFiles = 2
	_, _, err := sealDirectoryAs(t, p, first, "orders-20261127t1200z", func([]dirtar.File) []member {
		return []member{
			{name: "indices/a/blob", body: bodies["indices/a/blob"]}, {name: "indices/b/blob", body: bodies["indices/b/blob"]},
			// the checkpoint after two files, while the step still writes
			{wait: func() { waitForCheckpoint(t, p) }},
			{name: "index-1", body: bodies["index-1"]},
			{name: "indices/c/blob", body: bodies["indices/c/blob"][:300<<10], broken: true},
		}
	})
	if err == nil {
		t.Fatal("a broken stream was stored")
	}
	// the unfinished run is no point: no manifest, nothing a listing counts, nothing the newest-point read finds
	for _, k := range p.srv.Keys(siteABackups) {
		if strings.HasSuffix(k, "/"+repository.ManifestName) {
			t.Fatalf("an unfinished run wrote %s", k)
		}
	}
	if backups := repository.Catalog(objects(p.srv, siteABackups)); len(backups) != 0 {
		t.Fatalf("an unfinished run counts as %+v", backups)
	}
	if code, body := call(t, p, "web-app-seal", "/v1/read", broker.Read{DataSet: "orders"}); code != http.StatusNotFound {
		t.Fatalf("the newest point of a data set without one: %d %s", code, body)
	}
	if len(checkpointKeys(p)) < 2 {
		t.Fatalf("checkpoints %v: one while the step wrote, one when its stream broke", checkpointKeys(p))
	}

	before := storedObjects(p)
	carryable, second, err := sealDirectory(t, p, "orders-20261128t1200z", func(carryable []dirtar.File) []member {
		return append(carryAll(carryable), member{name: "indices/c/blob", body: bodies["indices/c/blob"]}, member{name: "index-2", body: bodies["index-2"]})
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(carryable); !slices.Equal(got, []string{"index-1", "indices/a/blob", "indices/b/blob"}) {
		t.Fatalf("the second capture could carry %v", got)
	}
	fresh := storedObjects(p) - before
	if fresh < 1 || fresh > 4 {
		t.Errorf("the second capture stored %d chunks for 1 MiB and a small file", fresh)
	}
	// the seal reads the checkpoint as well: what it reused of it, it did not store
	if m := manifestOf(t, p, second); m.Checks["chunksStored"] != fmt.Sprint(fresh) {
		t.Errorf("the point records %s chunks stored, the run stored %d", m.Checks["chunksStored"], fresh)
	}
	checkReadBack(t, p, second.Point, bodies)
}

// A file of a checkpoint whose stored chunks expire before a new point's retention would end is not offered, and a
// capture cannot carry it.
func TestACheckpointWhoseChunksExpireTooEarlyIsNotOffered(t *testing.T) {
	p := streamPlatform(t)
	p.server.Now = runClock()
	p.server.Sealable = captured{"web-app/orders/orders-20261127t1200z": true, "web-app/orders/orders-20261128t1200z": true}
	a := dumpLike(1, 1<<20)
	old := p.job(t, "web-app-seal")
	old.Now = func() time.Time { return time.Now().AddDate(0, 0, -repository.ReuseDays) }
	if _, _, err := sealDirectoryAs(t, p, old, "orders-20261127t1200z", func([]dirtar.File) []member {
		return []member{{name: "a", body: a}, {name: "b", body: a[:1000], broken: true}}
	}); err == nil {
		t.Fatal("a broken stream was stored")
	}
	if len(checkpointKeys(p)) == 0 {
		t.Fatal("the broken stream left no checkpoint")
	}
	listed, _, err := sealDirectory(t, p, "orders-20261128t1200z", func(carryable []dirtar.File) []member {
		return []member{{carry: &dirtar.File{Path: "a", Size: int64(len(a)), Digest: digestOf(a)}}}
	})
	if len(listed) != 0 || err == nil {
		t.Fatalf("a capture could carry %v of chunks that expire too early: %v", listed, err)
	}
}

// A checkpoint is newer than the newest point: of a file both hold, the checkpoint's version is offered.
func TestACheckpointsNewerVersionOfAFileIsOffered(t *testing.T) {
	p := streamPlatform(t)
	p.server.Now = runClock()
	p.server.Sealable = captured{"web-app/orders/orders-20261127t1200z": true, "web-app/orders/orders-20261128t1200z": true, "web-app/orders/orders-20261129t1200z": true}
	x1, x2, y := []byte("x, first version"), []byte("x, second version"), []byte("y")
	if _, _, err := sealDirectory(t, p, "orders-20261127t1200z", func([]dirtar.File) []member {
		return []member{{name: "x", body: x1}, {name: "y", body: y}}
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sealDirectory(t, p, "orders-20261128t1200z", func([]dirtar.File) []member {
		return []member{{name: "x", body: x2}, {name: "z", body: y, broken: true}}
	}); err == nil {
		t.Fatal("a broken stream was stored")
	}
	carryable, third, err := sealDirectory(t, p, "orders-20261129t1200z", carryAll)
	if err != nil {
		t.Fatal(err)
	}
	want := []dirtar.File{{Path: "x", Size: int64(len(x2)), Digest: digestOf(x2)}, {Path: "y", Size: int64(len(y)), Digest: digestOf(y)}}
	if !slices.Equal(carryable, want) {
		t.Fatalf("offered %+v", carryable)
	}
	checkReadBack(t, p, third.Point, map[string][]byte{"x": x2, "y": y})
}

// Only the seal account of the data set's namespace, for a data set with a Backup that is capturing, reads the
// newest checkpoint, for its own current run.
func TestOnlyTheDataSetsOwnSealAccountReadsItsCheckpoint(t *testing.T) {
	p := streamPlatform(t)
	p.server.Now = runClock()
	p.server.Reviewer = reviewer{"web-app-seal": "web-app/yoink-seal", "web-app-fetch": "web-app/yoink-fetch",
		"web-app-worker": "web-app/backup-worker", "shop-seal": "shop/yoink-seal"}
	p.server.Fetchable = restorable{}
	if _, _, err := sealDirectory(t, p, "orders-20261127t1200z", func([]dirtar.File) []member {
		return []member{{name: "a", body: []byte("a")}, {name: "b", body: []byte("b"), broken: true}}
	}); err == nil {
		t.Fatal("a broken stream was stored")
	}
	run := repository.NewRun(p.server.Now())
	code, body := call(t, p, "web-app-seal", "/v1/read", broker.Read{DataSet: "orders", Checkpoint: true, Run: run})
	var answer broker.ReadAnswer
	if code != http.StatusOK || json.Unmarshal([]byte(body), &answer) != nil || len(answer.Parts) == 0 || answer.Identity == "" {
		t.Fatalf("the seal read its checkpoint: %d %s", code, body)
	}
	for name := range answer.Parts {
		if !strings.HasPrefix(name, "checkpoint/") {
			t.Fatalf("a checkpoint read granted %s", name)
		}
	}
	for _, c := range []struct {
		token string
		read  broker.Read
	}{
		{"web-app-fetch", broker.Read{DataSet: "orders", Checkpoint: true, Run: run}},                                            // a fetch reads one point
		{"web-app-worker", broker.Read{DataSet: "orders", Checkpoint: true, Run: run}},                                           // no backup worker
		{"shop-seal", broker.Read{DataSet: "orders", Checkpoint: true, Run: run}},                                                // another namespace's
		{"web-app-seal", broker.Read{DataSet: "invoices", Checkpoint: true, Run: run}},                                           // no capturing Backup
		{"web-app-seal", broker.Read{DataSet: "orders", Checkpoint: true}},                                                       // no run
		{"web-app-seal", broker.Read{DataSet: "orders", Checkpoint: true, Run: "20200101t000000z"}},                              // no current run
		{"web-app-seal", broker.Read{DataSet: "orders", Checkpoint: true, Run: run, Point: "sha256:" + strings.Repeat("a", 64)}}, // a point
	} {
		if code, body := call(t, p, c.token, "/v1/read", c.read); code == http.StatusOK {
			t.Errorf("%s read %+v: %s", c.token, c.read, body)
		}
	}
}

// A checkpoint that cannot be read or decrypted is passed over: the capture reads every file, and its point is sealed.
func TestACaptureReadsEveryFileWhenTheCheckpointIsUnreadable(t *testing.T) {
	p := streamPlatform(t)
	p.server.Now = runClock()
	ds := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "orders"}
	key, err := ds.ObjectKey(repository.NewRun(time.Now().Add(-time.Minute)), repository.CheckpointName(0))
	if err != nil {
		t.Fatal(err)
	}
	p.srv.Store(siteABackups, key, []byte("no age file"), time.Now(), nil)
	a := []byte("a")
	listed, sealed, err := sealDirectory(t, p, "orders-20261127t1200z", func([]dirtar.File) []member { return []member{{name: "a", body: a}} })
	if err != nil || len(listed) != 0 {
		t.Fatalf("%v %v", listed, err)
	}
	checkReadBack(t, p, sealed.Point, map[string][]byte{"a": a})
}
