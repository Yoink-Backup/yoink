package reader_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
)

func TestMissingPartWithdrawsOnlyThatLocationsNewestPoint(t *testing.T) {
	srv, r, reg := setup(t)
	var m repository.Manifest
	if err := json.Unmarshal(manifest(t), &m); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, bucket := range []string{"a-r30", "b-r30"} {
		for _, run := range []string{"20261124t040000z", "20261125t040000z"} {
			m.Run = run
			m.Payload.Parts[0].Size = 3
			data, _ := json.Marshal(m)
			d, _ := m.DataSet.BackupDir(run)
			srv.Store(bucket, d+"data/00000.age", []byte("age"), now, nil)
			srv.Store(bucket, d+repository.ManifestName, data, now, nil)
		}
	}
	r.Poll(t.Context())
	d, _ := m.DataSet.BackupDir(m.Run)
	part := d + "data/00000.age"
	srv.Delete("b-r30", part)
	r.Poll(t.Context())
	f := r.Findings().DataSets[m.DataSet.String()]
	if f["region-b"].Run != "20261124t040000z" || f["region-a"].Run != m.Run {
		t.Fatalf("part disappeared after first poll: %+v", f)
	}
	want := `yoink_latest_point_visible{dataset="web-app/web-app-postgresql",location="region-b"} 0`
	if !strings.Contains(series(reg), want) {
		t.Fatalf("missing visibility finding: %s", series(reg))
	}
	srv.Store("b-r30", part, []byte("age"), now, nil)
	r.Poll(t.Context())
	if got := r.Findings().DataSets[m.DataSet.String()]["region-b"].Run; got != m.Run {
		t.Fatalf("restored part still invisible: %s", got)
	}
}

func TestReaderSeparatesMissingAndUnverifiedPoints(t *testing.T) {
	srv, r, reg := setup(t)
	var m repository.Manifest
	if err := json.Unmarshal(manifest(t), &m); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	id := repository.NewObjectID()
	m.Kind, m.References, m.ReferencePartCounts = "bucket", []string{id}, []int{2}
	m.Payload.Parts[0].Size = 3
	manifestKey := dir + repository.ManifestName
	storeManifest := func() {
		t.Helper()
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		srv.Store("a-r30", manifestKey, data, now, nil)
	}
	storeManifest()
	srv.Store("a-r30", dir+"data/00000.age", []byte("age"), now, nil)
	key, _ := m.DataSet.ObjectPartKey(repository.ObjectPartName(id, 0))
	srv.Store("a-r60", key, []byte("part"), now, nil)
	check := func(want string, visible bool) {
		t.Helper()
		r.Poll(t.Context())
		f := r.Findings().DataSets[m.DataSet.String()]["region-a"]
		if f.LatestPoint == nil || f.LatestPoint.State != want || f.LatestPoint.Run != m.Run || (f.Run != "") != visible {
			t.Fatalf("want %s visible=%t: %+v", want, visible, f)
		}
	}
	check("MissingParts", false)
	// the second part in the backups' repository does not count: objects lie in the objects repository
	key, _ = m.DataSet.ObjectPartKey(repository.ObjectPartName(id, 1))
	srv.Store("a-r30", key, []byte("part"), now, nil)
	check("MissingParts", false)
	srv.Store("a-r60", key, []byte("part"), now, nil)
	check("Visible", true)
	srv.Store("a-r30", dir+"data/00000.age", []byte("truncated"), now, nil)
	check("MissingParts", false)
	srv.Store("a-r30", dir+"data/00000.age", []byte("age"), now, nil)
	m.ReferencePartCounts = nil
	storeManifest()
	check("Unverified", false)
	m.ReferencePartCounts = []int{2}
	storeManifest()
	srv.Refuse = func(method, bucket, k string) bool { return method == "GET" && bucket == "a-r30" && k == manifestKey }
	check("Unverified", false)
	if !strings.Contains(series(reg), `yoink_reader_up{location="region-a"} 0`) {
		t.Fatal("unreadable manifest did not mark reader down")
	}
	srv.Refuse = nil
	check("Visible", true)
	// an objects repository that cannot be listed leaves the point unverified, never visible
	srv.Refuse = func(method, bucket, k string) bool { return bucket == "a-r60" && k == "" }
	check("Unverified", false)
	srv.Refuse = nil
}

func TestLegacyLatestUsesCountsFromSameSiteAndDataSet(t *testing.T) {
	srv, r, _ := setup(t)
	var m repository.Manifest
	if err := json.Unmarshal(manifest(t), &m); err != nil {
		t.Fatal(err)
	}
	id := repository.NewObjectID()
	m.Kind, m.References = "bucket", []string{id}
	now := time.Now().UTC()
	key, _ := m.DataSet.ObjectPartKey(repository.ObjectPartName(id, 0))
	srv.Store("a-r60", key, []byte("part"), now, nil)
	for i, run := range []string{"20261124t040000z", "20261125t040000z"} {
		m.Run = run
		m.ReferencePartCounts = nil
		if i == 0 {
			m.ReferencePartCounts = []int{1}
		}
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		d, _ := m.DataSet.BackupDir(run)
		srv.Store("a-r30", d+"data/00000.age", []byte("age"), now, nil)
		srv.Store("a-r30", d+repository.ManifestName, data, now, nil)
	}
	// A separate corrupt manifest cannot invalidate evidence for this object.
	bad, _ := m.DataSet.BackupDir("20261123t040000z")
	srv.Store("a-r30", bad+repository.ManifestName, []byte("{"), now, nil)
	r.Poll(t.Context())
	f := r.Findings().DataSets[m.DataSet.String()]["region-a"]
	if f.LatestPoint == nil || f.LatestPoint.State != "Visible" || f.Run != m.Run {
		t.Fatalf("with witness: %+v", f)
	}
	srv.Delete("a-r30", dir+repository.ManifestName)
	r.Poll(t.Context())
	f = r.Findings().DataSets[m.DataSet.String()]["region-a"]
	if f.LatestPoint == nil || f.LatestPoint.State != "Unverified" || f.Run != "" {
		t.Fatalf("without witness: %+v", f)
	}
}

