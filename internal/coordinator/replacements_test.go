package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
)

type replacementEnv struct {
	t        *testing.T
	platform *dynfake.FakeDynamicClient
	checks   *Replacements
	stored   *storedPoints
	now      time.Time
}

var (
	frozenDigest = "sha256:" + strings.Repeat("a", 64)
	oldImage     = "sha256:" + strings.Repeat("e", 64)
)

// storedPoints is what the broker says each data set's repository holds, by <namespace>/<name>.
type storedPoints struct {
	points map[string][]broker.OldestPoint
	why    string
	err    error
	asked  int
}

func (s *storedPoints) OldestPoints(_ context.Context, namespace, dataSet string) ([]broker.OldestPoint, string, error) {
	s.asked++
	return s.points[namespace+"/"+dataSet], s.why, s.err
}

// storedPoint is the broker's answer about the point succeededBackup(name, ...) sealed.
func storedPoint(name string, gen int64, image, run string) broker.OldestPoint {
	return broker.OldestPoint{Point: "sha256:" + strings.Repeat(name[len(name)-1:], 64), Run: run,
		Procedure: &procedure.FrozenProcedure{Kind: "ClusterBackupProcedure", Name: "postgres", UID: "uid-postgres", Generation: gen, Digest: frozenDigest},
		Runtimes:  []procedure.FrozenRuntime{{Kind: "ClusterBackupRuntime", Name: "postgres-client", Digest: image}}}
}

// succeededBackup is a sealed point of shop/<dataSet> frozen with generation gen of the procedure postgres and the image.
func succeededBackup(name, dataSet string, gen int64, image, run string, started time.Time) *unstructured.Unstructured {
	b := object(g, "Backup", "shop", name, map[string]any{"dataSetRef": map[string]any{"name": dataSet}})
	b.Object["status"] = map[string]any{
		"phase": PhaseSucceeded, "startedAt": started.Format(time.RFC3339),
		"point":         map[string]any{"id": "sha256:" + strings.Repeat(name[len(name)-1:], 64), "run": run, "bytes": int64(1)},
		"procedure":     map[string]any{"kind": "ClusterBackupProcedure", "name": "postgres", "uid": "uid-postgres", "generation": gen, "digest": frozenDigest},
		"runtimeImages": []any{map[string]any{"digest": image, "platform": "linux/amd64"}},
		"runtimes":      []any{map[string]any{"kind": "ClusterBackupRuntime", "name": "postgres-client", "digest": image}},
	}
	return b
}

func newReplacementEnv(t *testing.T) *replacementEnv {
	t.Helper()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	proc := object(g, "ClusterBackupProcedure", "", "postgres", map[string]any{"replaces": []any{map[string]any{"allEarlier": true, "reason": "a fixed compare"}}})
	proc.SetGeneration(4)
	orders := object(g, "DataSet", "shop", "orders", map[string]any{})
	orders.Object["status"] = map[string]any{"enrollment": map[string]any{"tier": "t1"}}
	quiet := object(g, "DataSet", "shop", "quiet", map[string]any{})
	quiet.Object["status"] = map[string]any{"enrollment": map[string]any{"tier": "t0"}}
	tested := object(g, "BackupTier", "", "t1", map[string]any{"restoreTests": []any{map[string]any{"every": "168h", "select": []any{"latest"}}}})
	untested := object(g, "BackupTier", "", "t0", map[string]any{})
	objects := []kruntime.Object{proc, orders, quiet, tested, untested,
		succeededBackup("orders-1", "orders", 2, oldImage, "20261120t000000z", now.Add(-240*time.Hour)),
		succeededBackup("orders-2", "orders", 2, oldImage, "20261121t000000z", now.Add(-216*time.Hour)),
		succeededBackup("orders-3", "orders", 3, oldImage, "20261122t000000z", now.Add(-192*time.Hour)),
		succeededBackup("orders-4", "orders", 4, oldImage, "20261123t000000z", now.Add(-168*time.Hour)), // the current generation
		succeededBackup("quiet-5", "quiet", 3, oldImage, "20261122t000000z", now.Add(-192*time.Hour)),
	}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Restores: "RestoreList", api.DataSets: "DataSetList", api.BackupTiers: "BackupTierList",
		ClusterProcedures: "ClusterBackupProcedureList", NamespacedProcedures: "BackupProcedureList",
		Runtimes: "ClusterBackupRuntimeList", NamespacedRuntimes: "BackupRuntimeList",
	}, objects...)
	e := &replacementEnv{t: t, platform: platform, now: now, stored: &storedPoints{}}
	e.checks = &Replacements{
		Runner: &Runner{Cluster: "east", Catalogs: catalogs{}, Platform: coordinatorAPI.Dynamic(platform), Journal: testJournal, Now: func() time.Time { return e.now },
			Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
		Failed: NewReplacementMetrics(&metrics.Registry{}),
		Points: e.stored,
	}
	return e
}

