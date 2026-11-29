package reader_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var platform = config.Platform{Cluster: "steel", CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60"}

const dir = "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t040000z/"

// locations are the reader's locations of a placement, each store read with the stand-in's reader key of its site.
func locations(t *testing.T, srv *s3test.Server, p config.Platform, spec placementtest.Spec) []reader.Location {
	t.Helper()
	l, err := reader.Locations(p, placementtest.Read(t, spec), func(site string, st placement.Store) (store.Store, error) {
		return srv.Client(st.Region, "reader").Bucket(st.Bucket), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// setup is the two-site placement (placementtest.Pair) with its buckets, each readable by the reader.
func setup(t *testing.T) (*s3test.Server, *reader.Reader, *metrics.Registry) {
	t.Helper()
	srv := s3test.New(map[string]string{"reader": "r"})
	t.Cleanup(srv.Close)
	for site, prefix := range map[string]string{"region-a": "a", "region-b": "b"} {
		for class, days := range map[string]int{"r30": 30, "r60": 60, "r730": 730} {
			srv.AddBucket(prefix+"-"+class, site, days, map[string][]string{"reader": {s3test.Get, s3test.List}})
		}
	}
	r := &reader.Reader{
		Platform: platform, Tolerance: 15 * time.Minute, Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Locations: locations(t, srv, platform, placementtest.Pair()),
	}
	reg := &metrics.Registry{}
	r.Register(reg)
	return srv, r, reg
}

func manifest(t *testing.T) []byte {
	t.Helper()
	m := repository.Manifest{
		Format: 1, Kind: "postgres", DataSet: repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"},
		Run: "20261124t040000z", Tier: "T2", IntervalSeconds: 86400, Recipients: []string{"age1x"},
		Payload: repository.Payload{Parts: []repository.Part{{Name: "data/00000.age", Size: 3, SHA256: "x"}}},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func series(reg *metrics.Registry) string {
	var b bytes.Buffer
	reg.Write(&b)
	return b.String()
}

func TestAnObjectWithItsRepositorysLockReportsNothing(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Date(2026, 11, 24, 4, 10, 0, 0, time.UTC)
	for _, b := range []string{"a-r30", "b-r30"} {
		srv.Store(b, dir+"data/00000.age", []byte("age"), written, nil)
		srv.Store(b, dir+"manifest.json", manifest(t), written.Add(time.Minute), nil)
	}
	r.Poll(context.Background())
	out := series(reg)
	for _, loc := range []string{"region-a", "region-b"} {
		want := `yoink_newest_timestamp_seconds{dataset="web-app/web-app-postgresql",location="` + loc + `"} ` + itoa(written.Add(time.Minute).Unix())
		if !strings.Contains(out, want) {
			t.Fatalf("no %s in\n%s", want, out)
		}
		if !strings.Contains(out, `yoink_interval_seconds{dataset="web-app/web-app-postgresql",location="`+loc+`"} 86400`) {
			t.Fatalf("no interval for %s:\n%s", loc, out)
		}
		if !strings.Contains(out, `yoink_reader_up{location="`+loc+`"} 1`) {
			t.Fatal(out)
		}
	}
	for _, kind := range reader.Kinds {
		if !strings.Contains(out, `yoink_object_lock_wrong{dataset="web-app/web-app-postgresql",kind="`+kind+`",location="region-a"} 0`) {
			t.Fatalf("no quiet %s series:\n%s", kind, out)
		}
	}
	if strings.Contains(out, "data/") || strings.Contains(out, "manifest.json") {
		t.Fatal("a series names an object key")
	}
}

func TestEachWrongLockRaisesItsKind(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Now().UTC().Truncate(time.Second)
	right := written.AddDate(0, 0, 30)
	cases := map[string]*s3test.Object{
		"shorter":    {LockMode: "COMPLIANCE", LockUntil: written.Add(time.Hour)},
		"longer":     {LockMode: "COMPLIANCE", LockUntil: written.AddDate(1, 0, 0)},
		"mode":       {LockMode: "GOVERNANCE", LockUntil: right},
		"legal_hold": {LockMode: "COMPLIANCE", LockUntil: right, LegalHold: "ON"},
	}
	n := 0
	for _, lock := range cases {
		srv.Store("a-r30", dir+"data/0000"+itoa(int64(n))+".age", []byte("age"), written, lock)
		n++
	}
	// within the tolerance: a copier's clock a few minutes off is no finding
	srv.Store("b-r30", dir+"data/00000.age", []byte("age"), written, &s3test.Object{LockMode: "COMPLIANCE", LockUntil: right.Add(5 * time.Minute)})
	r.Poll(context.Background())
	out := series(reg)
	for kind := range cases {
		if !strings.Contains(out, `yoink_object_lock_wrong{dataset="web-app/web-app-postgresql",kind="`+kind+`",location="region-a"} 1`) {
			t.Errorf("%s is not reported:\n%s", kind, out)
		}
		if !strings.Contains(out, `yoink_object_lock_wrong{dataset="web-app/web-app-postgresql",kind="`+kind+`",location="region-b"} 0`) {
			t.Errorf("region-b reports %s", kind)
		}
	}
	// a second poll checks nothing again: each object's lock is read once
	before := srv.Methods["HEAD"]
	r.Poll(context.Background())
	if heads := srv.Methods["HEAD"] - before; heads != 0 {
		t.Fatalf("%d HEADs on the second poll", heads)
	}
}

func TestJudgeReadsTheProvidersDates(t *testing.T) {
	written := time.Date(2026, 11, 24, 4, 0, 0, 0, time.UTC)
	h := map[string][]string{"X-Amz-Object-Lock-Mode": {"COMPLIANCE"}, "X-Amz-Object-Lock-Retain-Until-Date": {"2026-12-24T04:00:00.000Z"}}
	if got := reader.Judge(s3.InfoOf(h).Lock, written, 30, time.Minute); got != "" {
		t.Fatalf("%q", got)
	}
	if got := reader.Judge(store.Lock{}, written, 30, time.Minute); got != "mode" {
		t.Fatalf("an object without a lock: %q", got)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestABucketThatCannotBeListedKeepsWhatItShowedLast(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Now().UTC().Truncate(time.Second)
	for _, b := range []string{"a-r30", "b-r30"} {
		srv.Store(b, dir+"data/00000.age", []byte("age"), written, nil)
		srv.Store(b, dir+"manifest.json", manifest(t), written, nil)
	}
	srv.Store("a-r30", dir+"data/00001.age", []byte("age"), written, &s3test.Object{LockMode: "COMPLIANCE", LockUntil: written.Add(time.Hour)})
	r.Poll(context.Background())
	newest := `yoink_newest_timestamp_seconds{dataset="web-app/web-app-postgresql",location="region-a"} ` + itoa(written.Unix())
	shorter := `yoink_object_lock_wrong{dataset="web-app/web-app-postgresql",kind="shorter",location="region-a"} 1`
	if out := series(reg); !strings.Contains(out, newest) || !strings.Contains(out, shorter) {
		t.Fatalf("the first poll:\n%s", out)
	}
	// the reader's key loses the bucket (a provider outage, a revoked key): its age and its finding stay what they were,
	// so an alert on either neither resolves nor flaps, and only reader_up tells that the bucket went unread
	policy := srv.Buckets["a-r30"].Policy
	srv.Buckets["a-r30"].Policy = map[string][]string{}
	r.Poll(context.Background())
	out := series(reg)
	for _, want := range []string{newest, shorter, `yoink_reader_up{location="region-a"} 0`} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %s after a failed listing:\n%s", want, out)
		}
	}
	// once the bucket can be read again, no object's lock is read a second time
	srv.Buckets["a-r30"].Policy = policy
	before := srv.Methods["HEAD"]
	r.Poll(context.Background())
	if heads := srv.Methods["HEAD"] - before; heads != 0 {
		t.Fatalf("%d HEADs after the bucket came back", heads)
	}
	if out := series(reg); !strings.Contains(out, shorter) || !strings.Contains(out, `yoink_reader_up{location="region-a"} 1`) {
		t.Fatalf("after the bucket came back:\n%s", out)
	}
}

func TestAReaderWithoutItsKeySaysItReadNothing(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Now().UTC().Truncate(time.Second)
	srv.Store("a-r30", dir+"data/00000.age", []byte("age"), written, nil)
	srv.Store("a-r30", dir+"manifest.json", manifest(t), written, nil)
	// the key's files are missing or half written: no poll runs, and both locations say so at once, also before the
	// first poll ever ran
	fresh := &reader.Reader{Platform: platform, Now: time.Now}
	freshReg := &metrics.Registry{}
	fresh.Register(freshReg)
	fresh.Unread("region-a", "region-b")
	for _, loc := range []string{"region-a", "region-b"} {
		if out := series(freshReg); !strings.Contains(out, `yoink_reader_up{location="`+loc+`"} 0`) {
			t.Fatalf("a reader that never read its key:\n%s", out)
		}
	}
	r.Poll(context.Background())
	r.Unread("region-a", "region-b")
	out := series(reg)
	for _, loc := range []string{"region-a", "region-b"} {
		if !strings.Contains(out, `yoink_reader_up{location="`+loc+`"} 0`) {
			t.Fatalf("up after the key went missing:\n%s", out)
		}
	}
	if !strings.Contains(out, `yoink_newest_timestamp_seconds{dataset="web-app/web-app-postgresql",location="region-a"} `+itoa(written.Unix())) {
		t.Fatalf("the ages it measured last are gone:\n%s", out)
	}
}

// Before its first poll the reader has found nothing, which is no finding: the controller gets 503 and keeps what the
// DataSets show.
func TestTheFindingsWaitForTheFirstPoll(t *testing.T) {
	_, r, _ := setup(t)
	serve := func() int {
		rec := httptest.NewRecorder()
		r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, api.FindingsPath, nil))
		return rec.Code
	}
	if code := serve(); code != http.StatusServiceUnavailable {
		t.Fatalf("before the first poll: %d", code)
	}
	r.Poll(context.Background())
	if code := serve(); code != http.StatusOK {
		t.Fatalf("after the first poll: %d", code)
	}
}

// The findings say what a poll could not read, so that no unread lock passes for a correct one: per data set
// and location the objects whose lock it could not read, and the locations with a repository it could not list, also
// when the reader has no key to read with.
func TestTheFindingsSayWhatThePollCouldNotRead(t *testing.T) {
	srv, r, _ := setup(t)
	written := time.Now().UTC().Truncate(time.Second)
	for _, b := range []string{"a-r30", "b-r30"} {
		srv.Store(b, dir+"data/00000.age", []byte("age"), written, nil)
		srv.Store(b, dir+"manifest.json", manifest(t), written, nil)
	}
	// region-a's repository can be listed but its objects' locks not read; region-b's cannot be listed
	siteA, siteB := srv.Buckets["a-r30"].Policy, srv.Buckets["b-r30"].Policy
	srv.Buckets["a-r30"].Policy = map[string][]string{"reader": {s3test.List}}
	srv.Buckets["b-r30"].Policy = map[string][]string{}
	r.Poll(context.Background())
	f := r.Findings()
	if got := f.DataSets["web-app/web-app-postgresql"]["region-a"].Unread; got != 2 {
		t.Fatalf("region-a unread %d: %+v", got, f)
	}
	if strings.Join(f.Unlisted, ",") != "region-b" {
		t.Fatalf("unlisted %v", f.Unlisted)
	}
	srv.Buckets["a-r30"].Policy, srv.Buckets["b-r30"].Policy = siteA, siteB
	r.Poll(context.Background())
	f = r.Findings()
	if got := f.DataSets["web-app/web-app-postgresql"]["region-a"].Unread; got != 0 || len(f.Unlisted) != 0 {
		t.Fatalf("after every lock was read: %+v", f)
	}
	// without its key the reader reads nothing: the findings keep what it found last and name both locations
	r.Unread("region-a", "region-b")
	if f := r.Findings(); strings.Join(f.Unlisted, ",") != "region-a,region-b" || len(f.DataSets) != 1 {
		t.Fatalf("without the key: %+v", f)
	}
}

// The controller reads what a poll found, per data set and location: the newest backup's time and run and each kind of
// wrong lock, served as JSON that names no object key.
func TestThePollsFindingsAreServedWithoutObjectKeys(t *testing.T) {
	srv, r, _ := setup(t)
	written := time.Now().UTC().Truncate(time.Second)
	srv.Store("a-r30", dir+"data/00000.age", []byte("age"), written, &s3test.Object{LockMode: "COMPLIANCE", LockUntil: written.Add(time.Hour)})
	srv.Store("a-r30", dir+"manifest.json", manifest(t), written, nil)
	srv.Store("b-r30", dir+"data/00000.age", []byte("age"), written, nil)
	srv.Store("b-r30", dir+"manifest.json", manifest(t), written, nil)
	if f := r.Findings(); len(f.DataSets) != 0 {
		t.Fatalf("findings before the first poll: %+v", f)
	}
	r.Poll(context.Background())
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, api.FindingsPath, nil))
	body := rec.Body.String()
	if strings.Contains(body, "data/") || strings.Contains(body, "manifest") || strings.Contains(body, "backups/") {
		t.Fatalf("the findings name an object key: %s", body)
	}
	var f api.Findings
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	siteA, siteB := f.DataSets["web-app/web-app-postgresql"]["region-a"], f.DataSets["web-app/web-app-postgresql"]["region-b"]
	if siteA.Run != "20261124t040000z" || !siteA.Newest.Equal(written) || siteA.Wrong["shorter"] != 1 || siteA.Wrong["mode"] != 0 {
		t.Fatalf("region-a %+v", siteA)
	}
	if siteB.Run != "20261124t040000z" || siteB.Wrong["shorter"] != 0 || len(siteB.Wrong) != len(reader.Kinds) {
		t.Fatalf("region-b %+v", siteB)
	}
}

func record(t *testing.T, kind, run, tier, result string, rto, age float64) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"schema": api.RecordSchema, "type": kind, "run": run, "tier": tier, "result": result,
		"rtoSeconds": rto, "dataAgeSeconds": age, "finished": "2026-11-24T13:20:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Every restore test and every restore records how long it took and how old the restored data was; the reader
// serves the newest record's of each type per data set and location, with the tier the targets are set by, and reads
// each record once. A record of the old format, without a tier, has no series.
func TestTheNewestRecordsRestoreTimeAndDataAgeAreServed(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Now().UTC().Truncate(time.Second)
	base := "steel/web-app/web-app-postgresql/records/"
	srv.Store("a-r730", base+"drill/2026/11/17/20261117t065100z.json", record(t, "drill", "20261117t065100z", "T2", "PASS", 60, 600), written, nil)
	srv.Store("a-r730", base+"drill/2026/11/24/20261124t065100z.json", record(t, "drill", "20261124t065100z", "T2", "FAIL", 120, 7200), written, nil)
	srv.Store("a-r730", base+"restore/2026/11/24/20261124t131100z.json", record(t, "restore", "20261124t131100z", "T2", "PASS", 360, 3600), written, nil)
	srv.Store("a-r730", "steel/web-app/old-postgresql/records/drill/2026/11/24/20261124t065100z.json", record(t, "drill", "20261124t065100z", "", "PASS", 1, 1), written, nil)
	before := srv.Methods["GET"]
	r.Poll(context.Background())
	first := srv.Methods["GET"] - before
	out := series(reg)
	finished := itoa(time.Date(2026, 11, 24, 13, 20, 0, 0, time.UTC).Unix())
	for _, want := range []string{
		`yoink_restore_seconds{dataset="web-app/web-app-postgresql",location="region-a",tier="T2",type="drill"} 120`,
		`yoink_restore_data_age_seconds{dataset="web-app/web-app-postgresql",location="region-a",tier="T2",type="drill"} 7200`,
		`yoink_restore_passed{dataset="web-app/web-app-postgresql",location="region-a",tier="T2",type="drill"} 0`,
		`yoink_restore_seconds{dataset="web-app/web-app-postgresql",location="region-a",tier="T2",type="restore"} 360`,
		`yoink_restore_passed{dataset="web-app/web-app-postgresql",location="region-a",tier="T2",type="restore"} 1`,
		`yoink_restore_timestamp_seconds{dataset="web-app/web-app-postgresql",location="region-a",tier="T2",type="restore"} ` + finished,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in\n%s", want, out)
		}
	}
	if strings.Contains(out, "old-postgresql") && strings.Contains(out, "yoink_restore_seconds{dataset=\"web-app/old-postgresql\"") {
		t.Errorf("a record without a tier has a series:\n%s", out)
	}
	// a listing is a GET too: the first poll read the three newest records (each data set's newest per type, the older
	// drill not) besides its listings, the second only listed
	before = srv.Methods["GET"]
	r.Poll(context.Background())
	if second := srv.Methods["GET"] - before; first-second != 3 {
		t.Fatalf("the first poll made %d GETs, the second %d: the records are not read once", first, second)
	}
}

// A newest record that cannot be read this poll (here one over the reader's 1 MiB) leaves the series it served before,
// as a failed listing does, instead of dropping the data set's restore series until a later poll reads it.
func TestAnUnreadNewestRecordKeepsTheServedSeries(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Now().UTC().Truncate(time.Second)
	base := "steel/web-app/web-app-postgresql/records/restore/2026/11/24/"
	srv.Store("a-r730", base+"20261124t131100z.json", record(t, "restore", "20261124t131100z", "T2", "PASS", 360, 3600), written, nil)
	r.Poll(context.Background())
	want := `yoink_restore_seconds{dataset="web-app/web-app-postgresql",location="region-a",tier="T2",type="restore"} 360`
	if !strings.Contains(series(reg), want) {
		t.Fatalf("no %s in\n%s", want, series(reg))
	}
	srv.Store("a-r730", base+"20261124t151100z.json", bytes.Repeat([]byte(" "), 2<<20), written, nil)
	r.Poll(context.Background())
	if out := series(reg); !strings.Contains(out, want) {
		t.Fatalf("the unread newer record dropped the series:\n%s", out)
	}
}

// A site whose key cannot be read keeps its location: it counts as unlisted, its series stay as the last poll found
// them, and its reader_up turns 0, while the other sites are read.
func TestASiteWithoutItsKeyIsUnlistedAndKeepsItsSeries(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Date(2026, 11, 24, 4, 10, 0, 0, time.UTC)
	for _, b := range []string{"a-r30", "b-r30"} {
		srv.Store(b, dir+"data/00000.age", []byte("age"), written, nil)
		srv.Store(b, dir+"manifest.json", manifest(t), written.Add(time.Minute), nil)
	}
	// a record whose first read failed, which a later poll reads again
	record, _ := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"}.RecordKey("drill", "20261124t050000z")
	srv.Store("b-r730", record, []byte(`{"result":"PASS"}`), written, nil)
	srv.Refuse = func(method, bucket, key string) bool {
		return method == http.MethodGet && bucket == "b-r730" && key == record
	}
	r.Poll(context.Background())
	srv.Refuse = nil
	l, err := reader.Locations(platform, placementtest.Read(t, placementtest.Pair()), func(site string, st placement.Store) (store.Store, error) {
		if site == "region-b" {
			return nil, errors.New("no key of site region-b")
		}
		return srv.Client(st.Region, "reader").Bucket(st.Bucket), nil
	})
	if err == nil || len(l) != 2 {
		t.Fatalf("%+v %v", l, err)
	}
	r.Locations = l
	r.Poll(context.Background())
	out := series(reg)
	for _, want := range []string{
		`yoink_reader_up{location="region-a"} 1`,
		`yoink_reader_up{location="region-b"} 0`,
		`yoink_newest_timestamp_seconds{dataset="web-app/web-app-postgresql",location="region-b"} ` + itoa(written.Add(time.Minute).Unix()),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in\n%s", want, out)
		}
	}
	if got := r.Findings().Unlisted; len(got) != 1 || got[0] != "region-b" {
		t.Errorf("unlisted %v", got)
	}
}
