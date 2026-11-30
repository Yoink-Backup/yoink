package coordinator

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/dispatch"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	core "k8s.io/api/core/v1"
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
		Steps:   []JobStep{{Container: "capture-1", RuntimeImage: "registry.example/pg@" + runtimeDigest, StepDigest: stepDigest, Attempt: "c1-1", Bound: true}},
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
		Grant: procedure.Grant{From: "subjectRef", GrantRef: "database-backup-reader", ConfigRef: "libpq-environment"}, Binding: "sourceReader",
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

// A seeded writable directory starts as a copy of what the step's own image holds there: an init container of the
// step's image copies that directory into the empty directory before the step's container mounts it in its place, and
// the dispatcher admits exactly that.
func TestAStepJobSeedsAWritableDirectoryFromTheStepsOwnImage(t *testing.T) {
	s := stepJob()
	s.Binding, s.Steps[0].Bound = nil, false
	s.Steps[0].WritablePaths = []string{"/home/git", "/srv/gitlab/config"}
	s.Steps[0].SeedFromImage = []string{"/srv/gitlab/config"}
	job, err := s.Build()
	if err != nil {
		t.Fatal(err)
	}
	inits := job.Spec.Template.Spec.InitContainers
	if len(inits) != 4 {
		t.Fatalf("init containers %d, want claim, install, seed and step", len(inits))
	}
	seed, step := inits[2], inits[3]
	if seed.Image != step.Image || strings.Join(append(seed.Command, seed.Args...), " ") != "/tools/yoink seed-path /srv/gitlab/config "+SeedDir {
		t.Fatalf("seed container %s %v %v", seed.Image, seed.Command, seed.Args)
	}
	volume := func(c core.Container, path string) string {
		for _, m := range c.VolumeMounts {
			if m.MountPath == path {
				return m.Name
			}
		}
		return ""
	}
	if v := volume(seed, SeedDir); v == "" || v != volume(step, "/srv/gitlab/config") {
		t.Fatal("the seed fills another directory than the one the step mounts")
	}
	if len(seed.Env) != 0 || len(seed.VolumeMounts) != 2 || volume(seed, "/tools") == "" {
		t.Fatalf("the seed container mounts or reads more than the program and its directory: %v", seed.VolumeMounts)
	}
	if volume(seed, "/home/git") != "" || volume(seed, "/srv/gitlab/config") != "" {
		t.Fatal("the seed container hides the directory it copies")
	}
	job.UID, job.ResourceVersion = "job-uid", "1"
	a := dispatch.Approval{
		Version: 1, Cluster: "east", SubjectUID: "subject-uid", Job: *job, Journal: "yoink-journal", Ticket: "orders-run-c1",
		Steps: []dispatch.ApprovedStep{{Container: "capture-1", StepDigest: stepDigest}}, StepDigest: s.Digest(),
		ExpiresAt: time.Now().Add(time.Minute),
	}
	frozen := procedure.Step{Version: 2, Phase: "capture", RuntimeDigest: runtimeDigest, WritablePaths: s.Steps[0].WritablePaths, SeedFromImage: s.Steps[0].SeedFromImage}
	if err := a.Validate([]procedure.Step{frozen}); err != nil {
		t.Fatalf("dispatcher refuses the seeded Job: %v", err)
	}
	unseeded := frozen
	unseeded.SeedFromImage = nil
	if err := a.Validate([]procedure.Step{unseeded}); err == nil {
		t.Fatal("dispatcher admits a seed the frozen step does not declare")
	}
	other := a
	other.Job = *job.DeepCopy()
	other.Job.Spec.Template.Spec.InitContainers[2].Args = []string{"seed-path", "/etc", SeedDir}
	if err := other.Validate([]procedure.Step{frozen}); err == nil {
		t.Fatal("dispatcher admits a seed of another directory")
	}
}