func (e *replacementEnv) pass() {
	e.t.Helper()
	if err := e.checks.Pass(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *replacementEnv) status(gvr schema.GroupVersionResource, namespace, name string) api.ReplacementStatusView {
	e.t.Helper()
	o, err := e.platform.Resource(gvr).Namespace(namespace).Get(e.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	var s api.ReplacementStatusView
	_ = api.Decode(o.Object, &s, "status")
	return s
}

func (e *replacementEnv) restores() []unstructured.Unstructured {
	e.t.Helper()
	list, err := e.platform.Resource(Restores).Namespace("shop").List(e.t.Context(), metav1.ListOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return list.Items
}

func (e *replacementEnv) end(name, phase, message string) {
	e.t.Helper()
	r, err := e.platform.Resource(Restores).Namespace("shop").Get(e.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	r.Object["status"] = map[string]any{"phase": phase, "message": message}
	if _, err := e.platform.Resource(Restores).Namespace("shop").UpdateStatus(e.t.Context(), r, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
}

func condition(s api.ReplacementStatusView) api.ConditionView {
	for _, c := range s.Conditions {
		if c.Type == "ReplacementsVerified" {
			return c
		}
	}
	return api.ConditionView{}
}

func TestAProcedureReplacementIsTestedOnTheOldestAndNewestPointOfEachReplacedGenerationOneAtATime(t *testing.T) {
	e := newReplacementEnv(t)
	e.pass()
	s := e.status(ClusterProcedures, "", "postgres")
	var got []string
	for _, c := range s.ReplacementChecks {
		got = append(got, c.DataSet+" "+c.Replaced[:12]+" "+c.Which+" "+c.Result)
	}
	want := []string{
		"shop/orders generation 2 oldest Running", "shop/orders generation 2 newest Pending",
		"shop/orders generation 3 oldest Pending",
		// its tier runs no restore tests
		"shop/quiet generation 3 oldest Skipped",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") || s.ObservedGeneration != 4 {
		t.Fatalf("checks\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if c := condition(s); c.Status != "Unknown" || c.Reason != "RestoreTestsRunning" {
		t.Fatalf("condition %+v", c)
	}
	restores := e.restores()
	if len(restores) != 1 {
		t.Fatalf("%d Restores, want one at a time", len(restores))
	}
	spec := restores[0].Object["spec"].(map[string]any)
	check := spec["replacementCheck"].(map[string]any)
	if spec["mode"] != api.ModeDrill || spec["recoveryPointRef"].(map[string]any)["id"] != "sha256:"+strings.Repeat("1", 64) ||
		check["kind"] != "ClusterBackupProcedure" || check["which"] != "oldest" {
		t.Fatalf("restore spec %v", spec)
	}
	// while it runs, no other starts
	e.pass()
	if len(e.restores()) != 1 {
		t.Fatal("a second check started while the first runs")
	}
	// the first passes, the second starts; the second fails
	e.end(restores[0].GetName(), api.RestoreVerified, "")
	e.pass()
	if len(e.restores()) != 2 {
		t.Fatalf("%d Restores after the first passed, want 2", len(e.restores()))
	}
	second := e.status(ClusterProcedures, "", "postgres").ReplacementChecks[1]
	message := strings.Repeat("界", 1023) + "é"
	e.end(second.Restore, api.Failed, message)
	e.pass()
	s = e.status(ClusterProcedures, "", "postgres")
	if s.ReplacementChecks[0].Result != CheckSucceeded || s.ReplacementChecks[1].Result != CheckFailed ||
		s.ReplacementChecks[1].Message != message || s.ReplacementChecks[2].Result != CheckRunning {
		t.Fatalf("checks %+v", s.ReplacementChecks)
	}
	if c := condition(s); c.Status != "False" || c.Reason != "RestoreTestsFailed" || !strings.Contains(c.Message, "newest generation 2") {
		t.Fatalf("condition %+v", c)
	}
	if v, _ := e.checks.Failed.Value(map[string]string{"kind": "ClusterBackupProcedure", "namespace": "", "name": "postgres"}); v != 1 {
		t.Fatalf("failed metric %v", v)
	}
}

func TestAChangedReplacementIsCheckedAgain(t *testing.T) {
	e := newReplacementEnv(t)
	e.pass()
	first := e.status(ClusterProcedures, "", "postgres")
	e.end(first.ReplacementChecks[0].Restore, api.RestoreVerified, "")
	e.pass()
	proc, _ := e.platform.Resource(ClusterProcedures).Get(t.Context(), "postgres", metav1.GetOptions{})
	proc.SetGeneration(5)
	if _, err := e.platform.Resource(ClusterProcedures).Update(t.Context(), proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	s := e.status(ClusterProcedures, "", "postgres")
	if s.ObservedGeneration != 5 || s.ReplacementChecks[0].Result == CheckSucceeded {
		t.Fatalf("after a new generation: %+v", s)
	}
}

func TestARuntimeReplacementIsTestedOnThePointsFrozenWithTheReplacedImage(t *testing.T) {
	e := newReplacementEnv(t)
	// no procedure replacement this time: the runtime's alone
	proc, _ := e.platform.Resource(ClusterProcedures).Get(t.Context(), "postgres", metav1.GetOptions{})
	unstructured.RemoveNestedField(proc.Object, "spec", "replaces")
	if _, err := e.platform.Resource(ClusterProcedures).Update(t.Context(), proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	rt := object(g, "ClusterBackupRuntime", "", "postgres-client", map[string]any{
		"image":    map[string]any{"digest": "sha256:" + strings.Repeat("f", 64), "platform": "linux/amd64"},
		"replaces": []any{map[string]any{"digest": oldImage, "reason": "the earlier image's compare"}},
	})
	if _, err := e.platform.Resource(Runtimes).Create(t.Context(), rt, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	s := e.status(Runtimes, "", "postgres-client")
	if len(s.ReplacementChecks) != 3 || s.ReplacementChecks[0].Replaced != oldImage || s.ReplacementChecks[0].Which != "oldest" ||
		s.ReplacementChecks[1].Which != "newest" || s.ReplacementChecks[2].Result != CheckSkipped {
		t.Fatalf("checks %+v", s.ReplacementChecks)
	}
	if len(e.restores()) != 1 {
		t.Fatal("no check started")
	}
}

// A runtime takes over only the points frozen with that runtime: another runtime with the same image, a namespaced one
// of another namespace above all, replaces nothing of them, since a restore runs each point with its own runtime.
func TestARuntimeReplacementLeavesThePointsOfOtherRuntimesThatShareTheImage(t *testing.T) {
	e := newReplacementEnv(t)
	proc, _ := e.platform.Resource(ClusterProcedures).Get(t.Context(), "postgres", metav1.GetOptions{})
	unstructured.RemoveNestedField(proc.Object, "spec", "replaces")
	if _, err := e.platform.Resource(ClusterProcedures).Update(t.Context(), proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	spec := map[string]any{
		"image":    map[string]any{"digest": "sha256:" + strings.Repeat("f", 64), "platform": "linux/amd64"},
		"replaces": []any{map[string]any{"digest": oldImage, "reason": "another runtime's compare"}},
	}
	other := object(g, "ClusterBackupRuntime", "", "other-client", spec)
	if _, err := e.platform.Resource(Runtimes).Create(t.Context(), other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	elsewhere := object(g, "BackupRuntime", "search", "postgres-client", spec)
	if _, err := e.platform.Resource(NamespacedRuntimes).Namespace("search").Create(t.Context(), elsewhere, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if s := e.status(Runtimes, "", "other-client"); len(s.ReplacementChecks) != 0 {
		t.Fatalf("another cluster runtime took over the points: %+v", s.ReplacementChecks)
	}
	if s := e.status(NamespacedRuntimes, "search", "postgres-client"); len(s.ReplacementChecks) != 0 {
		t.Fatalf("a runtime of another namespace took over the points: %+v", s.ReplacementChecks)
	}
	if len(e.restores()) != 0 {
		t.Fatal("a check started")
	}
}

// Checks recorded for points the declaration no longer takes over, by an earlier build's matching above all, are
// dropped at the next pass of the same generation, so their failures stop counting; checks of points it still takes
// over keep their results.
func TestChecksOfPointsTheDeclarationNoLongerTakesOverAreDropped(t *testing.T) {
	e := newReplacementEnv(t)
	proc, _ := e.platform.Resource(ClusterProcedures).Get(t.Context(), "postgres", metav1.GetOptions{})
	unstructured.RemoveNestedField(proc.Object, "spec", "replaces")
	if _, err := e.platform.Resource(ClusterProcedures).Update(t.Context(), proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	spec := map[string]any{
		"image":    map[string]any{"digest": "sha256:" + strings.Repeat("f", 64), "platform": "linux/amd64"},
		"replaces": []any{map[string]any{"digest": oldImage, "reason": "a shared image's compare"}},
	}
	point := func(n string) string { return "sha256:" + strings.Repeat(n, 64) }
	check := func(p, which, result string) any {
		return map[string]any{"replaced": oldImage, "dataSet": "shop/orders", "point": point(p), "which": which, "result": result}
	}
	// a runtime of another namespace that an earlier build let claim shop's points, and failed on them
	elsewhere := object(g, "BackupRuntime", "search", "tools", spec)
	elsewhere.SetGeneration(2)
	elsewhere.Object["status"] = map[string]any{"observedGeneration": int64(2), "replacementChecks": []any{
		check("1", "oldest", CheckFailed), check("4", "newest", CheckFailed)}}
	if _, err := e.platform.Resource(NamespacedRuntimes).Namespace("search").Create(t.Context(), elsewhere, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// the points' own runtime, whose recorded check of a point it does take over stays
	own := object(g, "ClusterBackupRuntime", "", "postgres-client", spec)
	own.SetGeneration(3)
	own.Object["status"] = map[string]any{"observedGeneration": int64(3), "replacementChecks": []any{
		check("1", "oldest", CheckSucceeded), check("4", "newest", CheckFailed)}}
	if _, err := e.platform.Resource(Runtimes).Create(t.Context(), own, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	s := e.status(NamespacedRuntimes, "search", "tools")
	if len(s.ReplacementChecks) != 0 || condition(s).Status != "True" {
		t.Fatalf("checks of points it does not take over stayed: %+v", s)
	}
	if v, _ := e.checks.Failed.Value(map[string]string{"kind": "BackupRuntime", "namespace": "search", "name": "tools"}); v != 0 {
		t.Fatalf("their failures still count: %v", v)
	}
	if o := e.status(Runtimes, "", "postgres-client"); len(o.ReplacementChecks) != 2 || o.ReplacementChecks[0].Result != CheckSucceeded ||
		o.ReplacementChecks[1].Result != CheckFailed {
		t.Fatalf("the own runtime's checks changed: %+v", o.ReplacementChecks)
	}
}

// A declaration that no longer declares any replacement drops the checks and the condition ReplacementsVerified that
// its earlier generation recorded: a failed check of a replacement it withdrew says nothing about it any more (a
// procedure kept "RestoreTestsFailed" from a withdrawn replacement after its metric stopped counting it).
func TestAWithdrawnReplacementLeavesNoChecksBehind(t *testing.T) {
	e := newReplacementEnv(t)
	e.pass()
	first := e.status(ClusterProcedures, "", "postgres")
	e.end(first.ReplacementChecks[0].Restore, api.Failed, "its artifact is not one the point holds")
	e.pass()
	if c := condition(e.status(ClusterProcedures, "", "postgres")); c.Reason != "RestoreTestsFailed" {
		t.Fatalf("condition %+v", c)
	}
	proc, _ := e.platform.Resource(ClusterProcedures).Get(t.Context(), "postgres", metav1.GetOptions{})
	unstructured.RemoveNestedField(proc.Object, "spec", "replaces")
	proc.SetGeneration(5)
	if _, err := e.platform.Resource(ClusterProcedures).Update(t.Context(), proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	s := e.status(ClusterProcedures, "", "postgres")
	if len(s.ReplacementChecks) != 0 || condition(s).Type != "" {
		t.Fatalf("a withdrawn replacement keeps %+v", s)
	}
}

type replacementCatalogs struct {
	Catalogs
	raw   map[string][]byte
	reads int
}

func (c *replacementCatalogs) PointCatalog(_ context.Context, _, _, id string) (PointDeclarations, error) {
	c.reads++
	return PointDeclarations{Catalog: c.raw[id]}, nil
}

// frozenCatalogs gives the numbered Backups in legacy the retired artifact type and the rest a file.
func (e *replacementEnv) frozenCatalogs(legacy string) *replacementCatalogs {
	c := &replacementCatalogs{raw: map[string][]byte{}}
	t := e.t
	t.Helper()
	backups := e.platform.Resource(Backups).Namespace("shop")
	for _, n := range []string{"1", "2", "3", "4", "5"} {
		name := "orders-" + n
		if n == "5" {
			name = "quiet-5"
		}
		b, err := backups.Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		artifact := map[string]any{"path": "/point/objects.tar"}
		if strings.Contains(legacy, n) {
			artifact = map[string]any{"type": "versionedObjectSet", "inventory": "/point/objects.json", "source": "repository"}
		}
		proc := object(g, "ClusterBackupProcedure", "", "postgres", map[string]any{"artifacts": map[string]any{"repository": artifact}})
		raw, err := json.Marshal(map[string]any{"procedure": proc})
		if err != nil {
			t.Fatal(err)
		}
		id, _, _ := unstructured.NestedString(b.Object, "status", "point", "id")
		c.raw[id] = raw
		frozen, _ := frozenDeclarations(raw)
		if err := unstructured.SetNestedField(b.Object, frozen.Digest, "status", "procedure", "digest"); err != nil {
			t.Fatal(err)
		}
		if _, err := backups.UpdateStatus(t.Context(), b, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestOnlyObjectSetPointsNeedNoReplacementChecks(t *testing.T) {
	e := newReplacementEnv(t)
	e.checks.Catalogs = e.frozenCatalogs("12345")
	e.pass()
	s := e.status(ClusterProcedures, "", "postgres")
	if len(e.restores()) != 0 || len(s.ReplacementChecks) != 0 || condition(s).Reason != "NoPoints" {
		t.Fatalf("checked an unsupported point: %+v", s)
	}
}

func TestReplacementChecksExcludeObjectSetsBeforePickingEndpoints(t *testing.T) {
	e := newReplacementEnv(t)
	rt := object(g, "ClusterBackupRuntime", "", "postgres-client", map[string]any{
		"replaces": []any{map[string]any{"digest": oldImage, "reason": "a fixed compare"}},
	})
	if _, err := e.platform.Resource(Runtimes).Create(t.Context(), rt, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	c := e.frozenCatalogs("12")
	e.checks.Catalogs = c
	e.pass()
	proc := e.status(ClusterProcedures, "", "postgres")
	third := "sha256:" + strings.Repeat("3", 64)
	if len(proc.ReplacementChecks) != 2 || proc.ReplacementChecks[0].Point != third || proc.ReplacementChecks[0].Result != CheckRunning {
		t.Fatalf("allEarlier picked an object set: %+v", proc)
	}
	image := e.status(Runtimes, "", "postgres-client")
	if len(image.ReplacementChecks) != 3 || image.ReplacementChecks[0].Point != third || image.ReplacementChecks[1].Point != "sha256:"+strings.Repeat("4", 64) {
		t.Fatalf("runtime endpoints: %+v", image)
	}
	e.pass()
	if c.reads != 2 {
		t.Fatalf("read %d catalogs for two distinct frozen specs", c.reads)
	}
}

func TestExistingObjectSetFailureStopsCounting(t *testing.T) {
	e := newReplacementEnv(t)
	c := e.frozenCatalogs("12")
	// A previous coordinator attempted the first two points without checking their format.
	e.pass()
	first := e.restores()[0]
	e.end(first.GetName(), api.Failed, "fetch failed")
	e.pass()
	s := e.status(ClusterProcedures, "", "postgres")
	if condition(s).Status != "False" {
		t.Fatal(s)
	}
	e.checks.Catalogs = c
	e.pass()
	s = e.status(ClusterProcedures, "", "postgres")
	if condition(s).Status != "Unknown" || len(s.ReplacementChecks) != 3 || s.ReplacementChecks[0].Result != CheckRunning {
		t.Fatalf("obsolete failure stayed: %+v", s)
	}
	labels := map[string]string{"kind": "ClusterBackupProcedure", "namespace": "", "name": "postgres"}
	if v, ok := e.checks.Failed.Value(labels); !ok || v != 0 {
		t.Fatalf("failed checks: %v", v)
	}
	// Let the second object-set check finish before starting a check of a file point.
	e.end(s.ReplacementChecks[0].Restore, api.Failed, "fetch failed")
	e.pass()
	s = e.status(ClusterProcedures, "", "postgres")
	if len(s.ReplacementChecks) != 2 || s.ReplacementChecks[0].Result != CheckRunning || condition(s).Status != "Unknown" {
		t.Fatalf("counted an obsolete check as it ended: %+v", s)
	}
	e.end(s.ReplacementChecks[0].Restore, api.Failed, "fetch failed")
	e.pass()
	if v, _ := e.checks.Failed.Value(labels); v != 1 {
		t.Fatalf("lost genuine failure: %v", v)
	}
}

// onlyRuns replaces the environment's Backups with those of five points of one generation of shop/orders of which the
// cluster still holds the runs of the last three, as it keeps them; the repository holds all five.
func (e *replacementEnv) onlyRuns() {
	t := e.t
	t.Helper()
	backups := e.platform.Resource(Backups).Namespace("shop")
	for _, name := range []string{"orders-1", "orders-2", "orders-3", "orders-4", "quiet-5"} {
		if err := backups.Delete(t.Context(), name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for i, name := range []string{"orders-3", "orders-4", "orders-5"} {
		b := succeededBackup(name, "orders", 2, oldImage, fmt.Sprintf("2026112%dt000000z", i+2), e.now.Add(time.Duration(i-8)*24*time.Hour))
		if _, err := backups.Create(t.Context(), b, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	e.stored.points = map[string][]broker.OldestPoint{"shop/orders": {storedPoint("orders-1", 2, oldImage, "20261120t000000z")}}
}

func checkedPoints(s api.ReplacementStatusView) string {
	var got []string
	for _, c := range s.ReplacementChecks {
		got = append(got, c.Which+" "+c.Point[7:8]+" "+c.Result)
	}
	return strings.Join(got, ", ")
}

func TestTheOldestPointCheckedIsTheOldestStoredOneNotTheOldestOfTheBackupRuns(t *testing.T) {
	e := newReplacementEnv(t)
	e.onlyRuns()
	e.pass()
	s := e.status(ClusterProcedures, "", "postgres")
	if got, want := checkedPoints(s), "oldest 1 Running, newest 5 Pending"; got != want {
		t.Fatalf("checks %s, want %s", got, want)
	}
}

func TestAPointOfAReplacedGenerationThatOnlyTheRepositoryHoldsIsChecked(t *testing.T) {
	e := newReplacementEnv(t)
	e.onlyRuns()
	e.stored.points["shop/orders"] = append(e.stored.points["shop/orders"], storedPoint("orders-2", 1, oldImage, "20261119t000000z"))
	e.pass()
	s := e.status(ClusterProcedures, "", "postgres")
	if got, want := checkedPoints(s), "oldest 2 Running, oldest 1 Pending, newest 5 Pending"; got != want || !strings.HasPrefix(s.ReplacementChecks[0].Replaced, "generation 1 ") {
		t.Fatalf("checks %s, want %s", got, want)
	}
	if c := condition(s); strings.Contains(c.Message, "Backup runs") {
		t.Fatalf("condition %+v", c)
	}
}

// The Backup of an oldest stored point is gone, or soon will be, so the broker says whether the point is still there.
func TestAnOldestStoredPointIsCheckedUntilTheRepositoryNoLongerHoldsIt(t *testing.T) {
	e := newReplacementEnv(t)
	e.onlyRuns()
	e.pass()
	first := e.status(ClusterProcedures, "", "postgres")
	e.pass()
	e.end(first.ReplacementChecks[0].Restore, api.Failed, "the dump is damaged")
	e.pass()
	e.pass()
	if got, want := checkedPoints(e.status(ClusterProcedures, "", "postgres")), "oldest 1 Failed, newest 5 Running"; got != want {
		t.Fatalf("checks %s, want %s", got, want)
	}
	// an unreadable broker drops nothing
	e.stored.points, e.stored.err = nil, Retryable{errors.New("refused")}
	e.now = e.now.Add(2 * time.Hour)
	e.pass()
	if got, want := checkedPoints(e.status(ClusterProcedures, "", "postgres")), "oldest 1 Failed, newest 5 Running"; got != want {
		t.Fatalf("checks %s, want %s", got, want)
	}
	// the point expires
	e.stored.err = nil
	e.stored.points = map[string][]broker.OldestPoint{"shop/orders": {storedPoint("orders-2", 2, oldImage, "20261121t000000z")}}
	e.now = e.now.Add(2 * time.Hour)
	e.pass()
	if got, want := checkedPoints(e.status(ClusterProcedures, "", "postgres")), "newest 5 Running"; got != want {
		t.Fatalf("checks %s, want %s", got, want)
	}
}

func TestAPendingOldestCheckTakesTheOldestPointStoredWhenItStarts(t *testing.T) {
	e := newReplacementEnv(t)
	e.onlyRuns()
	e.stored.points["shop/orders"] = append(e.stored.points["shop/orders"], storedPoint("orders-2", 1, oldImage, "20261119t000000z"))
	e.pass()
	// while the check of generation 1 runs, the oldest point of generation 2 expires
	e.stored.points = map[string][]broker.OldestPoint{"shop/orders": {storedPoint("orders-2", 2, oldImage, "20261121t000000z")}}
	e.now = e.now.Add(2 * time.Hour)
	e.pass()
	s := e.status(ClusterProcedures, "", "postgres")
	if got, want := checkedPoints(s), "oldest 2 Running, oldest 2 Pending, newest 5 Pending"; got != want {
		t.Fatalf("checks %s, want %s", got, want)
	}
}

// As a scheduled restore test of an older point, a check is not replaced by a weaker one while the broker cannot be
// read: none starts, the status says why, and a later pass plans again.
func TestNoReplacementIsCheckedWhileTheStoredPointsCannotBeRead(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"unreachable":         {Retryable{errors.New(`Post "http://broker.example/v1/oldest?signature=secret": refused`)}, "the broker could not be read"},
		"an unreadable point": {UnreadablePoint("the catalog of the point of run r cannot be read"), "the catalog of the point of run r cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReplacementEnv(t)
			e.onlyRuns()
			e.stored.err = tc.err
			e.pass()
			e.pass()
			s := e.status(ClusterProcedures, "", "postgres")
			c := condition(s)
			if len(e.restores()) != 0 || len(s.ReplacementChecks) != 0 || s.ObservedGeneration != 0 || c.Status != "Unknown" || c.Reason != api.ReasonPickFailed ||
				c.ObservedGeneration != 4 || !strings.Contains(c.Message, "shop/orders") || !strings.Contains(c.Message, tc.want) || strings.Contains(c.Message, "secret") {
				t.Fatalf("status %+v", s)
			}
			if e.stored.asked != 1 {
				t.Fatalf("asked %d times within the retry delay", e.stored.asked)
			}
			e.stored.err = nil
			e.now = e.now.Add(pickRetry)
			e.pass()
			if got, want := checkedPoints(e.status(ClusterProcedures, "", "postgres")), "oldest 1 Running, newest 5 Pending"; got != want {
				t.Fatalf("checks %s, want %s", got, want)
			}
		})
	}
}

func TestAChecksConditionSaysWhenTheStoredPointsAreUnknown(t *testing.T) {
	e := newReplacementEnv(t)
	e.onlyRuns()
	e.stored.points, e.stored.why = nil, "the broker is not told how long the backups' repository keeps a point"
	e.pass()
	const want = "not of the stored points: the broker is not told how long the backups' repository keeps a point."
	s := e.status(ClusterProcedures, "", "postgres")
	if got := checkedPoints(s); got != "oldest 3 Running, newest 5 Pending" || !strings.HasSuffix(condition(s).Message, want) {
		t.Fatalf("checks %s, condition %+v", got, condition(s))
	}
	e.end(s.ReplacementChecks[0].Restore, api.RestoreVerified, "")
	e.pass()
	e.end(e.status(ClusterProcedures, "", "postgres").ReplacementChecks[1].Restore, api.RestoreVerified, "")
	e.pass()
	if c := condition(e.status(ClusterProcedures, "", "postgres")); c.Status != "True" || !strings.HasSuffix(c.Message, want) {
		t.Fatalf("condition %+v", c)
	}
}
