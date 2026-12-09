package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/stream"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// chainFixtureStart is where the fixture's first point starts: the day its history begins, never the empty word.
const chainFixtureStart = "2026-11-28T23:59:59Z"

// TestChainFixtureTool is the capture of the chained end-to-end test, run by the real step executor: it writes the
// point's start (the previous end it was given, or chainFixtureStart for the first point) and its end as the step's
// outputs, as a delta capture over an append-only store does.
func TestChainFixtureTool(t *testing.T) {
	if os.Getenv("YOINK_CHAIN_FIXTURE") != "yes" {
		return
	}
	previous, end := os.Args[3], os.Args[4]
	from := previous
	if from == "" {
		from = chainFixtureStart
	}
	if os.WriteFile("from", []byte(from), 0o600) != nil || os.WriteFile("to", []byte(end), 0o600) != nil {
		os.Exit(16)
	}
	fmt.Print("delta " + end) // the point's artifact, the step's standard output
	os.Exit(0)
}

// A chained data set's first and second points through both contracts: the capture runs in the real step executor,
// which refuses an empty output, and the coordinator's seal checks each start against the point before it. The first
// point starts where its capture says, the second where the first ends.
func TestAChainedDataSetSealsItsFirstPointAndTheNextContinuesIt(t *testing.T) {
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOINK_CHAIN_FIXTURE", "yes")
	links := chains{}
	sealed := func(end string) string {
		t.Helper()
		e := newEnv(t)
		spec := e.reg.catalog.Procedure.Object["spec"].(map[string]any)
		spec["chain"] = map[string]any{"from": "from", "to": "to"}
		spec["actions"].(map[string]any)["capture"] = []any{map[string]any{
			"exec":    []any{tool, "-test.run=^TestChainFixtureTool$", "--", "$(chain.previousTo)", end},
			"env":     map[string]any{"YOINK_CHAIN_FIXTURE": "yes"},
			"stdout":  map[string]any{"artifact": "dump"},
			"outputs": map[string]any{"from": map[string]any{"type": "string", "file": "/work/from"}, "to": map[string]any{"type": "string", "file": "/work/to"}},
		}}
		runner := func() *Runner { r := e.runner(); r.Chains = links; return r }
		for range 3 {
			if err := runner().Reconcile(t.Context(), e.get()); err != nil {
				t.Fatal(err)
			}
		}
		s := e.status()
		if len(s.Steps) != 1 || s.Steps[0].State != StepReleased {
			t.Fatalf("the capture step is released: %+v", s.Steps)
		}
		plan, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		attempt := t.TempDir()
		if err := procedure.Execute(t.Context(), []byte(stepPlan(plan)), s.Steps[0].Digest, sealStreams(t), t.TempDir(), attempt); err != nil {
			t.Fatalf("the step executor runs the capture: %v", err)
		}
		result, err := os.ReadFile(filepath.Join(attempt, "result.json"))
		if err != nil {
			t.Fatal(err)
		}
		report, _ := json.Marshal(api.StepReport{Result: json.RawMessage(result)})
		endGroup(t, e, s.Steps[0].Job, map[string]core.ContainerState{"capture-1": {Terminated: &core.ContainerStateTerminated{Reason: "Completed", Message: string(report)}}}, false)
		for range 3 {
			if err := runner().Reconcile(t.Context(), e.get()); err != nil {
				t.Fatal(err)
			}
		}
		s = e.status()
		if s.Phase != PhaseCaptured || len(s.Steps) != 2 || s.Steps[1].Phase != "seal" {
			t.Fatalf("the capture ends and its seal starts: %+v", s)
		}
		seal, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), s.Steps[1].Job, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return seal.Data["chain.json"]
	}
	if got := sealed("2026-11-30T00:00:00Z"); got != `{"from":"`+chainFixtureStart+`","to":"2026-11-30T00:00:00Z"}` {
		t.Fatalf("the first point starts where its capture says: %s", got)
	}
	// the seal stored it: the broker answers it as the newest point
	links[""] = broker.ChainAnswer{Previous: &broker.ChainLink{Run: "20261130t000000z", From: chainFixtureStart, To: "2026-11-30T00:00:00Z"}}
	if got := sealed("2026-12-01T00:00:00Z"); got != `{"from":"2026-11-30T00:00:00Z","to":"2026-12-01T00:00:00Z"}` {
		t.Fatalf("the second point continues where the first ends: %s", got)
	}
}

// sealStreams is a capture's stream server that takes every stream as a seal does, keeping nothing of it.
func sealStreams(t *testing.T) stream.Endpoint {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- stream.Serve(ctx, dir, 1, func(_ context.Context, _ stream.Request, pipe io.ReadWriter) stream.Result {
			c := stream.NewCounter()
			if _, err := io.Copy(c, pipe); err != nil {
				return stream.Result{Error: err.Error()}
			}
			return c.Result()
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return stream.Dir(dir)
}
