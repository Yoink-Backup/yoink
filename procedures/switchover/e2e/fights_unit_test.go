package e2e_test

import (
	"slices"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// The target's own Argo CD may still be building it when the run starts, as a hosting's provisioning builds a new
// cluster: the run's provision phase waits for it. Its writes until then are the target's own convergence, not a fight
// of the run's. (main's pipeline once failed on crossplane.io's certificate Secrets and aggregated ClusterRoles, which
// Argo CD applied, crossplane.io or Kubernetes filled and Argo CD applied again, while the run's first step waited for
// the target's sync.)
func TestTheTargetsWritesBeforeItIsProvisionedAreNoFight(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	ended := func(s string) *time.Time { v := at(s); return &v }
	// the provision phase of main's failed run, from its journal
	j := &switchover.Journal{Started: at("2026-12-01T14:31:13.713Z"), Phases: []switchover.PhaseRecord{
		{Name: "provision", State: switchover.Succeeded, Steps: []switchover.StepRecord{
			{Name: "target-synced", Attempts: []switchover.Attempt{{Started: at("2026-12-01T14:31:13.713Z"), Ended: ended("2026-12-01T14:31:44.623Z")}}},
			{Name: "target-stores", Attempts: []switchover.Attempt{{Started: at("2026-12-01T14:31:44.623Z"), Ended: ended("2026-12-01T14:31:45.190Z")}}},
		}},
		{Name: "restore", State: switchover.Succeeded, Steps: []switchover.StepRecord{
			{Name: "carried", Attempts: []switchover.Attempt{{Started: at("2026-12-01T14:31:45.191Z"), Ended: ended("2026-12-01T14:31:46.185Z")}}},
		}},
	}}
	const argoCD, crossplane = "system:serviceaccount:argocd:argocd-application-controller", "system:serviceaccount:crossplane-system:crossplane"
	write := func(user, when string) auditEvent {
		var e auditEvent
		e.Verb, e.User.Username, e.StageTimestamp = "patch", user, at(when)
		e.ObjectRef.Resource, e.ObjectRef.Namespace, e.ObjectRef.Name = "secrets", "crossplane-system", "crossplane-root-ca"
		return e
	}
	converging := []auditEvent{write(argoCD, "2026-12-01T14:31:20Z"), write(crossplane, "2026-12-01T14:31:31Z"), write(argoCD, "2026-12-01T14:31:40Z")}
	if got := provisioned(j); !got.Equal(at("2026-12-01T14:31:45.190Z")) {
		t.Fatalf("the target is provisioned at %s", got)
	}
	if v := fights("target", writtenSince(converging, provisioned(j))); len(v) > 0 {
		t.Errorf("the target's convergence while the run waited for it: %v", v)
	}
	if v := fights("target", writtenSince(converging, j.Started)); len(v) != 1 {
		t.Errorf("the same writes after the run's start: %v", v)
	}
	fight := append(slices.Clone(converging), write(crossplane, "2026-12-01T14:31:50Z"), write(argoCD, "2026-12-01T14:31:55Z"),
		write(crossplane, "2026-12-01T14:32:00Z"))
	want := []string{"target: core/secrets crossplane-system/crossplane-root-ca written by " + crossplane + ", " + argoCD + ", " + crossplane}
	if got := fights("target", writtenSince(fight, provisioned(j))); !slices.Equal(got, want) {
		t.Errorf("a fight after the target is provisioned: %q", got)
	}
}
