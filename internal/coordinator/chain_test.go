package coordinator

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/failure"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// chains answers the broker's chain request from a fixed answer per point ("" for the newest).
type chains map[string]broker.ChainAnswer

func (c chains) Chain(_ context.Context, namespace, dataSet, point, _ string) (broker.ChainAnswer, error) {
	if namespace != "shop" || dataSet != "orders" {
		return broker.ChainAnswer{}, nil
	}
	return c[point], nil
}

// chainedEnv is a capture of one step whose outputs bound a delta point that continues where the newest point ends.
func chainedEnv(t *testing.T, c chains) (*env, func() *Runner) {
	e := newEnv(t)
	spec := e.reg.catalog.Procedure.Object["spec"].(map[string]any)
	spec["chain"] = map[string]any{"from": "from", "to": "to"}
	spec["actions"].(map[string]any)["capture"] = []any{map[string]any{
		"bind": "sourceReader", "exec": []any{"archive", "--since=$(chain.previousTo)"}, "stdout": map[string]any{"artifact": "dump"},
		"outputs": map[string]any{"from": map[string]any{"type": "string", "file": "/work/from"}, "to": map[string]any{"type": "string", "file": "/work/to"}},
	}}
	return e, func() *Runner { r := e.runner(); r.Chains = c; return r }
}

func captureChained(t *testing.T, e *env, runner func() *Runner, previous, from, to string) {
	t.Helper()
	reconcile := func() {
		t.Helper()
		if err := runner().Reconcile(t.Context(), e.get()); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		reconcile()
	}
	s := e.status()
	if len(s.Steps) != 1 || s.Steps[0].State != StepReleased {
		t.Fatalf("the capture step is released: %+v", s.Steps)
	}
	plan, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	if err != nil || !strings.Contains(stepPlan(plan), `"chain.previousTo":"`+previous+`"`) {
		t.Fatalf("the capture reads where the newest point ends: %v %s", err, stepPlan(plan))
	}
	outputs, _ := json.Marshal(map[string]string{"from": from, "to": to})
	endGroup(t, e, s.Steps[0].Job, map[string]core.ContainerState{"capture-1": reported(t, s.Steps[0].Digest,
		`"stdout":{"path":"/point/database.dump","bytes":4711,"digest":"sha256:`+strings.Repeat("f", 64)+`"}`, `"outputs":`+string(outputs))}, false)
	for range 3 {
		reconcile()
	}
}

func TestADeltaPointContinuesWhereTheNewestPointEndsAndItsSealRecordsItsBounds(t *testing.T) {
	e, runner := chainedEnv(t, chains{"": {Previous: &broker.ChainLink{Run: "20261127t120000z", From: "0", To: "1000"}}})
	captureChained(t, e, runner, "1000", "1000", "2000")
	s := e.status()
	if s.Phase != PhaseCaptured || len(s.Steps) != 2 || s.Steps[1].Phase != "seal" {
		t.Fatalf("the capture ends and its seal starts: %+v", s)
	}
	seal, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), s.Steps[1].Job, metav1.GetOptions{})
	if err != nil || seal.Data["chain.json"] != `{"from":"1000","to":"2000"}` {
		t.Fatalf("the seal records the point's bounds: %v %q", err, seal.Data["chain.json"])
	}
}

// The seal hands the capture's string outputs to the manifest (outputs.json), which the point's restores read.
func TestTheSealRecordsTheCapturesOutputs(t *testing.T) {
	e, runner := chainedEnv(t, chains{"": {Previous: &broker.ChainLink{Run: "20261127t120000z", From: "0", To: "1000"}}})
	captureChained(t, e, runner, "1000", "1000", "2000")
	s := e.status()
	seal, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), s.Steps[1].Job, metav1.GetOptions{})
	if err != nil || seal.Data["outputs.json"] != `{"from":"1000","to":"2000"}` {
		t.Fatalf("the seal records the capture's outputs: %v %q", err, seal.Data["outputs.json"])
	}
}

func TestADeltaPointThatDoesNotStartWhereTheNewestEndsFailsLoudly(t *testing.T) {
	e, runner := chainedEnv(t, chains{"": {Previous: &broker.ChainLink{Run: "20261127t120000z", From: "0", To: "1000"}}})
	captureChained(t, e, runner, "1000", "900", "2000")
	s := e.status()
	if s.Phase != PhaseFailed || s.Reason != string(failure.VerifyMismatch) || !strings.Contains(s.Message, "starts at 900") || !strings.Contains(s.Message, "ends at 1000") {
		t.Fatalf("an overlap fails the Backup and says where: %+v", s)
	}
}

