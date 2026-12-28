package copier_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// preserving is the copier's two-site placement with the class long at region-b.
func preserving() placementtest.Spec {
	s := spec()
	s.Sites["region-b"]["keep"] = placementtest.Store{Bucket: "b-keep", Days: 3650}
	pair := s.Plans["pair"]
	pair.Preservation = []placementtest.Preservation{{Name: "long", Site: "region-b", Class: "keep"}}
	s.Plans["pair"] = pair
	return s
}

// preservationStand is the two-site stand with the preservation bucket, locked for days, and a fixed clock.
func preservationStand(t *testing.T, days int) (*s3test.Server, *clock) {
	t.Helper()
	srv := stand(t)
	srv.AddBucket("b-keep", "region-b", days, map[string][]string{"copier": {s3test.Put, s3test.List, s3test.Get}})
	c := &clock{now: time.Date(2026, 11, 25, 4, 0, 0, 0, time.UTC)}
	srv.Now = c.time
	return srv, c
}

// events takes the preservers' Events.
var events = kubefake.NewClientset()

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) time() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func preservationAPI(objects ...kruntime.Object) *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(),
		map[schema.GroupVersionResource]string{api.Preservations: "PreservationList"}, objects...)
}

func pointID(t *testing.T, srv *s3test.Server, bucket string, d repository.DataSet, run string) string {
	t.Helper()
	key, _ := d.ObjectKey(run, repository.ManifestName)
	o := srv.Object(bucket, key)
	if o == nil {
		t.Fatalf("no manifest %s in %s", key, bucket)
	}
	return repository.PointID(o.Body)
}

func request(t *testing.T, client dynamic.Interface, d repository.DataSet, name, point, class string) {
	t.Helper()
	p := preservationObject(t, d, name, point, class)
	if _, err := client.Resource(api.Preservations).Namespace(d.Namespace).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func preservationObject(t *testing.T, d repository.DataSet, name, point, class string) *unstructured.Unstructured {
	t.Helper()
	p := &v1alpha2.Preservation{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1alpha2.GroupVersion.String(), Kind: "Preservation"},
		ObjectMeta: metav1.ObjectMeta{Namespace: d.Namespace, Name: name, UID: types.UID("uid-" + name)},
		Spec: v1alpha2.PreservationSpec{DataSetRef: v1alpha2.PreservationDataSetRef{Name: d.Name}, Point: point,
			Class: v1alpha2.DNSLabel(class), Reason: "incident 7", RequestedBy: "alice"},
	}
	u, err := kruntime.DefaultUnstructuredConverter.ToUnstructured(p)
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: u}
}

func status(t *testing.T, client dynamic.Interface, d repository.DataSet, name string) v1alpha2.PreservationStatus {
	t.Helper()
	u, err := client.Resource(api.Preservations).Namespace(d.Namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var p v1alpha2.Preservation
	if err := kruntime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &p); err != nil {
		t.Fatal(err)
	}
	if p.Status == nil {
		return v1alpha2.PreservationStatus{}
	}
	return *p.Status
}

func preserver(t *testing.T, srv *s3test.Server, c *clock, s placementtest.Spec, client dynamic.Interface) *copier.Copier {
	t.Helper()
	cp := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, s))
	cp.Now = c.time
	as := recorded.For("", "yoink-preservations")
	cp.API, cp.Events = as.Dynamic(client), as.Kube(events).CoreV1()
	return cp
}

func kept(srv *s3test.Server, name string) []string {
	var out []string
	for _, k := range srv.Keys("b-keep") {
		if strings.HasPrefix(k, repository.PreservationPrefix("steel", "web-app", "uid-"+name)) {
			out = append(out, k)
		}
	}
	return out
}

const run = "20261124t040000z"

