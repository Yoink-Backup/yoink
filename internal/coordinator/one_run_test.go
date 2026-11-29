package coordinator

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// secondBackup adds a person's Backup of the same DataSet, created after the env's own.
func secondBackup(t *testing.T, e *env) {
	t.Helper()
	first := e.get()
	first.SetCreationTimestamp(metav1.NewTime(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)))
	if _, err := e.platform.Resource(Backups).Namespace("shop").Update(t.Context(), first, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	second := object(g, "Backup", "shop", "orders-2", map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "request"})
	second.SetCreationTimestamp(metav1.NewTime(time.Date(2026, 11, 30, 0, 1, 0, 0, time.UTC)))
	if _, err := e.platform.Resource(Backups).Namespace("shop").Create(t.Context(), second, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func reconcileNamed(t *testing.T, e *env, name string) RunStatus {
	t.Helper()
	b, err := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.runner().Reconcile(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	b, _ = e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
	var s RunStatus
	if raw, ok := b.Object["status"].(map[string]any); ok {
		s.Phase, _ = raw["phase"].(string)
		s.Message, _ = raw["message"].(string)
	}
	return s
}

// One Backup of a DataSet runs at a time: a second one, such as a person's request beside a scheduled run, waits until
// the first has finished, and says which run it waits for. A delta procedure's points must follow each other, and two
// captures of one store at once only cost twice.
func TestASecondBackupOfADataSetWaitsForTheRunningOne(t *testing.T) {
	e := newEnv(t)
	secondBackup(t, e)
	if s := reconcileNamed(t, e, e.backup); s.Phase != PhaseRunning {
		t.Fatalf("the first Backup runs: %+v", s)
	}
	s := reconcileNamed(t, e, "orders-2")
	if s.Phase != "" || !strings.Contains(s.Message, "orders-1") {
		t.Fatalf("the second Backup waits and names the run it waits for: %+v", s)
	}
	jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{})
	for _, j := range jobs.Items {
		if strings.Contains(j.Name, "orders-2") {
			t.Fatalf("a waiting Backup starts nothing: %s", j.Name)
		}
	}
	// once the first has ended, the second starts
	first := e.get()
	_ = unstructured.SetNestedField(first.Object, PhaseSucceeded, "status", "phase")
	if _, err := e.platform.Resource(Backups).Namespace("shop").UpdateStatus(t.Context(), first, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if s := reconcileNamed(t, e, "orders-2"); s.Phase != PhaseRunning {
		t.Fatalf("the second Backup starts once the first ended: %+v", s)
	}
}

// Of two Backups that have not started yet, the older one goes first, so neither waits for the other.
func TestOfTwoUnstartedBackupsTheOlderGoesFirst(t *testing.T) {
	e := newEnv(t)
	secondBackup(t, e)
	if s := reconcileNamed(t, e, "orders-2"); s.Phase != "" || !strings.Contains(s.Message, "orders-1") {
		t.Fatalf("the younger waits for the older, unstarted one: %+v", s)
	}
	if s := reconcileNamed(t, e, e.backup); s.Phase != PhaseRunning {
		t.Fatalf("the older one runs: %+v", s)
	}
}
