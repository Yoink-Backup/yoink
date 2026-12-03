package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/record"
)

const gib = int64(1) << 30

// storageEnv is a Storage over a fake cluster and findings the test sets.
type storageEnv struct {
	t        *testing.T
	platform *dynfake.FakeDynamicClient
	storage  *Storage
	reg      *metrics.Registry
	events   *record.FakeRecorder
	now      time.Time
	findings api.Findings
	err      error
}

func newStorageEnv(t *testing.T, objects ...kruntime.Object) *storageEnv {
	e := &storageEnv{t: t, now: time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC), reg: &metrics.Registry{}, events: record.NewFakeRecorder(64)}
	e.platform = dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList", Quotas: "BackupQuotaList",
	}, objects...)
	e.findings = api.Findings{Polled: e.now, DataSets: map[string]map[string]api.Finding{}}
	e.storage = &Storage{Platform: coordinatorAPI.Dynamic(e.platform), Now: func() time.Time { return e.now }, Events: e.events,
		Findings: func(context.Context) (api.Findings, error) { return e.findings, e.err }}
	e.storage.Register(e.reg)
	return e
}

// holds says that the repositories hold stored bytes of a data set at site-a, measured now, projected to twice that.
func (e *storageEnv) holds(dataSet string, stored int64) {
	e.findings.DataSets[dataSet] = map[string]api.Finding{
		"site-a": {Sizes: []api.RepositorySize{
			{Repository: "points-a", StoredBytes: stored / 4, LogicalBytes: stored * 3, ProjectedBytes: stored / 2, Measured: e.now},
			{Repository: "objects-a", StoredBytes: stored - stored/4, ProjectedBytes: stored*2 - stored/2, Measured: e.now},
		}},
	}
}

