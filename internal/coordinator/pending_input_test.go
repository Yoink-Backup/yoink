package coordinator

import (
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/failure"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A store that is not ready yet has not got the Secret its grant names: its provisioner writes it once the store is
// ready. The capture waits for it, within the step deadline, and starts once the Secret appears; it is no invalid
// declaration.
func TestACaptureWaitsForItsGrantedSecretToAppear(t *testing.T) {
	e := newEnv(t)
	if err := e.kube.CoreV1().Secrets("shop").Delete(t.Context(), "orders-backup-reader", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s := e.status()
	if s.Phase != PhaseRunning || len(s.Steps) == 0 || s.Steps[0].State != StepPrepared || !strings.Contains(s.Message, "orders-backup-reader") {
		t.Fatalf("the capture must wait for its granted Secret: %+v", s)
	}
	e.now = e.now.Add(30 * time.Minute)
	if _, err := e.kube.CoreV1().Secrets("shop").Create(t.Context(), &core.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-backup-reader"}, Data: map[string][]byte{"host": []byte("db"), "password": []byte("pw")},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s = e.status(); s.Phase != PhaseRunning || s.Steps[0].State != StepReleased || s.Message != "" {
		t.Fatalf("the capture must start once its granted Secret exists: %+v", s)
	}
}

// A granted key the Secret does not hold yet is waited for the same way.
func TestACaptureWaitsForItsGrantedKey(t *testing.T) {
	e := newEnv(t)
	secret, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), "orders-backup-reader", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	delete(secret.Data, "password")
	if _, err := e.kube.CoreV1().Secrets("shop").Update(t.Context(), secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if s := e.status(); s.Phase != PhaseRunning || s.Steps[0].State != StepPrepared || !strings.Contains(s.Message, "password") {
		t.Fatalf("the capture must wait for its granted key: %+v", s)
	}
}

// A granted Secret that does not appear within the step deadline fails the run as InputMissing, never as an invalid
// declaration.
func TestACaptureWhoseGrantedSecretNeverAppearsFailsAsInputMissing(t *testing.T) {
	e := newEnv(t)
	if err := e.kube.CoreV1().Secrets("shop").Delete(t.Context(), "orders-backup-reader", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	e.now = e.now.Add(time.Hour + time.Minute)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if s.Phase != PhaseFailed || s.Reason != string(failure.InputMissing) || s.Steps[0].Reason != string(failure.InputMissing) ||
		!strings.Contains(s.Message, "orders-backup-reader") {
		t.Fatalf("run %q step %q: %+v", s.Reason, s.Steps[0].Reason, s)
	}
}
