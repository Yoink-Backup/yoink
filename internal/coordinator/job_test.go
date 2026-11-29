package coordinator

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/dispatch"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

var (
	stepDigest    = "sha256:" + strings.Repeat("a", 64)
	runtimeDigest = "sha256:" + strings.Repeat("b", 64)
)

func stepJob() StepJob {
	return StepJob{
		Namespace: "shop", Name: "orders-run-c1", ServiceAccount: "yoink-step",
		Owner:         metav1.OwnerReference{APIVersion: "backup.yoink-backup.org/v1alpha2", Kind: "Backup", Name: "orders-run", UID: "backup-uid"},
		PlatformImage: "registry.example/yoink@sha256:" + strings.Repeat("c", 64),
		PlanConfigMap: "orders-run-c1", Journal: "yoink-journal", Ticket: "orders-run-c1",
		RunVolumeClaim: "orders-run", Deadline: time.Hour,
		Steps:   []JobStep{{Container: "capture-1", RuntimeImage: "registry.example/pg@" + runtimeDigest, StepDigest: stepDigest, Attempt: "c1-1"}},
		Binding: &Binding{Name: "sourceReader", Secret: "orders-run-c1-grant", Keys: []string{"host", "password"}, Env: map[string]string{"PGHOST": "host", "PGPASSWORD": "password"}},
	}
}

func TestBuiltStepJobPassesTheDispatcherAndBindsOnlyItsGrant(t *testing.T) {
	job, err := stepJob().Build()
	if err != nil {
		t.Fatal(err)
	}
	job.UID, job.ResourceVersion = "job-uid", "1"
	grant := GrantSecret("shop", map[string][]byte{"host": []byte("db"), "password": []byte("pw")}, GrantIdentity{
		Name: "orders-run-c1-grant", JobName: job.Name, JobUID: job.UID, StepDigest: stepJob().Digest(), SourceUID: "subject-uid", GrantRef: "database-backup-reader", ConfigRef: "libpq-environment",
	})
	grant.UID, grant.ResourceVersion = "grant-uid", "7"
	client := fake.NewClientset(job, grant)
	a := dispatch.Approval{
		Version: 1, Cluster: "east", SubjectUID: "subject-uid", Job: *job, Journal: "yoink-journal", Ticket: "orders-run-c1",
		Steps: []dispatch.ApprovedStep{{Container: "capture-1", StepDigest: stepDigest}}, StepDigest: stepJob().Digest(),
		ExpiresAt: time.Now().Add(time.Minute), GrantSecret: &dispatch.PinnedObject{Name: grant.Name, UID: grant.UID, ResourceVersion: grant.ResourceVersion},
	}
	step := procedure.Step{
		Version: 2, Phase: "capture", RuntimeDigest: runtimeDigest, DataSetNamespace: "shop", DataSetName: "orders", DataSetUID: "ds-uid", DataSetGeneration: 3,
		Grant: procedure.Grant{From: "subjectRef", GrantRef: "database-backup-reader", ConfigRef: "libpq-environment"},
	}
	if err := a.Validate([]procedure.Step{step}); err != nil {
		t.Fatalf("dispatcher refuses the built Job: %v", err)
	}
	resolve := func(context.Context, string, string) (enrollment.RestoreSource, error) {
		return enrollment.RestoreSource{Cluster: "east", SubjectUID: "subject-uid", DataSetUID: "ds-uid", DataSetGeneration: 3}, nil
	}
	if err := a.Release(t.Context(), client, "sha256:"+strings.Repeat("d", 64), []procedure.Step{step}, resolve, time.Now); err != nil {
		t.Fatalf("dispatcher does not release the built Job: %v", err)
	}
	released, err := client.BatchV1().Jobs("shop").Get(t.Context(), job.Name, metav1.GetOptions{})
	if err != nil || *released.Spec.Suspend {
		t.Fatalf("Job still suspended: %v", err)
	}
}

