package coordinator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/metrics"
)

func subjectLabels(r enrollment.Result) map[string]string {
	return map[string]string{
		"dataset": r.Namespace + "/" + r.Name, "subject_kind": r.SubjectKind, "subject_name": r.SubjectName,
		"policy": r.Policy, "tier": r.Tier, "state": r.State,
	}
}

func TestCoverageServesEverySelectedSubjectWithItsState(t *testing.T) {
	registered := enrollment.Result{Namespace: "shop", Name: "orders", State: "Registered", SubjectAPIVersion: "stores.example.com/v1", SubjectKind: "Postgres", SubjectName: "orders", Policy: "postgres", Tier: "t2"}
	conflict := enrollment.Result{Namespace: "shop", Name: "carts", State: "NameConflict", SubjectAPIVersion: "stores.example.com/v1", SubjectKind: "Postgres", SubjectName: "carts", Policy: "postgres", Tier: "t2"}
	optedOut := enrollment.Result{Namespace: "lab", Name: "scratch", State: "Disabled", SubjectAPIVersion: "stores.example.com/v1", SubjectKind: "Postgres", SubjectName: "scratch", Policy: "postgres"}
	results := []enrollment.Result{registered, conflict, optedOut}
	reg := &metrics.Registry{}
	now := time.Unix(1_800_000_000, 0)
	c := &Coverage{Preview: func(context.Context) ([]enrollment.Result, error) { return results, nil }, Now: func() time.Time { return now }}
	c.Register(reg)

	if err := c.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if v, ok := c.subjects.Value(subjectLabels(r)); !ok || v != 1 {
			t.Errorf("%s/%s: got %v, %v; want 1", r.Namespace, r.Name, v, ok)
		}
	}
	if v, _ := c.passed.Value(nil); v != float64(now.Unix()) {
		t.Errorf("pass time %v, want %v", v, now.Unix())
	}

	// a subject registered since the last pass loses its old state's series
	results = []enrollment.Result{registered, {Namespace: "shop", Name: "carts", State: "Registered", SubjectAPIVersion: "stores.example.com/v1", SubjectKind: "Postgres", SubjectName: "carts", Policy: "postgres", Tier: "t2"}}
	if err := c.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.subjects.Value(subjectLabels(conflict)); ok {
		t.Error("the subject's former state is still served")
	}
	if _, ok := c.subjects.Value(subjectLabels(optedOut)); ok {
		t.Error("a subject no policy selects any more is still served")
	}
}

func TestCoverageKeepsItsLastPassWhenThePreviewFails(t *testing.T) {
	reg := &metrics.Registry{}
	start := time.Unix(1_800_000_000, 0)
	now := start
	fail := false
	r := enrollment.Result{Namespace: "shop", Name: "orders", State: "WouldRegister", SubjectKind: "Postgres", SubjectName: "orders", Policy: "postgres", Tier: "t2"}
	c := &Coverage{Preview: func(context.Context) ([]enrollment.Result, error) {
		if fail {
			return nil, errors.New("the API server is unavailable")
		}
		return []enrollment.Result{r}, nil
	}, Now: func() time.Time { return now }}
	c.Register(reg)
	if err := c.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	fail, now = true, start.Add(time.Hour)
	if err := c.Pass(t.Context()); err == nil {
		t.Fatal("a failed preview passed")
	}
	if v, ok := c.subjects.Value(subjectLabels(r)); !ok || v != 1 {
		t.Errorf("the last pass's series: got %v, %v", v, ok)
	}
	if v, _ := c.passed.Value(nil); v != float64(start.Unix()) {
		t.Errorf("a failed pass moved the pass time to %v", v)
	}
}