func TestUnreadLatestAvoidsWalkingOlderManifests(t *testing.T) {
	srv, r, _ := setup(t)
	var m repository.Manifest
	if err := json.Unmarshal(manifest(t), &m); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	store := func(run string) {
		t.Helper()
		m.Run = run
		raw, _ := json.Marshal(m)
		d, _ := m.DataSet.BackupDir(run)
		srv.Store("a-r30", d+repository.ManifestName, raw, now, nil)
		srv.Store("a-r30", d+"data/00000.age", []byte("age"), now, nil)
	}
	store("20261124t040000z")
	r.Poll(t.Context())
	store("20261125t040000z")
	store("20261126t040000z")
	var gets int
	srv.RefuseStatus = 503
	srv.Refuse = func(method, bucket, k string) bool {
		if method == "GET" && bucket == "a-r30" && strings.HasSuffix(k, "manifest.json") {
			gets++
			return true
		}
		return false
	}
	r.Poll(t.Context())
	f := r.Findings().DataSets[m.DataSet.String()]["region-a"]
	if gets != 1 || f.LatestPoint == nil || f.LatestPoint.State != "Unverified" || f.Run != "20261124t040000z" {
		t.Fatalf("%d manifest GETs, finding %+v", gets, f)
	}
	srv.Delete("a-r30", dir+"data/00000.age")
	r.Poll(t.Context())
	if got := r.Findings().DataSets[m.DataSet.String()]["region-a"].Run; got != "" {
		t.Fatalf("cached older copy lost a part but still reported %s", got)
	}
}

func TestColdReaderFindsOlderCopyBehindInvalidOrForbiddenManifest(t *testing.T) {
	for _, denied := range []bool{false, true} {
		srv, r, _ := setup(t)
		var m repository.Manifest
		if err := json.Unmarshal(manifest(t), &m); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		srv.Store("a-r30", dir+repository.ManifestName, manifest(t), now, nil)
		srv.Store("a-r30", dir+"data/00000.age", []byte("age"), now, nil)
		m.Run = "20261125t040000z"
		d, _ := m.DataSet.BackupDir(m.Run)
		data := []byte("{")
		if denied {
			data, _ = json.Marshal(m)
			srv.Refuse = func(method, bucket, key string) bool {
				return method == "GET" && bucket == "a-r30" && key == d+repository.ManifestName
			}
		}
		srv.Store("a-r30", d+repository.ManifestName, data, now, nil)
		for range 2 {
			r.Poll(t.Context())
			f := r.Findings().DataSets[m.DataSet.String()]["region-a"]
			if f.Run != "20261124t040000z" || f.LatestPoint == nil || f.LatestPoint.State != "Unverified" {
				t.Fatalf("cold fallback with denied=%t: %+v", denied, f)
			}
		}
	}
}

// A run that completes while the reader polls is never shown with missing objects: the reader lists the objects
// repository after the backups' repository, and a run writes its objects before its manifest. Here the run lands just
// as the backups' repository is listed.
func TestARunCompletingDuringAPollIsVisibleWithItsObjects(t *testing.T) {
	srv, r, _ := setup(t)
	var m repository.Manifest
	if err := json.Unmarshal(manifest(t), &m); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	id := repository.NewObjectID()
	m.Kind, m.References, m.ReferencePartCounts = "bucket", []string{id}, []int{1}
	m.Payload.Parts[0].Size = 3
	data, _ := json.Marshal(m)
	objectKey, _ := m.DataSet.ObjectPartKey(repository.ObjectPartName(id, 0))
	landed := false
	c := r.Locations[0].Targets[0].Client.(*s3.Bucket).Client
	client := *c.HTTP
	next := client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if !landed && req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/a-r30") || !landed && strings.HasSuffix(req.URL.Path, "/a-r30/") {
			landed = true
			srv.Store("a-r60", objectKey, []byte("part"), now, nil)
			srv.Store("a-r30", dir+"data/00000.age", []byte("age"), now, nil)
			srv.Store("a-r30", dir+repository.ManifestName, data, now, nil)
		}
		return next.RoundTrip(req)
	})
	for _, target := range r.Locations[0].Targets {
		target.Client.(*s3.Bucket).Client.HTTP = &client
	}
	r.Poll(t.Context())
	f := r.Findings().DataSets[m.DataSet.String()]["region-a"]
	if !landed || f.LatestPoint == nil || f.LatestPoint.State != "Visible" || f.Run != m.Run {
		t.Fatalf("landed %v: %+v", landed, f)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