// The first point of a chained data set has no point before it: it starts wherever its capture says, such as the day
// the data set's history begins, since a step's output is never empty; the next point continues where it ends.
func TestTheFirstDeltaPointStartsWhereItsCaptureSays(t *testing.T) {
	e, runner := chainedEnv(t, chains{})
	captureChained(t, e, runner, "", "2026-11-29T00:00:00Z", "2000")
	s := e.status()
	if s.Phase != PhaseCaptured || len(s.Steps) != 2 || s.Steps[1].Phase != "seal" {
		t.Fatalf("the first delta point's capture ends and its seal starts: %+v", s)
	}
	seal, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), s.Steps[1].Job, metav1.GetOptions{})
	if err != nil || seal.Data["chain.json"] != `{"from":"2026-11-29T00:00:00Z","to":"2000"}` {
		t.Fatalf("the seal records the first point's bounds: %v %q", err, seal.Data["chain.json"])
	}
}

// chainedRestore is a restore test of a delta point whose chain the broker answers.
func chainedRestore(t *testing.T, c chains) (restoreStatus, int) {
	t.Helper()
	e, restore, cat := restoreEnv(t)
	var catalog map[string]any
	_ = json.Unmarshal(cat.raw, &catalog)
	proc := catalog["procedure"].(map[string]any)["spec"].(map[string]any)
	proc["chain"] = map[string]any{"from": "from", "to": "to"}
	cat.raw, _ = json.Marshal(catalog)
	r := e.runner()
	r.Catalogs, r.Chains = cat, c
	b, _ := e.platform.Resource(Restores).Namespace("shop").Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	if err := r.ReconcileRestore(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	b, _ = e.platform.Resource(Restores).Namespace("shop").Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{})
	return s, len(jobs.Items)
}

func TestARestoreOfADeltaPointFailsLoudlyWhenThePointBeforeItEndsElsewhere(t *testing.T) {
	s, jobs := chainedRestore(t, chains{point: {Point: &broker.ChainLink{Run: "20261127t120000z", From: "1000", To: "2000"}, Previous: &broker.ChainLink{Run: "20261126t120000z", From: "0", To: "900"}}})
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	if s.Phase != api.Failed || c == nil || c.Reason != string(failure.VerifyMismatch) || !strings.Contains(c.Message, "starts at 1000") || !strings.Contains(c.Message, "ends at 900") || jobs != 0 {
		t.Fatalf("a gap fails the restore before it fetches anything: %+v (%d Jobs)", s, jobs)
	}
}

func TestARestoreOfADeltaPointGoesOnWhenItsChainHolds(t *testing.T) {
	s, jobs := chainedRestore(t, chains{point: {Point: &broker.ChainLink{Run: "20261127t120000z", From: "1000", To: "2000"}, Previous: &broker.ChainLink{Run: "20261126t120000z", From: "0", To: "1000"}}})
	if s.Phase == api.Failed || jobs == 0 {
		t.Fatalf("a whole chain fetches the point: %+v (%d Jobs)", s, jobs)
	}
}

// The first point of a chain, or the oldest a retention kept, has no point before it in the repository: a restore
// test of it goes on wherever it starts.
func TestARestoreOfTheFirstDeltaPointGoesOnWhereverItStarts(t *testing.T) {
	s, jobs := chainedRestore(t, chains{point: {Point: &broker.ChainLink{Run: "20261127t120000z", From: "2026-11-28T23:59:59Z", To: "2000"}}})
	if s.Phase == api.Failed || jobs == 0 {
		t.Fatalf("the first point is restored: %+v (%d Jobs)", s, jobs)
	}
}

// An into moves one point into another store, and a delta point holds only what changed since the one before it: an
// into of a chained data set fails and says how to restore it whole.
func TestAnIntoOfAChainedDataSetFailsAndNamesTheWayToRestoreItWhole(t *testing.T) {
	e, restore, cat := intoEnv(t)
	c := e.reg.catalog
	proc := c.Procedure.DeepCopy()
	proc.Object["spec"].(map[string]any)["chain"] = map[string]any{"from": "from", "to": "to"}
	c.Procedure = proc
	cat.raw, _ = json.Marshal(c)
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	if s := run.status(); s.Phase != api.Failed || !strings.Contains(s.cause(), "--since") {
		t.Fatalf("an into of deltas fails: %+v", s)
	}
}

// A seal that has written its point leaves that point as the data set's newest while its Job still runs: the chain
// was decided before the seal began, and a later pass does not hold the point against itself.
func TestASealingDeltaPointIsNotCheckedAgainstItself(t *testing.T) {
	links := chains{"": {Previous: &broker.ChainLink{Run: "20261127t120000z", From: "0", To: "1000"}}}
	e, runner := chainedEnv(t, links)
	captureChained(t, e, runner, "1000", "1000", "2000")
	if s := e.status(); s.Phase != PhaseCaptured {
		t.Fatalf("the seal starts: %+v", s)
	}
	// the seal wrote the point: the broker now answers it as the newest
	links[""] = broker.ChainAnswer{Previous: &broker.ChainLink{Run: "20261128t120000z", From: "1000", To: "2000"}}
	for range 3 {
		if err := runner().Reconcile(t.Context(), e.get()); err != nil {
			t.Fatal(err)
		}
	}
	if s := e.status(); s.Phase != PhaseCaptured || len(s.Steps) != 2 || s.Steps[1].Phase != "seal" {
		t.Fatalf("the sealing point is held against itself: %+v", s)
	}
}