func TestStepJobRefusesUnpinnedImagesAndForeignFormats(t *testing.T) {
	s := stepJob()
	s.Steps[0].RuntimeImage = "registry.example/pg:17"
	if _, err := s.Build(); err == nil {
		t.Fatal("built a step with a mutable image tag")
	}
	s = stepJob()
	s.Binding.Env["PGUSER"] = "username"
	if _, err := s.Build(); err == nil {
		t.Fatal("built a step whose format reads an ungranted key")
	}
	s = stepJob()
	s.Steps[0].Attempt = "../other"
	if _, err := s.Build(); err == nil {
		t.Fatal("built a step whose attempt escapes its directory")
	}
}

func TestTheInstallContainerHoldsTheProgramInItsPageCache(t *testing.T) {
	job, err := stepJob().Build()
	if err != nil {
		t.Fatal(err)
	}
	install := job.Spec.Template.Spec.InitContainers[1]
	self, err := os.Stat(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	// the test binary links most of the program; the copy must fit twice over
	if limit := install.Resources.Limits.Memory().Value(); install.Name != "install" || limit < 2*self.Size() {
		t.Fatalf("install's memory limit %d is too small for a program of %d bytes", limit, self.Size())
	}
}

// A step's writable directories are empty directories of its own container alone.
func TestAStepJobMountsItsWritableDirectories(t *testing.T) {
	s := stepJob()
	s.Steps[0].WritablePaths = []string{"/srv/gitlab/config", "/home/git"}
	job, err := s.Build()
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	mounted := map[string]string{}
	for _, m := range spec.InitContainers[2].VolumeMounts {
		mounted[m.MountPath] = m.Name
	}
	for _, p := range s.Steps[0].WritablePaths {
		name, ok := mounted[p]
		if !ok {
			t.Fatalf("%s is not mounted", p)
		}
		for _, v := range spec.Volumes {
			if v.Name == name && v.EmptyDir == nil {
				t.Fatalf("%s is no empty directory", p)
			}
		}
	}
	for _, c := range append(spec.InitContainers[:2:2], spec.Containers...) {
		for _, m := range c.VolumeMounts {
			if m.MountPath == "/home/git" {
				t.Fatal("a platform container mounts the step's directory")
			}
		}
	}
}

// TestJobPodsNameTheirAccountInAPodLabel: every Pod the coordinator starts carries its reserved account as
// app.kubernetes.io/name, which portable network policies (AdminNetworkPolicy, NetworkPolicy) select it by, since they
// cannot select by ServiceAccount; the admission policy yoink-coordinator-identities reserves the label to the account.
func TestJobPodsNameTheirAccountInAPodLabel(t *testing.T) {
	for _, account := range []string{StepServiceAccount, PrepareAccount} {
		spec := stepJob()
		spec.ServiceAccount = account
		spec.Labels = map[string]string{"app.kubernetes.io/name": "spoofed", "yoink-backup.org/run": "backup-uid"}
		job, err := spec.Build()
		if err != nil {
			t.Fatal(err)
		}
		if got := job.Spec.Template.Labels["app.kubernetes.io/name"]; got != account {
			t.Fatalf("%s: pod label app.kubernetes.io/name = %q", account, got)
		}
		if job.Spec.Template.Labels["yoink-backup.org/run"] != "backup-uid" {
			t.Fatalf("%s: the run label is lost: %v", account, job.Spec.Template.Labels)
		}
	}
	platform := platformJob{
		Namespace: "shop", Name: "orders-run-seal", Labels: map[string]string{"yoink-backup.org/run": "backup-uid"},
		Owner: metav1.OwnerReference{UID: "backup-uid"}, Image: "registry.example/yoink@sha256:" + strings.Repeat("c", 64),
		Account: SealAccount, Process: "seal", Deadline: time.Hour,
	}
	job, err := platform.build()
	if err != nil {
		t.Fatal(err)
	}
	if got := job.Spec.Template.Labels["app.kubernetes.io/name"]; got != SealAccount {
		t.Fatalf("seal pod label app.kubernetes.io/name = %q", got)
	}
}