// A step whose runtime names its user runs as that user, its seed too, in the step group that owns the run volume; the
// platform's containers and other steps stay the step user. The dispatcher admits exactly that.
func TestAStepRunsAsTheUserItsRuntimeNames(t *testing.T) {
	s := stepJob()
	s.Binding, s.Steps[0].Bound = nil, false
	s.Steps[0].WritablePaths = []string{"/usr/share/engine/config"}
	s.Steps[0].SeedFromImage = []string{"/usr/share/engine/config"}
	s.Steps[0].User = 1000
	job, err := s.Build()
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	user := func(c core.Container) int64 {
		if c.SecurityContext == nil || c.SecurityContext.RunAsUser == nil {
			return *spec.SecurityContext.RunAsUser
		}
		return *c.SecurityContext.RunAsUser
	}
	seed, step := spec.InitContainers[2], spec.InitContainers[3]
	if user(seed) != 1000 || user(step) != 1000 || user(spec.InitContainers[0]) != StepUser || user(spec.Containers[0]) != StepUser {
		t.Fatalf("users: seed %d step %d claim %d done %d", user(seed), user(step), user(spec.InitContainers[0]), user(spec.Containers[0]))
	}
	if *spec.SecurityContext.RunAsGroup != StepUser || *step.SecurityContext.RunAsNonRoot != true || *step.SecurityContext.ReadOnlyRootFilesystem != true {
		t.Fatal("the step leaves the step group or the restricted context")
	}
	job.UID, job.ResourceVersion = "job-uid", "1"
	a := dispatch.Approval{
		Version: 1, Cluster: "east", SubjectUID: "subject-uid", Job: *job, Journal: "yoink-journal", Ticket: "orders-run-c1",
		Steps: []dispatch.ApprovedStep{{Container: "capture-1", StepDigest: stepDigest}}, StepDigest: s.Digest(),
		ExpiresAt: time.Now().Add(time.Minute),
	}
	frozen := procedure.Step{Version: 2, Phase: "capture", RuntimeDigest: runtimeDigest, WritablePaths: s.Steps[0].WritablePaths, SeedFromImage: s.Steps[0].SeedFromImage, User: 1000}
	if err := a.Validate([]procedure.Step{frozen}); err != nil {
		t.Fatalf("dispatcher refuses the step as its runtime's user: %v", err)
	}
	platform := frozen
	platform.User = 0
	if err := a.Validate([]procedure.Step{platform}); err == nil {
		t.Fatal("dispatcher admits a user the frozen step does not name")
	}
	other := a
	other.Job = *job.DeepCopy()
	root := int64(0)
	other.Job.Spec.Template.Spec.InitContainers[2].SecurityContext.RunAsUser = &root
	if err := other.Validate([]procedure.Step{frozen}); err == nil {
		t.Fatal("dispatcher admits a seed as another user")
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

// In a Pod of several steps each step's seeds run right before the step itself: after the steps before it, so each
// copies its own image's directory into that step's own empty directory, and the dispatcher admits exactly that order.
func TestAGroupSeedsEachStepRightBeforeIt(t *testing.T) {
	s := stepJob()
	s.Binding, s.Steps[0].Bound = nil, false
	other := "sha256:" + strings.Repeat("d", 64)
	second := "sha256:" + strings.Repeat("e", 64)
	s.Steps[0].WritablePaths, s.Steps[0].SeedFromImage = []string{"/etc/app"}, []string{"/etc/app"}
	s.Steps = append(s.Steps, JobStep{
		Container: "capture-2", RuntimeImage: "registry.example/tool@" + other, StepDigest: second, Attempt: "c2-1",
		WritablePaths: []string{"/var/cache/tool", "/srv/tool"}, SeedFromImage: []string{"/srv/tool"},
	})
	job, err := s.Build()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range job.Spec.Template.Spec.InitContainers {
		names = append(names, c.Name)
	}
	want := []string{"claim", "install", dispatch.SeedContainer("capture-1", 0), "capture-1", dispatch.SeedContainer("capture-2", 1), "capture-2"}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Fatalf("init containers %v, want %v", names, want)
	}
	if seed := job.Spec.Template.Spec.InitContainers[4]; seed.Image != "registry.example/tool@"+other || seed.Args[1] != "/srv/tool" {
		t.Fatalf("the second step's seed runs %s for %v", seed.Image, seed.Args)
	}
	job.UID = "job-uid"
	a := dispatch.Approval{
		Version: 1, Cluster: "east", SubjectUID: "subject-uid", Job: *job, Journal: "yoink-journal", Ticket: "orders-run-c1",
		Steps:      []dispatch.ApprovedStep{{Container: "capture-1", StepDigest: stepDigest}, {Container: "capture-2", StepDigest: second}},
		StepDigest: s.Digest(), ExpiresAt: time.Now().Add(time.Minute),
	}
	frozen := []procedure.Step{
		{Version: 2, Phase: "capture", Index: 1, RuntimeDigest: runtimeDigest, WritablePaths: s.Steps[0].WritablePaths, SeedFromImage: s.Steps[0].SeedFromImage},
		{Version: 2, Phase: "capture", Index: 2, RuntimeDigest: other, WritablePaths: s.Steps[1].WritablePaths, SeedFromImage: s.Steps[1].SeedFromImage},
	}
	if err := a.Validate(frozen); err != nil {
		t.Fatalf("dispatcher refuses the group's seeds: %v", err)
	}
	swapped := a
	swapped.Job = *job.DeepCopy()
	inits := swapped.Job.Spec.Template.Spec.InitContainers
	inits[3], inits[4] = inits[4], inits[3]
	if err := swapped.Validate(frozen); err == nil {
		t.Fatal("dispatcher admits a step's seed after the step it seeds")
	}
}

// A step that binds nothing runs beside the steps that bind in one Pod, but mounts none of the binding's credentials
// and takes none of its variables; the dispatcher refuses its container any credential.
func TestAStepWithoutABindingReceivesNoCredentialInItsGroup(t *testing.T) {
	s := stepJob()
	other := "sha256:" + strings.Repeat("e", 64)
	s.Steps = append(s.Steps, JobStep{Container: "capture-2", RuntimeImage: "registry.example/pg@" + runtimeDigest, StepDigest: other, Attempt: "c2-1"})
	job, err := s.Build()
	if err != nil {
		t.Fatal(err)
	}
	inits := job.Spec.Template.Spec.InitContainers
	bound, unbound := inits[2], inits[3]
	if len(bound.Env) == 0 || !slices.ContainsFunc(bound.VolumeMounts, func(m core.VolumeMount) bool { return m.Name == "binding" }) {
		t.Fatalf("the binding step lacks its binding: %+v", bound)
	}
	if len(unbound.Env) != 0 || slices.ContainsFunc(unbound.VolumeMounts, func(m core.VolumeMount) bool { return strings.HasPrefix(m.Name, "binding") }) {
		t.Fatalf("the step without a binding receives it: %+v", unbound)
	}
	job.UID, job.ResourceVersion = "job-uid", "1"
	grant := procedure.Grant{From: "subjectRef", GrantRef: "database-backup-reader", ConfigRef: "libpq-environment"}
	frozen := []procedure.Step{
		{Version: 2, Phase: "capture", Index: 1, RuntimeDigest: runtimeDigest, DataSetNamespace: "shop", DataSetName: "orders", Grant: grant, Binding: "sourceReader"},
		{Version: 2, Phase: "capture", Index: 2, RuntimeDigest: runtimeDigest, DataSetNamespace: "shop", DataSetName: "orders"},
	}
	a := dispatch.Approval{
		Version: 1, Cluster: "east", SubjectUID: "subject-uid", Job: *job, Journal: "yoink-journal", Ticket: "orders-run-c1",
		Steps:      []dispatch.ApprovedStep{{Container: "capture-1", StepDigest: stepDigest}, {Container: "capture-2", StepDigest: other}},
		StepDigest: s.Digest(), ExpiresAt: time.Now().Add(time.Minute),
		GrantSecret: &dispatch.PinnedObject{Name: "orders-run-c1-grant", UID: "grant-uid", ResourceVersion: "7"},
	}
	if err := a.Validate(frozen); err != nil {
		t.Fatalf("dispatcher refuses the group: %v", err)
	}
	leaked := a
	leaked.Job = *job.DeepCopy()
	leaked.Job.Spec.Template.Spec.InitContainers[3].Env = leaked.Job.Spec.Template.Spec.InitContainers[2].Env
	if err := leaked.Validate(frozen); err == nil {
		t.Fatal("dispatcher admits a binding's variables in a step that binds nothing")
	}
	mounted := a
	mounted.Job = *job.DeepCopy()
	c := &mounted.Job.Spec.Template.Spec.InitContainers[3]
	c.VolumeMounts = append(c.VolumeMounts, core.VolumeMount{Name: "binding", MountPath: "/bindings/sourceReader", ReadOnly: true})
	if err := mounted.Validate(frozen); err == nil {
		t.Fatal("dispatcher admits a binding's Secret in a step that binds nothing")
	}
	twoGrants := slices.Clone(frozen)
	twoGrants[1].Binding, twoGrants[1].Grant = "admin", procedure.Grant{From: "subjectRef", GrantRef: "admin", ConfigRef: "libpq-environment"}
	if err := a.Validate(twoGrants); err == nil {
		t.Fatal("dispatcher admits two bindings in one Pod")
	}
}

// A step whose runtime names a capability (an image whose program carries it as a file capability) runs with it added
// to the restricted context, its seed too; the platform's containers and other steps add none. The dispatcher admits
// exactly that.
func TestAStepAddsTheCapabilitiesItsRuntimeNames(t *testing.T) {
	s := stepJob()
	s.Binding, s.Steps[0].Bound = nil, false
	s.Steps[0].WritablePaths = []string{"/usr/share/engine/config"}
	s.Steps[0].SeedFromImage = []string{"/usr/share/engine/config"}
	s.Steps[0].Capabilities = []string{"NET_BIND_SERVICE"}
	job, err := s.Build()
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	added := func(c core.Container) []core.Capability { return c.SecurityContext.Capabilities.Add }
	seed, step := spec.InitContainers[2], spec.InitContainers[3]
	if !slices.Equal(added(seed), []core.Capability{"NET_BIND_SERVICE"}) || !slices.Equal(added(step), []core.Capability{"NET_BIND_SERVICE"}) ||
		len(added(spec.InitContainers[0])) != 0 || len(added(spec.Containers[0])) != 0 {
		t.Fatalf("capabilities: seed %v step %v claim %v done %v", added(seed), added(step), added(spec.InitContainers[0]), added(spec.Containers[0]))
	}
	if !slices.Equal(step.SecurityContext.Capabilities.Drop, []core.Capability{"ALL"}) || *step.SecurityContext.AllowPrivilegeEscalation {
		t.Fatal("the step leaves the restricted context")
	}
	job.UID, job.ResourceVersion = "job-uid", "1"
	a := dispatch.Approval{
		Version: 1, Cluster: "east", SubjectUID: "subject-uid", Job: *job, Journal: "yoink-journal", Ticket: "orders-run-c1",
		Steps: []dispatch.ApprovedStep{{Container: "capture-1", StepDigest: stepDigest}}, StepDigest: s.Digest(),
		ExpiresAt: time.Now().Add(time.Minute),
	}
	frozen := procedure.Step{Version: 2, Phase: "capture", RuntimeDigest: runtimeDigest, WritablePaths: s.Steps[0].WritablePaths, SeedFromImage: s.Steps[0].SeedFromImage,
		Capabilities: []string{"NET_BIND_SERVICE"}}
	if err := a.Validate([]procedure.Step{frozen}); err != nil {
		t.Fatalf("dispatcher refuses the step with its runtime's capability: %v", err)
	}
	none := frozen
	none.Capabilities = nil
	if err := a.Validate([]procedure.Step{none}); err == nil {
		t.Fatal("dispatcher admits a capability the frozen step does not name")
	}
	other := a
	other.Job = *job.DeepCopy()
	other.Job.Spec.Template.Spec.InitContainers[2].SecurityContext.Capabilities.Add = []core.Capability{"SYS_ADMIN"}
	if err := other.Validate([]procedure.Step{frozen}); err == nil {
		t.Fatal("dispatcher admits a seed with another capability")
	}
}