func part(t *testing.T, d repository.DataSet, run, name string) string {
	t.Helper()
	key, err := d.ObjectKey(run, name)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func remove(srv *s3test.Server, key string, buckets ...string) {
	for _, b := range buckets {
		delete(srv.Buckets[b].Objects, key)
	}
}

func TestAPreservationCopiesTheWholePointAndSaysUntilWhenItIsLocked(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	client := preservationAPI()
	request(t, client, ds, "keep", pointID(t, srv, "a-r30", ds, run), "long")
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := status(t, client, ds, "keep")
	want := c.time().AddDate(0, 0, 3650).Format(time.RFC3339)
	if st.Phase != "Preserved" || st.Until != want || st.Run != run || st.Bucket != "region-b/b-keep" {
		t.Fatalf("%+v, want until %s", st, want)
	}
	prefix := repository.PreservationPrefix("steel", "web-app", "uid-keep")
	for _, k := range srv.Keys("a-r30") {
		o := srv.Object("b-keep", prefix+k)
		if o == nil || o.LockMode != "COMPLIANCE" || string(o.Body) != string(srv.Object("a-r30", k).Body) {
			t.Fatalf("%s is not preserved: %v", k, kept(srv, "keep"))
		}
	}
	var record repository.PreservationRecord
	if err := json.Unmarshal(srv.Object("b-keep", prefix+repository.PreservationRecordName).Body, &record); err != nil {
		t.Fatal(err)
	}
	if record.Reason != "incident 7" || record.RequestedBy != "alice" || record.Point == "" || record.Run != run {
		t.Fatalf("%+v", record)
	}
	if int(st.Objects) != len(kept(srv, "keep")) || st.Bytes == 0 {
		t.Fatalf("%d objects of %d, %d bytes", st.Objects, len(kept(srv, "keep")), st.Bytes)
	}
	recordedEvents, err := events.CoreV1().Events("web-app").List(context.Background(), metav1.ListOptions{})
	if err != nil || !slices.ContainsFunc(recordedEvents.Items, func(e corev1.Event) bool {
		return e.InvolvedObject.Kind == "DataSet" && e.InvolvedObject.Name == ds.Name && e.Reason == "Preserved" && strings.Contains(e.Message, "alice")
	}) {
		t.Fatalf("no event on the data set: %v %v", recordedEvents.Items, err)
	}
	// a finished preservation is not looked at again
	lists := srv.Methods[http.MethodHead]
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if srv.Methods[http.MethodHead] != lists {
		t.Fatal("a Preserved copy was checked again")
	}
}

func TestAPreservationTakesTheObjectsThePointReferences(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	a, b := repository.NewObjectID(), repository.NewObjectID()
	bucketRun(t, srv, run, []string{a, b}, []string{a, b})
	client := preservationAPI()
	request(t, client, lfs, "one", pointID(t, srv, "a-r30", lfs, run), "long")
	// the two tiers' plan is the default tier's
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := status(t, client, lfs, "one"); st.Phase != "Preserved" {
		t.Fatalf("%+v", st)
	}
	prefix := repository.PreservationPrefix("steel", "gitlab", "uid-one")
	for _, id := range []string{a, b} {
		key, _ := lfs.ObjectPartKey(repository.ObjectPartName(id, 0))
		if srv.Object("b-keep", prefix+key) == nil {
			t.Fatalf("object %s is not preserved: %v", id, srv.Keys("b-keep"))
		}
	}
	// a second preservation of the point has objects of its own, and the first is a source once the repositories are empty
	for _, bucket := range []string{"a-r30", "a-r60", "b-r30", "b-r60"} {
		clear(srv.Buckets[bucket].Objects)
	}
	request(t, client, lfs, "two", status2point(t, client, lfs, "one"), "long")
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := status(t, client, lfs, "two"); st.Phase != "Preserved" {
		t.Fatalf("%+v", st)
	}
}

func status2point(t *testing.T, client dynamic.Interface, d repository.DataSet, name string) string {
	t.Helper()
	u, err := client.Resource(api.Preservations).Namespace(d.Namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	point, _, _ := unstructured.NestedString(u.Object, "spec", "point")
	return point
}

// Every written byte stays locked, so a point no source holds whole is refused before the first write.
func TestAPointNoSourceHoldsWholeIsRefusedWithNothingWritten(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	cp := preserver(t, srv, c, preserving(), preservationAPI())
	if _, err := cp.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	point := pointID(t, srv, "a-r30", ds, run)
	remove(srv, part(t, ds, run, "data/00002.age"), "a-r30", "b-r30")
	client := preservationAPI()
	request(t, client, ds, "keep", point, "long")
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err == nil {
		// the normal copies still hold the manifest without its part, which is no failure of theirs
		t.Log("no error")
	}
	if st := status(t, client, ds, "keep"); st.Phase != "Refused" || !strings.Contains(st.Message, "whole") {
		t.Fatalf("%+v", st)
	}
	if got := srv.Keys("b-keep"); len(got) != 0 {
		t.Fatalf("written: %v", got)
	}
}

func TestASourceThatLacksAPartIsPassedOver(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	if _, err := preserver(t, srv, c, preserving(), preservationAPI()).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	point := pointID(t, srv, "a-r30", ds, run)
	remove(srv, part(t, ds, run, "data/00002.age"), "a-r30")
	client := preservationAPI()
	request(t, client, ds, "keep", point, "long")
	_, _ = preserver(t, srv, c, preserving(), client).Once(context.Background())
	if st := status(t, client, ds, "keep"); st.Phase != "Preserved" {
		t.Fatalf("%+v", st)
	}
}

func TestAFailedWriteIsRetriedAndASourceGoneMidCopyIsNotPreserved(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	point := pointID(t, srv, "a-r30", ds, run)
	client := preservationAPI()
	request(t, client, ds, "keep", point, "long")
	failing := part(t, ds, run, "data/00002.age")
	srv.Refuse = func(method, bucket, key string) bool {
		return method == http.MethodPut && bucket == "b-keep" && strings.HasSuffix(key, failing)
	}
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err == nil {
		t.Fatal("a failed preservation is no failure of the pass")
	}
	st := status(t, client, ds, "keep")
	if st.Phase != "Copying" || st.Message == "" || st.Until != "" {
		t.Fatalf("%+v", st)
	}
	for _, k := range kept(srv, "keep") {
		if strings.HasSuffix(k, repository.ManifestName) {
			t.Fatal("a manifest before its parts")
		}
	}
	written := len(kept(srv, "keep"))
	remove(srv, failing, "a-r30", "b-r30")
	srv.Refuse = nil
	_, _ = preserver(t, srv, c, preserving(), client).Once(context.Background())
	if st := status(t, client, ds, "keep"); st.Phase != "NotPreserved" || st.Until != "" {
		t.Fatalf("%+v", st)
	}
	if len(kept(srv, "keep")) != written {
		t.Fatalf("wrote after the source was gone: %v", kept(srv, "keep"))
	}
}

func TestAPreservationResumesWithoutRewriting(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	client := preservationAPI()
	request(t, client, ds, "keep", pointID(t, srv, "a-r30", ds, run), "long")
	failing := part(t, ds, run, "data/00002.age")
	puts := map[string]int{}
	var mu sync.Mutex
	refuse := true
	srv.Refuse = func(method, bucket, key string) bool {
		if method != http.MethodPut || bucket != "b-keep" {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		if refuse && strings.HasSuffix(key, failing) {
			return true
		}
		puts[key]++
		return false
	}
	_, _ = preserver(t, srv, c, preserving(), client).Once(context.Background())
	refuse = false
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := status(t, client, ds, "keep"); st.Phase != "Preserved" {
		t.Fatalf("%+v", st)
	}
	for k, n := range puts {
		if n != 1 {
			t.Errorf("%s written %d times", k, n)
		}
	}
}

// A preservation larger than its share of a pass goes on in the next, and the normal copies of the same pass still run.
func TestAPreservationSpanningTwoPassesLeavesTheNormalCopiesTheirShare(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	client := preservationAPI()
	request(t, client, ds, "keep", pointID(t, srv, "a-r30", ds, run), "long")
	var mu sync.Mutex
	puts := map[string]int{}
	srv.Refuse = func(method, bucket, key string) bool {
		if method == http.MethodPut {
			// each write takes a minute
			c.add(time.Minute)
			mu.Lock()
			defer mu.Unlock()
			puts[bucket+"/"+key]++
		}
		return false
	}
	pass := func() {
		cp := preserver(t, srv, c, preserving(), client)
		cp.CopyWorkers = 1
		cp.Deadline = c.time().Add(9 * time.Minute)
		if _, err := cp.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	if st := status(t, client, ds, "keep"); st.Phase != "Copying" {
		t.Fatalf("after one pass %+v", st)
	}
	if srv.Object("b-r30", part(t, ds, run, repository.ManifestName)) == nil {
		t.Fatalf("the point's normal copy waited for the preservation: %v", srv.Keys("b-r30"))
	}
	for range 5 {
		pass()
	}
	if st := status(t, client, ds, "keep"); st.Phase != "Preserved" {
		t.Fatalf("%+v", st)
	}
	for k, n := range puts {
		if n != 1 {
			t.Errorf("%s written %d times", k, n)
		}
	}
}

func TestTheLockCheckResumesWhereThePassLeftIt(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	client := preservationAPI()
	request(t, client, ds, "keep", pointID(t, srv, "a-r30", ds, run), "long")
	heads := map[string]int{}
	var mu sync.Mutex
	srv.Refuse = func(method, bucket, key string) bool {
		if method == http.MethodHead && bucket == "b-keep" {
			c.add(time.Minute)
			mu.Lock()
			defer mu.Unlock()
			heads[key]++
		}
		return false
	}
	passes := 0
	for ; passes < 10 && status(t, client, ds, "keep").Phase != "Preserved"; passes++ {
		cp := preserver(t, srv, c, preserving(), client)
		cp.CopyWorkers = 1
		cp.Deadline = c.time().Add(3 * time.Minute)
		if _, err := cp.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if passes < 2 || passes == 10 {
		t.Fatalf("%d passes, %+v", passes, status(t, client, ds, "keep"))
	}
	for _, k := range kept(srv, "keep") {
		if heads[k] != 1 {
			t.Errorf("%s: lock read %d times", k, heads[k])
		}
	}
}

func TestALockShorterThanTheClassDeclaresIsNotPreserved(t *testing.T) {
	// the bucket locks for 40 days what the class declares to lock for ten years
	srv, c := preservationStand(t, 40)
	backup(t, srv, run, true)
	client := preservationAPI()
	request(t, client, ds, "keep", pointID(t, srv, "a-r30", ds, run), "long")
	_, _ = preserver(t, srv, c, preserving(), client).Once(context.Background())
	if st := status(t, client, ds, "keep"); st.Phase != "NotPreserved" || st.Until != "" || !strings.Contains(st.Message, "locked until") {
		t.Fatalf("%+v", st)
	}
}

func TestALockThatCannotBeReadOrIsMissingIsNotPreserved(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	client := preservationAPI()
	request(t, client, ds, "keep", pointID(t, srv, "a-r30", ds, run), "long")
	srv.Refuse = func(method, bucket, key string) bool { return method == http.MethodHead && bucket == "b-keep" }
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err == nil {
		t.Fatal("an unreadable lock is no failure of the pass")
	}
	if st := status(t, client, ds, "keep"); st.Phase != "Copying" || st.Until != "" || !strings.Contains(st.Message, "lock") {
		t.Fatalf("%+v", st)
	}
	srv.Refuse = nil
	// one object lost its lock
	key := kept(srv, "keep")[0]
	o := srv.Object("b-keep", key)
	mode := o.LockMode
	o.LockMode = ""
	_, _ = preserver(t, srv, c, preserving(), client).Once(context.Background())
	if st := status(t, client, ds, "keep"); st.Phase == "Preserved" || !strings.Contains(st.Message, "no lock") {
		t.Fatalf("%+v", st)
	}
	o.LockMode = mode
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := status(t, client, ds, "keep"); st.Phase != "Preserved" || st.Message != "" {
		t.Fatalf("%+v", st)
	}
}

func TestAPreservationThatCannotBeMadeIsRefused(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	chained := "20261124t080000z"
	chainedRun(t, srv, chained)
	client := preservationAPI()
	request(t, client, ds, "class", pointID(t, srv, "a-r30", ds, run), "other")
	request(t, client, ds, "absent", "sha256:"+strings.Repeat("0", 64), "long")
	request(t, client, ds, "chain", pointID(t, srv, "a-r30", ds, chained), "long")
	if _, err := preserver(t, srv, c, preserving(), client).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"class": "no preservation class", "absent": "no store", "chain": "chain"} {
		if st := status(t, client, ds, name); st.Phase != "Refused" || !strings.Contains(st.Message, want) {
			t.Errorf("%s: %+v", name, st)
		}
	}
	if got := srv.Keys("b-keep"); len(got) != 0 {
		t.Fatalf("written: %v", got)
	}
}

// chainedRun writes a point that continues a chain of points, which its restore needs the earlier points of.
func chainedRun(t *testing.T, srv *s3test.Server, run string) {
	t.Helper()
	backup(t, srv, run, false)
	m := &repository.Manifest{}
	key, _ := ds.ObjectKey(run, repository.ManifestName)
	escrow, _ := age.GenerateX25519Identity()
	m.Kind, m.DataSet, m.Run, m.Tier, m.Recipients = "postgres", ds, run, "T2", []string{escrow.Recipient().String()}
	m.Checks = map[string]string{repository.ChainFromCheck: "1", repository.ChainToCheck: "2"}
	body := []byte("x")
	name := "data/00000.age"
	k, _ := ds.ObjectKey(run, name)
	srv.Store("a-r30", k, body, srv.Now(), nil)
	m.Payload = repository.Payload{Format: "f", Size: 1, Parts: []repository.Part{{Name: name, Size: 1, SHA256: store.Checksum(body)}}}
	upload := func(_ context.Context, _ string, data []byte) error {
		srv.Store("a-r30", key, data, srv.Now(), nil)
		return nil
	}
	if err := repository.Commit(context.Background(), m, upload); err != nil {
		t.Fatal(err)
	}
}

// A store may start an upload's lock when the upload begins and list the object when it ends, so a lock that ends a few
// minutes before the listed write time plus the class's days holds, within the tolerance the age reader allows too.
func TestAnUploadThatTookMinutesIsNotTakenForAShortLock(t *testing.T) {
	for _, tc := range []struct {
		short     time.Duration
		tolerance time.Duration
		phase     string
	}{
		{short: 10 * time.Minute, phase: "Preserved"},
		{short: 16 * time.Minute, phase: "NotPreserved"},
		{short: 16 * time.Minute, tolerance: time.Hour, phase: "Preserved"},
	} {
		srv, c := preservationStand(t, 3650)
		backup(t, srv, run, true)
		client := preservationAPI()
		request(t, client, ds, "keep", pointID(t, srv, "a-r30", ds, run), "long")
		srv.Refuse = func(method, bucket, key string) bool { return method == http.MethodHead && bucket == "b-keep" }
		_, _ = preserver(t, srv, c, preserving(), client).Once(context.Background())
		srv.Refuse = nil
		for _, k := range kept(srv, "keep") {
			o := srv.Object("b-keep", k)
			o.LockUntil = o.LastModified.AddDate(0, 0, 3650).Add(-tc.short)
		}
		cp := preserver(t, srv, c, preserving(), client)
		cp.Tolerance = tc.tolerance
		_, _ = cp.Once(context.Background())
		if st := status(t, client, ds, "keep"); st.Phase != tc.phase {
			t.Errorf("a lock %s short, tolerance %s: %+v, want %s", tc.short, tc.tolerance, st, tc.phase)
		}
	}
}

// All open preservations together are one part of the pass: however many there are, the normal copies of the same pass
// run.
func TestSeveralOpenPreservationsTogetherTakeOneShareOfThePass(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	client := preservationAPI()
	point := pointID(t, srv, "a-r30", ds, run)
	names := []string{"one", "two", "three"}
	for _, name := range names {
		request(t, client, ds, name, point, "long")
	}
	var mu sync.Mutex
	puts := map[string]int{}
	var beforeNormal int
	normal := false
	srv.Refuse = func(method, bucket, key string) bool {
		if method == http.MethodPut {
			// each write takes a minute
			c.add(time.Minute)
			mu.Lock()
			defer mu.Unlock()
			puts[bucket+"/"+key]++
			if bucket != "b-keep" {
				normal = true
			} else if !normal {
				beforeNormal++
			}
		}
		return false
	}
	pass := func() {
		cp := preserver(t, srv, c, preserving(), client)
		cp.CopyWorkers = 1
		cp.Deadline = c.time().Add(12 * time.Minute)
		if _, err := cp.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	if srv.Object("b-r30", part(t, ds, run, repository.ManifestName)) == nil {
		t.Fatalf("the point's normal copy waited for the preservations: %v", srv.Keys("b-r30"))
	}
	// one share of the pass is well below half of it, and one preservation alone would fill more
	if beforeNormal == 0 || beforeNormal > 6 {
		t.Fatalf("%d writes of preservations before the first normal copy", beforeNormal)
	}
	for range 10 {
		pass()
	}
	for _, name := range names {
		if st := status(t, client, ds, name); st.Phase != "Preserved" {
			t.Errorf("%s: %+v", name, st)
		}
	}
	for k, n := range puts {
		if n != 1 {
			t.Errorf("%s written %d times", k, n)
		}
	}
}

// A pass works on the requests it read first: the listings it judges them by are from then. One made later, whose point
// may be newer than those listings, waits for the next pass instead of being refused.
func TestARequestMadeDuringAPassWaitsForTheNext(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	client := preservationAPI()
	request(t, client, ds, "large", pointID(t, srv, "a-r30", ds, run), "long")
	srv.Refuse = func(method, bucket, _ string) bool {
		// only the preservation's writes take time, so that the pass has rounds left after its share
		if method == http.MethodPut && bucket == "b-keep" {
			c.add(time.Minute)
		}
		return false
	}
	// between the first round and the second: a backup, and a request to preserve it, which sorts before the other
	const later = "20261124t060000z"
	reads := 0
	client.PrependReactor("list", "preservations", func(clienttesting.Action) (bool, kruntime.Object, error) {
		if reads++; reads == 2 {
			backup(t, srv, later, true)
			p := preservationObject(t, ds, "a-new", pointID(t, srv, "a-r30", ds, later), "long")
			if err := client.Tracker().Create(api.Preservations, p, ds.Namespace); err != nil {
				t.Error(err)
			}
		}
		return false, nil, nil
	})
	pass := func() {
		cp := preserver(t, srv, c, preserving(), client)
		cp.CopyWorkers = 1
		cp.Deadline = c.time().Add(9 * time.Minute)
		if _, err := cp.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	if reads < 2 {
		t.Fatalf("the pass had no second round")
	}
	if st := status(t, client, ds, "a-new"); st.Phase != "" {
		t.Fatalf("a request made during the pass was worked on: %+v", st)
	}
	for range 10 {
		pass()
		if status(t, client, ds, "a-new").Phase != "" {
			break
		}
	}
	for range 10 {
		pass()
	}
	for _, name := range []string{"a-new", "large"} {
		if st := status(t, client, ds, name); st.Phase != "Preserved" {
			t.Errorf("%s: %+v", name, st)
		}
	}
}

// A preservation is a deliberate copy: it takes a point whose retention ran out, as long as its source holds it.
func TestAPreservationTakesAPointPastItsRetention(t *testing.T) {
	srv, c := preservationStand(t, 3650)
	backup(t, srv, run, true)
	c.add(40 * day)
	client := preservationAPI()
	request(t, client, ds, "keep", pointID(t, srv, "a-r30", ds, run), "long")
	res, err := preserver(t, srv, c, preserving(), client).Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := status(t, client, ds, "keep"); got.Phase != api.PreservationPreserved || len(srv.Keys("b-r30")) != 0 || res.Expired != 1 {
		t.Fatalf("%+v, %+v, %v", got, res, srv.Keys("b-r30"))
	}
}