// pass evaluates once, a minute later than the last time.
func (e *storageEnv) pass() {
	e.t.Helper()
	e.now = e.now.Add(time.Minute)
	if err := e.storage.Pass(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *storageEnv) storageOf(name string) storageStatus {
	e.t.Helper()
	ds, err := e.platform.Resource(BoundSets).Namespace("shop").Get(e.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	var st storageStatus
	if raw, found, _ := unstructured.NestedMap(ds.Object, "status", "storage"); found {
		if err := api.Decode(map[string]any{"storage": raw}, &st, "storage"); err != nil {
			e.t.Fatal(err)
		}
	}
	return st
}

func (e *storageEnv) series() string {
	var b bytes.Buffer
	e.reg.Write(&b)
	return b.String()
}

func backupQuota(name, scope string, limit string, enforcement string, namespaces ...string) *unstructured.Unstructured {
	spec := map[string]any{"scope": scope, "storedBytes": limit}
	if enforcement != "" {
		spec["enforcement"] = enforcement
	}
	if len(namespaces) > 0 {
		list := make([]any, len(namespaces))
		for i, n := range namespaces {
			list[i] = n
		}
		spec["namespaces"] = list
	}
	return object(g, "BackupQuota", "", name, spec)
}

func withQuota(ds *unstructured.Unstructured, limit, enforcement string) *unstructured.Unstructured {
	q := map[string]any{"storedBytes": limit}
	if enforcement != "" {
		q["enforcement"] = enforcement
	}
	_ = unstructured.SetNestedMap(ds.Object, q, "spec", "quota")
	return ds
}

// Without any quota a DataSet's status says what the repositories hold of it, per site and repository, and names no
// quota: it is unlimited, and nothing refuses its captures.
func TestStorageRecordsWhatTheRepositoriesHoldOfADataSet(t *testing.T) {
	e := newStorageEnv(t, registered("orders", "t1", "Registered"), registered("empty", "t1", "Registered"))
	e.holds("shop/orders", 8*gib)
	e.pass()
	st := e.storageOf("orders")
	if st.StoredBytes != 8*gib || st.ProjectedBytes != 16*gib || st.LogicalBytes != 24*gib || st.Measured == "" || len(st.Quotas) != 0 || st.CaptureRefused != "" {
		t.Fatalf("%+v", st)
	}
	if len(st.Locations) != 2 || st.Locations[0].Name != "site-a" || st.Locations[0].Repository != "points-a" || st.Locations[0].Class != ClassSealed ||
		st.Locations[1].StoredBytes != 6*gib {
		t.Fatalf("%+v", st.Locations)
	}
	if empty := e.storageOf("empty"); empty.StoredBytes != 0 || len(empty.Locations) != 0 {
		t.Fatalf("a data set the repositories hold nothing of: %+v", empty)
	}
	if e.storage.CaptureRefused("shop", "orders") != "" {
		t.Fatal("refused without a quota")
	}
	if out := e.series(); strings.Contains(out, "yoink_quota_limit_bytes{") || !strings.Contains(out, "yoink_quota_evaluated_timestamp_seconds ") {
		t.Fatalf("no quota, no quota series, but the evaluation's time:\n%s", out)
	}
}

func TestStorageStatusKeepsIntegerPrecisionAcrossPatches(t *testing.T) {
	const stored = 1<<53 + 1
	e := newStorageEnv(t, registered("orders", "t1", "Registered"), backupQuota("cluster", "Cluster", "1Ti", "Warn"))
	e.holds("shop/orders", stored)
	e.pass()
	st := e.storageOf("orders")
	q, err := e.platform.Resource(Quotas).Get(t.Context(), "cluster", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var qs quotaStatus
	if err := api.Decode(q.Object, &qs, "status"); err != nil {
		t.Fatal(err)
	}
	if len(qs.Scopes) != 1 || qs.Scopes[0].UsedBytes != stored || st.StoredBytes != stored {
		t.Fatalf("stored bytes for dataset and quota: %d, %+v", st.StoredBytes, qs.Scopes)
	}
}

func TestQuotaUsesTheCombinedSizeOfLargeRepositoryListings(t *testing.T) {
	e := newStorageEnv(t, registered("orders", "t1", "Registered"), backupQuota("cluster", "Cluster", "1Ti", "Refuse"))
	e.findings.DataSets["shop/orders"] = map[string]api.Finding{
		"site-a": {Sizes: []api.RepositorySize{{StoredBytes: math.MaxInt64 - 1, ProjectedBytes: math.MaxInt64, Measured: e.now}}},
		"site-b": {Sizes: []api.RepositorySize{{StoredBytes: 2, ProjectedBytes: 1, Measured: e.now}}},
	}
	e.pass()
	st := e.storageOf("orders")
	if st.StoredBytes != math.MaxInt64 || st.ProjectedBytes != math.MaxInt64 || e.storage.CaptureRefused("shop", "orders") == "" {
		t.Fatalf("overflowing size across locations: %+v", st)
	}
}

// Every level's quota shows on the DataSet with its scope's use, and the one with the least room is marked as binding:
// here the namespace's, although the data set's own limit is smaller.
func TestStorageMarksTheQuotaThatBinds(t *testing.T) {
	e := newStorageEnv(t,
		withQuota(registered("orders", "t1", "Registered"), "20Gi", ""), registered("carts", "t1", "Registered"),
		backupQuota("everything", "Cluster", "1000Gi", ""), backupQuota("shop", "Namespace", "100Gi", "", "shop"))
	e.holds("shop/orders", 5*gib)
	e.holds("shop/carts", 90*gib)
	e.holds("shop/gone", 1*gib) // a data set whose DataSet is deleted: its bytes stay locked and count
	e.pass()
	st := e.storageOf("orders")
	if len(st.Quotas) != 3 {
		t.Fatalf("%+v", st.Quotas)
	}
	cluster, namespace, own := st.Quotas[0], st.Quotas[1], st.Quotas[2]
	if cluster.Level != "Cluster" || cluster.Name != "everything" || cluster.UsedBytes != 96*gib || cluster.LimitBytes != 1000*gib || cluster.Binding || cluster.State != "Ok" {
		t.Fatalf("cluster: %+v", cluster)
	}
	if namespace.Level != "Namespace" || namespace.Name != "shop" || namespace.UsedBytes != 96*gib || !namespace.Binding || namespace.State != "Warning" || namespace.Enforcement != "Warn" {
		t.Fatalf("namespace: %+v", namespace)
	}
	if own.Level != "DataSet" || own.Name != "" || own.UsedBytes != 5*gib || own.LimitBytes != 20*gib || own.Binding {
		t.Fatalf("own: %+v", own)
	}
	if carts := e.storageOf("carts"); len(carts.Quotas) != 2 || !carts.Quotas[1].Binding {
		t.Fatalf("carts inherits the cluster's and the namespace's: %+v", carts.Quotas)
	}
	q, err := e.platform.Resource(Quotas).Get(t.Context(), "shop", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var status quotaStatus
	if err := api.Decode(q.Object, &status, "status"); err != nil {
		t.Fatal(err)
	}
	if status.State != "Warning" || len(status.Scopes) != 1 || status.Scopes[0].Namespace != "shop" || status.Scopes[0].UsedBytes != 96*gib || status.Scopes[0].DataSets != 3 || status.Scopes[0].Refusing {
		t.Fatalf("%+v", status)
	}
	out := e.series()
	for _, want := range []string{
		`yoink_quota_limit_bytes{dataset="",level="cluster",namespace="",quota="everything"} 1073741824000`,
		`yoink_quota_used_bytes{dataset="",level="namespace",namespace="shop",quota="shop"} 103079215104`,
		`yoink_quota_projected_bytes{dataset="",level="namespace",namespace="shop",quota="shop"} 206158430208`,
		`yoink_quota_limit_bytes{dataset="shop/orders",level="dataset",namespace="shop",quota=""} 21474836480`,
		`yoink_quota_refusing{dataset="",level="namespace",namespace="shop",quota="shop"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %s in\n%s", want, out)
		}
	}
}

// An exceeded quota refuses nothing unless its enforcement is Refuse. Then the scheduler starts no Backup for the
// slot and the DataSet says which quota refuses, that nothing is deleted, and since when; once the scope is below its
// limit, backups start again.
func TestAnExceededRefuseQuotaStopsNewCapturesAndSaysSo(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	e := newStorageEnv(t, tier, registered("orders", "t1", "Registered"), backupQuota("shop", "Namespace", "10Gi", "", "shop"))
	scheduler := &Scheduler{Platform: coordinatorAPI.Dynamic(e.platform), Now: func() time.Time { return e.now }, Events: e.events, CaptureRefused: e.storage.CaptureRefused}
	backups := func() int {
		l, err := e.platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return len(l.Items)
	}
	e.holds("shop/orders", 12*gib)
	e.pass()
	if st := e.storageOf("orders"); st.CaptureRefused != "" || st.Quotas[0].State != "Exceeded" || e.storage.CaptureRefused("shop", "orders") != "" {
		t.Fatalf("an exceeded Warn quota refuses nothing: %+v", st)
	}
	if err := scheduler.Pass(t.Context()); err != nil || backups() != 1 {
		t.Fatalf("an exceeded Warn quota still backs up: %v, %d Backups", err, backups())
	}
	first, _ := e.platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	_ = unstructured.SetNestedField(first.Items[0].Object, PhaseSucceeded, "status", "phase")
	if _, err := e.platform.Resource(Backups).Namespace("shop").UpdateStatus(t.Context(), &first.Items[0], metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// the same quota, now refusing
	q, _ := e.platform.Resource(Quotas).Get(t.Context(), "shop", metav1.GetOptions{})
	_ = unstructured.SetNestedField(q.Object, "Refuse", "spec", "enforcement")
	if _, err := e.platform.Resource(Quotas).Update(t.Context(), q, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	st := e.storageOf("orders")
	for _, want := range []string{"namespace shop's quota shop is exceeded", "13 GB of 11 GB stored", "refuses new backups", "Nothing is deleted"} {
		if !strings.Contains(st.CaptureRefused, want) {
			t.Fatalf("no %q in %q", want, st.CaptureRefused)
		}
	}
	if !strings.Contains(e.series(), `yoink_quota_refusing{dataset="",level="namespace",namespace="shop",quota="shop"} 1`) {
		t.Fatal(e.series())
	}
	e.now = e.now.Add(6 * time.Hour) // the next slot, with a fresh measurement
	e.holds("shop/orders", 12*gib)
	e.pass()
	if err := scheduler.Pass(t.Context()); err != nil || backups() != 1 {
		t.Fatalf("a refused slot got a Backup: %v, %d Backups", err, backups())
	}
	refused := schedule(t, e.platform, "orders").RefusedBackup
	if refused == nil || refused.Class != failure.StorageQuotaExceeded || !strings.Contains(refused.Message, "quota shop") {
		t.Fatalf("%+v", refused)
	}
	var reported []string
	for len(e.events.Events) > 0 {
		reported = append(reported, <-e.events.Events)
	}
	if all := strings.Join(reported, "\n"); !strings.Contains(all, "CapturesRefused") || !strings.Contains(all, "BackupRefused") || !strings.Contains(all, "QuotaExceeded") {
		t.Fatalf("events: %s", all)
	}

	// points expired: the namespace is below its limit again
	e.holds("shop/orders", 9*gib)
	e.pass()
	if st := e.storageOf("orders"); st.CaptureRefused != "" || st.Quotas[0].State != "Warning" {
		t.Fatalf("%+v", st)
	}
	if err := scheduler.Pass(t.Context()); err != nil || backups() != 2 {
		t.Fatalf("below the limit backups start again: %v, %d Backups", err, backups())
	}
	if refused := schedule(t, e.platform, "orders").RefusedBackup; refused != nil {
		t.Fatalf("the refusal stays: %+v", refused)
	}
}

// A refusal rests on a measurement. When the reader cannot measure any more, the refusal lapses after MaxAge and
// backups go on: a quota never stops backups on sizes nobody can vouch for.
func TestARefusalLapsesWhenItsMeasurementIsTooOld(t *testing.T) {
	e := newStorageEnv(t, registered("orders", "t1", "Registered"), backupQuota("everything", "Cluster", "10Gi", "Refuse"))
	e.holds("shop/orders", 12*gib)
	e.pass()
	if e.storage.CaptureRefused("shop", "orders") == "" {
		t.Fatal("not refused")
	}
	e.err = errors.New("the reader does not answer")
	e.now = e.now.Add(2 * time.Hour)
	if err := e.storage.Pass(t.Context()); err == nil {
		t.Fatal("a pass without findings reports nothing")
	}
	if e.storage.CaptureRefused("shop", "orders") == "" {
		t.Fatal("a refusal ends with the first failed read")
	}
	e.now = e.now.Add(2 * time.Hour)
	if why := e.storage.CaptureRefused("shop", "orders"); why != "" {
		t.Fatalf("still refused on a measurement of four hours ago: %s", why)
	}
	// the reader answers again, but its repositories were last listed four hours ago
	e.err = nil
	if err := e.storage.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if why := e.storage.CaptureRefused("shop", "orders"); why != "" {
		t.Fatalf("refused on a stale listing: %s", why)
	}
}

// A person's Backup of a data set whose captures a quota refuses fails before it starts, with the quota's words and
// the class StorageQuotaExceeded.
func TestARequestedBackupUnderARefusingQuotaFailsBeforeItStarts(t *testing.T) {
	e := newEnv(t)
	r := e.runner()
	r.CaptureRefused = func(namespace, name string) string {
		if namespace == "shop" && name == "orders" {
			return "namespace shop's quota shop is exceeded and refuses new captures"
		}
		return ""
	}
	b, err := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), e.backup, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	b, _ = e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), e.backup, metav1.GetOptions{})
	var status RunStatus
	if err := api.Decode(b.Object, &status, "status"); err != nil {
		t.Fatal(err)
	}
	if status.Phase != PhaseFailed || status.Reason != string(failure.StorageQuotaExceeded) || !strings.Contains(status.Message, "quota shop") {
		t.Fatalf("%+v", status)
	}
	jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{})
	if len(jobs.Items) != 0 {
		t.Fatalf("a refused Backup started %d Jobs", len(jobs.Items))
	}
}

// External points count toward no quota: their size, as whoever lists them reports it, shows as a place of class
// External, and the cluster's quota does not count it.
func TestExternalPointsShowTheirSizeAndCountTowardNoQuota(t *testing.T) {
	snapshots := registered("orders-snapshots", "", "Registered")
	_ = unstructured.SetNestedField(snapshots.Object, "External", "spec", "points")
	_ = unstructured.SetNestedMap(snapshots.Object, map[string]any{"storedBytes": 900 * gib, "resource": map[string]any{"location": "region-a"}}, "status", "external")
	e := newStorageEnv(t, registered("orders", "t1", "Registered"), snapshots, backupQuota("everything", "Cluster", "100Gi", "Refuse"))
	e.holds("shop/orders", 10*gib)
	e.pass()
	st := e.storageOf("orders-snapshots")
	if len(st.Locations) != 1 || st.Locations[0].Class != ClassExternal || st.Locations[0].Name != "region-a" || st.Locations[0].StoredBytes != 900*gib ||
		st.StoredBytes != 0 || len(st.Quotas) != 0 {
		t.Fatalf("%+v", st)
	}
	if q := e.storageOf("orders").Quotas; len(q) != 1 || q[0].UsedBytes != 10*gib || q[0].State != "Ok" {
		t.Fatalf("%+v", q)
	}
}

// A status is written when something changed, not for every new listing: a measured time a few minutes newer alone
// is no change.
func TestStorageWritesAStatusOnlyWhenItChanged(t *testing.T) {
	e := newStorageEnv(t, registered("orders", "t1", "Registered"), backupQuota("everything", "Cluster", "100Gi", ""))
	e.holds("shop/orders", 10*gib)
	e.pass()
	patches := func() int {
		n := 0
		for _, a := range e.platform.Actions() {
			if a.GetVerb() == "patch" {
				n++
			}
		}
		return n
	}
	before := patches()
	e.holds("shop/orders", 10*gib) // the same bytes, measured a minute later
	e.pass()
	if got := patches(); got != before {
		t.Fatalf("%d patches for an unchanged status", got-before)
	}
	e.now = e.now.Add(time.Hour)
	e.holds("shop/orders", 10*gib)
	e.pass()
	if got := patches(); got != before+2 {
		t.Fatalf("an hour later the measured time is written: %d patches", got-before)
	}
}

// The findings come from the age reader's address.
func TestReaderFindingsReadTheReadersAddress(t *testing.T) {
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.FindingsPath {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(api.Findings{Polled: now, DataSets: map[string]map[string]api.Finding{
			"shop/orders": {"site-a": {Sizes: []api.RepositorySize{{Repository: "points-a", StoredBytes: 7, Measured: now}}}}}})
	}))
	defer srv.Close()
	f, err := ReaderFindings(srv.URL+"/", srv.Client())(t.Context())
	if err != nil || f.DataSets["shop/orders"]["site-a"].Sizes[0].StoredBytes != 7 {
		t.Fatalf("%+v %v", f, err)
	}
	unpolled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(api.FindingsStateHeader, api.FindingsNotPolled)
		http.Error(w, "anything", http.StatusServiceUnavailable)
	}))
	defer unpolled.Close()
	if _, err := ReaderFindings(unpolled.URL, unpolled.Client())(t.Context()); !errors.Is(err, ErrNotPolled) {
		t.Fatalf("a reader that has not polled yet: %v, want ErrNotPolled", err)
	}
	// any other unavailable answer, such as a proxy's, is a failure, whatever its body says
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not polled yet", http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	if _, err := ReaderFindings(unavailable.URL, unavailable.Client())(t.Context()); err == nil || errors.Is(err, ErrNotPolled) {
		t.Fatalf("another 503: %v, want a failure", err)
	}
}

// A new age reader answers 503 until its first poll ends, which takes up to half an hour where it lists many points.
// Until then the storage pass waits: it is no failure, it says so once at info and serves yoink_quota_pending 1, and it
// evaluates nothing, so no status or quota series changes. The first findings end the wait.
func TestStoragePassWaitsForTheReadersFirstPoll(t *testing.T) {
	e := newStorageEnv(t, registered("orders", "t1", "Registered"))
	var logs bytes.Buffer
	e.storage.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.err = fmt.Errorf("the age reader's findings: %w", ErrNotPolled)
	e.pass()
	e.pass()
	if strings.Contains(logs.String(), "level=ERROR") || strings.Count(logs.String(), "level=INFO") != 1 {
		t.Fatalf("the wait is logged once at info, never as an error:\n%s", logs.String())
	}
	series := e.series()
	if !strings.Contains(series, "\nyoink_quota_pending 1") || strings.Contains(series, "\nyoink_quota_evaluated_timestamp_seconds ") {
		t.Fatalf("while waiting, pending and not evaluated:\n%s", series)
	}
	if st := e.storageOf("orders"); !reflect.DeepEqual(st, storageStatus{}) {
		t.Fatalf("a status written while waiting: %+v", st)
	}
	e.err = nil
	e.holds("shop/orders", 8*gib)
	e.pass()
	series = e.series()
	if !strings.Contains(series, "\nyoink_quota_pending 0") || !strings.Contains(series, "\nyoink_quota_evaluated_timestamp_seconds ") {
		t.Fatalf("after the first findings, evaluated and no longer pending:\n%s", series)
	}
	// a failure after that is one again
	e.err = errors.New("the age reader's findings: 500 Internal Server Error")
	e.now = e.now.Add(time.Hour)
	if err := e.storage.Pass(t.Context()); err == nil {
		t.Fatal("a failed read after the first poll passed")
	}
}
