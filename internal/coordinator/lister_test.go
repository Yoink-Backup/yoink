package coordinator

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const listNamespace = "yoink-external"

// listEnv is a Lister over a fake cluster: one policy of provider snapshots, its procedure and runtime, and the
// report a finished list Job's log holds.
type listEnv struct {
	t        *testing.T
	kube     *fake.Clientset
	platform *dynfake.FakeDynamicClient
	lister   *Lister
	reg      *metrics.Registry
	now      time.Time
	report   string
}

func snapshotPolicy() *unstructured.Unstructured {
	return object(g, "ExternalPointPolicy", "", "database-snapshots", map[string]any{
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "snapshots"}, "pollEvery": "15m",
		"credentials": map[string]any{"secretRef": map[string]any{"name": "provider-lister"}},
		"source":      map[string]any{"project": "project-1"},
		"subjects":    []any{map[string]any{"apiVersion": "stores.example.com/v1", "kind": "Database", "resourceIDFrom": "status.instanceId"}},
	})
}

func snapshotProcedure() *unstructured.Unstructured {
	return object(g, "ClusterBackupProcedure", "", "snapshots", map[string]any{
		"points": "External", "runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "provider-cli"},
		"subjectTypes": []any{map[string]any{"apiVersion": "stores.example.com/v1", "kind": "Database"}},
		"actions": map[string]any{"list": []any{
			map[string]any{"exec": []any{"cli", "snapshot", "list", "project=$(source.project)"}, "stdout": map[string]any{"file": "/work/snapshots.json"}},
			map[string]any{"exec": []any{"cli", "instance", "list"}, "env": map[string]any{"CLI_PROJECT": "$(source.project)"}, "stdout": map[string]any{"file": "/work/instances.json"}},
		}},
		"externalPoints": map[string]any{
			"points":   map[string]any{"from": "snapshots.json", "id": "id", "resource": "instance_id", "createdAt": "created_at", "expiresAt": "expires_at", "sizeBytes": "size", "location": "region"},
			"schedule": map[string]any{"from": "instances.json", "resource": "id", "everyHours": "backup_schedule.frequency", "retentionDays": "backup_schedule.retention", "disabled": "backup_schedule.disabled"},
		},
	})
}

func providerRuntime() *unstructured.Unstructured {
	return object(g, "ClusterBackupRuntime", "", "provider-cli", map[string]any{"image": map[string]any{
		"digest": "sha256:" + strings.Repeat("a", 64), "sources": []any{map[string]any{"registry": "registry.example.com/provider/cli"}}}})
}

// snapshotSet is the External DataSet enrollment registered for a store whose resource at the provider is id.
func snapshotSet(name, id string) *unstructured.Unstructured {
	ds := object(g, "DataSet", "shop", name, map[string]any{"points": "External",
		"subjectRef":   map[string]any{"apiVersion": "stores.example.com/v1", "kind": "Database", "name": strings.TrimSuffix(name, "-snapshots")},
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "snapshots"}})
	ds.SetLabels(map[string]string{LabelExternalPolicy: "database-snapshots"})
	if id != "" {
		ds.SetAnnotations(map[string]string{AnnotationExternalResource: id})
	}
	return ds
}

func newListEnv(t *testing.T, objects ...kruntime.Object) *listEnv {
	e := &listEnv{t: t, now: time.Date(2026, 12, 1, 12, 7, 0, 0, time.UTC), reg: &metrics.Registry{}, kube: fake.NewClientset()}
	e.platform = dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		BoundSets: "DataSetList", Policies: "ExternalPointPolicyList", ClusterProcedures: "ClusterBackupProcedureList", Runtimes: "ClusterBackupRuntimeList", Restores: "RestoreList",
	}, append([]kruntime.Object{snapshotPolicy(), snapshotProcedure(), providerRuntime()}, objects...)...)
	e.lister = &Lister{Kube: coordinatorAPI.Kube(e.kube), Platform: coordinatorAPI.Dynamic(e.platform), Namespace: listNamespace, Journal: testJournal,
		PlatformImage: "registry.example.com/yoink@sha256:" + strings.Repeat("b", 64), Deadline: 10 * time.Minute, Resources: DefaultStepResources,
		Now: func() time.Time { return e.now },
		Logs: func(context.Context, string, string, string) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(e.report)), nil
		}}
	e.lister.Register(e.reg)
	return e
}

func (e *listEnv) pass() {
	e.t.Helper()
	if err := e.lister.Pass(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *listEnv) jobs() []batch.Job {
	e.t.Helper()
	jobs, err := e.kube.BatchV1().Jobs(listNamespace).List(e.t.Context(), metav1.ListOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return jobs.Items
}

// finish ends the one unfinished list Job as the Job controller would, with a Pod whose containers ended with the
// exit codes (by container name; 0 unless named), and sets the report its log holds.
func (e *listEnv) finish(listing *externalpoints.Listing, exits map[string]int32) {
	e.t.Helper()
	for _, job := range e.jobs() {
		if done, _ := jobEnded(&job); done {
			continue
		}
		condition := batch.JobComplete
		pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: listNamespace, Name: job.Name + "-x", Labels: map[string]string{"job-name": job.Name}}}
		for _, c := range job.Spec.Template.Spec.InitContainers {
			pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, core.ContainerStatus{Name: c.Name,
				State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: exits[c.Name], Reason: "Error"}}})
			if exits[c.Name] != 0 {
				condition = batch.JobFailed
			}
		}
		if _, err := e.kube.CoreV1().Pods(listNamespace).Create(e.t.Context(), pod, metav1.CreateOptions{}); err != nil {
			e.t.Fatal(err)
		}
		at := metav1.NewTime(e.now)
		job.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue, LastTransitionTime: at, Reason: "BackoffLimitExceeded"}}
		if condition == batch.JobComplete {
			job.Status.CompletionTime = &at
		}
		if _, err := e.kube.BatchV1().Jobs(listNamespace).UpdateStatus(e.t.Context(), &job, metav1.UpdateOptions{}); err != nil {
			e.t.Fatal(err)
		}
		e.report = ""
		if listing != nil {
			var b bytes.Buffer
			if err := externalpoints.WriteReport(*listing, &b); err != nil {
				e.t.Fatal(err)
			}
			e.report = b.String()
		}
		return
	}
	e.t.Fatal("no unfinished list Job")
}

func (e *listEnv) externalOf(name string) externalStatus {
	e.t.Helper()
	ds, err := e.platform.Resource(BoundSets).Namespace("shop").Get(e.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return externalOf(ds)
}

func (e *listEnv) policyStatus() map[string]any {
	e.t.Helper()
	p, err := e.platform.Resource(Policies).Get(e.t.Context(), "database-snapshots", metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	st, _, _ := unstructured.NestedMap(p.Object, "status")
	return st
}

func (e *listEnv) series() string {
	var b bytes.Buffer
	e.reg.Write(&b)
	return b.String()
}

func listedPoint(id, resource string, created time.Time, size int64) externalpoints.Point {
	return externalpoints.Point{ID: id, Resource: resource, Created: created, Expires: created.Add(14 * 24 * time.Hour), SizeBytes: size, Location: "region-a", Ready: true}
}

// One Job per policy and poll lists every store's points together: its steps run the procedure's commands in the
// runtime's own image by digest, with the policy's credential and its source's parameters, and the container that
// reports the listing holds no credential.
func TestAPolicysListActionRunsAsOneJobPerPoll(t *testing.T) {
	e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"))
	e.lister.WorkloadPriorityClassName = "backup-work"
	e.pass()
	e.pass()
	jobs := e.jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d Jobs after two passes of one poll", len(jobs))
	}
	job := jobs[0]
	pod := job.Spec.Template.Spec
	if pod.PriorityClassName != "backup-work" {
		t.Fatalf("unexpected workload priority class %q", pod.PriorityClassName)
	}
	if job.Namespace != listNamespace || job.Labels[LabelExternalPolicy] != "database-snapshots" || pod.ServiceAccountName != ListServiceAccount ||
		*pod.AutomountServiceAccountToken || pod.RestartPolicy != core.RestartPolicyNever || *job.Spec.BackoffLimit != 0 {
		t.Fatalf("the Job: %+v", job.ObjectMeta)
	}
	if len(pod.InitContainers) != 3 || len(pod.Containers) != 1 {
		t.Fatalf("containers: %d init, %d", len(pod.InitContainers), len(pod.Containers))
	}
	for i, c := range pod.InitContainers[1:] {
		if c.Image != "registry.example.com/provider/cli@sha256:"+strings.Repeat("a", 64) || strings.Join(c.Command, " ") != "/tools/yoink" || strings.Join(c.Args, " ") != "list-step" ||
			len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef.Name != "provider-lister" || *c.SecurityContext.AllowPrivilegeEscalation || !*c.SecurityContext.ReadOnlyRootFilesystem {
			t.Fatalf("list step %d: %+v", i+1, c)
		}
	}
	if plan := pod.InitContainers[1].Env[0]; plan.Name != ListPlanEnv || plan.Value != `{"exec":["cli","snapshot","list","project=project-1"],"stdout":"/work/snapshots.json"}` {
		t.Fatalf("the first step's plan: %s", plan.Value)
	}
	if plan := pod.InitContainers[2].Env[0].Value; !strings.Contains(plan, `"env":{"CLI_PROJECT":"project-1"}`) {
		t.Fatalf("the second step's plan: %s", plan)
	}
	report := pod.Containers[0]
	if report.Image != e.lister.PlatformImage || strings.Join(report.Args, " ") != "list-report" || len(report.EnvFrom) != 0 || len(report.Env) != 1 ||
		!strings.Contains(report.Env[0].Value, `"resource":"instance_id"`) {
		t.Fatalf("the report container: %+v", report)
	}
	// while the Job runs, and until the next poll is due, no further Job starts
	e.now = e.now.Add(20 * time.Minute)
	e.pass()
	if n := len(e.jobs()); n != 1 {
		t.Fatalf("%d Jobs while the first runs", n)
	}
	e.finish(&externalpoints.Listing{}, nil)
	e.pass()
	if n := len(e.jobs()); n != 2 {
		t.Fatalf("%d Jobs once the next poll is due", n)
	}
}

// A finished Job goes after an hour, and its poll is still not due a second time: the policy's status remembers it.
func TestAPollWhoseJobIsGoneIsNotDueAgain(t *testing.T) {
	e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"))
	policy := snapshotPolicy()
	_ = unstructured.SetNestedField(policy.Object, "1d", "spec", "pollEvery")
	if _, err := e.platform.Resource(Policies).Update(t.Context(), policy, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	e.finish(&externalpoints.Listing{}, nil)
	e.pass()
	for _, job := range e.jobs() {
		if err := e.kube.BatchV1().Jobs(listNamespace).Delete(t.Context(), job.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	e.now = e.now.Add(2 * time.Hour)
	e.pass()
	if n := len(e.jobs()); n != 0 {
		t.Fatalf("%d Jobs for a poll that ran already", n)
	}
	e.now = e.now.Add(24 * time.Hour)
	e.pass()
	if n := len(e.jobs()); n != 1 {
		t.Fatalf("%d Jobs for the next day's poll", n)
	}
}

// A listing becomes each data set's status.external from the points of its resource: how many, the newest and the
// oldest, what the provider says they store, where they lie (the provider's region) and the schedule they are made
// on. The points of other resources are no data set's.
func TestAListingBecomesEachDataSetsStatus(t *testing.T) {
	e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"), snapshotSet("carts-snapshots", "db-2"), snapshotSet("new-snapshots", ""))
	e.pass()
	t0 := e.now.Add(-3 * time.Hour).Truncate(time.Second)
	listing := externalpoints.Listing{
		Points: []externalpoints.Point{listedPoint("s1", "db-1", t0, 1000), listedPoint("s2", "db-1", t0.Add(time.Hour), 2000), listedPoint("s3", "db-9", t0, 7),
			{ID: "s4", Resource: "db-1", Created: t0.Add(2 * time.Hour), Location: "region-a"}},
		Schedules: []externalpoints.Schedule{{Resource: "db-1", Every: time.Hour, Retention: 14 * 24 * time.Hour}, {Resource: "db-2", Every: 24 * time.Hour, Disabled: true}},
	}
	e.finish(&listing, nil)
	e.pass()
	got := e.externalOf("orders-snapshots")
	want := externalStatus{LastListed: stamp(e.now), Newest: stamp(t0.Add(time.Hour)), Oldest: stamp(t0), Points: 2, StoredBytes: 3000,
		Resource: &externalResource{ID: "db-1", Location: "region-a"}, Schedule: &externalSchedule{Every: "1h", Retention: "14d"}}
	if got.LastListed != want.LastListed || got.Newest != want.Newest || got.Oldest != want.Oldest || got.Points != 2 || got.StoredBytes != 3000 ||
		*got.Resource != *want.Resource || *got.Schedule != *want.Schedule || got.ListError != "" {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if got := e.externalOf("carts-snapshots"); got.Points != 0 || got.Newest != "" || got.Schedule == nil || !got.Schedule.Disabled || got.Schedule.Every != "1d" || got.Resource.ID != "db-2" {
		t.Fatalf("a data set without points: %+v", got)
	}
	if got := e.externalOf("new-snapshots"); !strings.Contains(got.ListError, "names no resource yet") || got.LastListed != "" {
		t.Fatalf("a data set whose store names no resource: %+v", got)
	}
	if st := e.policyStatus(); st["points"] != int64(4) || st["lastListed"] != stamp(e.now) || st["listError"] != nil {
		t.Fatalf("the policy's status: %v", st)
	}
	if out := e.series(); !strings.Contains(out, `yoink_external_list_up{source="database-snapshots"} 1`) {
		t.Fatalf("the series:\n%s", out)
	}
	// the Job's outcome is recorded once
	writes := len(e.platform.Actions())
	e.pass()
	// the pass lists the policies, the policy's DataSets for copies to watch and, for the series, the DataSets and the Restores
	if n := len(e.platform.Actions()) - writes; n > 4 {
		t.Fatalf("%d further requests for a recorded Job", n-4)
	}
}

// A listing that failed is no empty listing: the data sets keep what the last one showed and say why the newest
// failed, the policy says so too, and yoink_external_list_up turns 0 until a listing succeeds again.
func TestAFailedListingKeepsWhatTheLastOneShowed(t *testing.T) {
	e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"))
	e.pass()
	t0 := e.now.Add(-time.Hour).Truncate(time.Second)
	e.finish(&externalpoints.Listing{Points: []externalpoints.Point{listedPoint("s1", "db-1", t0, 1000)}}, nil)
	e.pass()
	listed := e.now
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(nil, map[string]int32{"list-2": 3})
	e.pass()
	got := e.externalOf("orders-snapshots")
	if !strings.Contains(got.ListError, "list step 2 failed with exit code 3") || got.Points != 1 || got.Newest != stamp(t0) || got.LastListed != stamp(listed) {
		t.Fatalf("%+v", got)
	}
	if st := e.policyStatus(); !strings.Contains(st["listError"].(string), "list step 2") || st["points"] != int64(1) {
		t.Fatalf("the policy's status: %v", st)
	}
	if out := e.series(); !strings.Contains(out, `yoink_external_list_up{source="database-snapshots"} 0`) {
		t.Fatalf("the series:\n%s", out)
	}
	// a report cut short is a failed listing too
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(nil, nil)
	e.report = `{"point":{"id":"s1","resource":"db-1","created":"2026-12-01T11:00:00Z","ready":true}}` + "\n"
	e.pass()
	if got := e.externalOf("orders-snapshots"); !strings.Contains(got.ListError, "without its last line") || got.Points != 1 {
		t.Fatalf("after a report cut short: %+v", got)
	}
}

// A point that leaves the listing before the time the provider said it expires, and stays out of the next listing
// too, was removed early; one that expired left as expected. The listing is kept in the journal and rewritten only
// when its points changed or a point missing from it waits for the next listing.
func TestAPointRemovedBeforeItsExpiryIsCounted(t *testing.T) {
	e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"))
	old := e.now.Add(-14*24*time.Hour + 10*time.Minute).Truncate(time.Second) // expires within the next poll
	fresh := e.now.Add(-time.Hour).Truncate(time.Second)
	e.pass()
	e.finish(&externalpoints.Listing{Points: []externalpoints.Point{listedPoint("s1", "db-1", old, 1), listedPoint("s2", "db-1", fresh, 1), listedPoint("s3", "db-1", fresh.Add(time.Minute), 1)}}, nil)
	e.pass()
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(&externalpoints.Listing{Points: []externalpoints.Point{listedPoint("s3", "db-1", fresh.Add(time.Minute), 1)}}, nil)
	e.pass()
	// one listing that lacks s2 shows nothing yet: a maker's paged listing can skip a point while another is deleted
	if got := e.externalOf("orders-snapshots"); got.RemovedEarly != 0 || got.LastRemovedEarly != "" || got.Points != 1 {
		t.Fatalf("after the first listing without s2: %+v", got)
	}
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(&externalpoints.Listing{Points: []externalpoints.Point{listedPoint("s3", "db-1", fresh.Add(time.Minute), 1)}}, nil)
	e.pass()
	noticed := e.externalOf("orders-snapshots").LastRemovedEarly
	if noticed != stamp(e.now) {
		t.Fatalf("removal noticed at %q, want %s", noticed, stamp(e.now))
	}
	if got := e.externalOf("orders-snapshots"); got.RemovedEarly != 1 || got.Points != 1 {
		t.Fatalf("%+v", got)
	}
	if out := e.series(); !strings.Contains(out, `yoink_external_points_removed_early_total{dataset="shop/orders-snapshots"} 1`) {
		t.Fatalf("the series:\n%s", out)
	}
	maps, err := e.kube.CoreV1().ConfigMaps(testJournal).List(t.Context(), metav1.ListOptions{LabelSelector: LabelExternalPolicy + "=database-snapshots"})
	if err != nil || len(maps.Items) != 1 || len(maps.Items[0].BinaryData[listingKey]) == 0 {
		t.Fatalf("the listing in the journal: %v, %v", maps.Items, err)
	}
	// the same points again: the count stays, and the listing is not rewritten
	version := maps.Items[0].ResourceVersion
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(&externalpoints.Listing{Points: []externalpoints.Point{listedPoint("s3", "db-1", fresh.Add(time.Minute), 1)}}, nil)
	updates := 0
	e.pass()
	for _, a := range e.kube.Actions() {
		if a.GetVerb() == "update" && a.GetResource().Resource == "configmaps" {
			updates++
		}
	}
	if got := e.externalOf("orders-snapshots"); got.RemovedEarly != 1 || got.LastRemovedEarly != noticed || updates != 2 {
		t.Fatalf("%+v, %d rewrites of the listing (version %s)", got, updates, version)
	}
}

// A point one listing skips and the next one holds again was never removed: the provider's listing comes in pages,
// and a point it deletes on an earlier page while the listing runs shifts a later one past the page it was on
// (2026-12-13: single hourly snapshots of four stores counted removed early, each still at the provider).
func TestAPointOneListingSkipsIsNotRemovedEarly(t *testing.T) {
	e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"))
	fresh := e.now.Add(-2 * time.Hour).Truncate(time.Second)
	all := []externalpoints.Point{listedPoint("s1", "db-1", fresh, 1), listedPoint("s2", "db-1", fresh.Add(time.Hour), 1), listedPoint("s3", "db-1", fresh.Add(2*time.Hour), 1)}
	e.pass()
	e.finish(&externalpoints.Listing{Points: all}, nil)
	e.pass()
	// s2 is skipped by one listing
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(&externalpoints.Listing{Points: []externalpoints.Point{all[0], all[2]}}, nil)
	e.pass()
	// the next listing holds it again
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(&externalpoints.Listing{Points: all}, nil)
	e.pass()
	// and one after that lacks nothing either
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(&externalpoints.Listing{Points: all}, nil)
	e.pass()
	if got := e.externalOf("orders-snapshots"); got.RemovedEarly != 0 || got.LastRemovedEarly != "" || got.Points != 3 {
		t.Fatalf("%+v", got)
	}
	if out := e.series(); !strings.Contains(out, `yoink_external_points_removed_early_total{dataset="shop/orders-snapshots"} 0`) {
		t.Fatalf("the series:\n%s", out)
	}
}

// A failed status write must leave the same removal count for both data sets once the Job is retried.
func TestEarlyRemovalSurvivesAPartiallyRecordedListing(t *testing.T) {
	second := snapshotSet("second", "db-1")
	if err := unstructured.SetNestedField(second.Object, int64(4), "status", "external", "removedEarly"); err != nil {
		t.Fatal(err)
	}
	e := newListEnv(t, snapshotSet("first", "db-1"), second)
	e.pass()
	e.finish(&externalpoints.Listing{Points: []externalpoints.Point{listedPoint("s1", "db-1", e.now, 1)}}, nil)
	e.pass()
	refuse := false
	e.platform.PrependReactor("patch", "datasets", func(a k8stesting.Action) (bool, kruntime.Object, error) {
		if refuse && a.(k8stesting.PatchAction).GetName() == "second" && a.GetSubresource() == "status" {
			refuse = false
			return true, nil, errors.New("temporary status failure")
		}
		return false, nil, nil
	})
	// the listing that first lacks s1, recorded twice after a failed write: the same listing again confirms nothing
	// it lacks, only a later listing does
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(&externalpoints.Listing{}, nil)
	refuse = true
	if err := e.lister.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "temporary status failure") {
		t.Fatalf("the pass of the first listing without s1: %v", err)
	}
	e.pass()
	for name, want := range map[string]int64{"first": 0, "second": 4} {
		if got := e.externalOf(name); got.Points != 0 || got.RemovedEarly != want {
			t.Errorf("%s after the same listing again: %+v", name, got)
		}
	}
	// the next listing confirms the removal; its write fails for one data set
	e.now = e.now.Add(15 * time.Minute)
	e.pass()
	e.finish(&externalpoints.Listing{}, nil)
	refuse = true
	if err := e.lister.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "temporary status failure") {
		t.Fatalf("the pass of the confirming listing: %v", err)
	}
	// A new process has no in-memory record of the first write.
	e.reg = &metrics.Registry{}
	e.lister.Register(e.reg)
	e.pass()
	for name, want := range map[string]int64{"first": 1, "second": 5} {
		if got := e.externalOf(name); got.Points != 0 || got.RemovedEarly != want {
			t.Errorf("%s after retry: %+v", name, got)
		}
		if count, ok := e.lister.removed.Value(map[string]string{"dataset": "shop/" + name}); !ok || count != float64(want) {
			t.Errorf("%s: wrong removal metric", name)
		}
	}
}

// A policy the platform cannot follow starts no Job and says why.
func TestAPolicyThatCannotBeFollowedStartsNoJob(t *testing.T) {
	for name, c := range map[string]struct {
		change func(policy, procedure, runtime *unstructured.Unstructured)
		want   string
	}{
		"a source parameter the policy lacks": {func(p, _, _ *unstructured.Unstructured) { unstructured.RemoveNestedField(p.Object, "spec", "source") }, `names no "project"`},
		"a procedure of Sealed points": {func(_, proc, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(proc.Object, "Sealed", "spec", "points")
		}, "External points"},
		"a runtime without a registry": {func(_, _, rt *unstructured.Unstructured) {
			unstructured.RemoveNestedField(rt.Object, "spec", "image", "sources")
		}, "registry"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"))
			policy, procedure, runtime := snapshotPolicy(), snapshotProcedure(), providerRuntime()
			c.change(policy, procedure, runtime)
			for gvr, obj := range map[schema.GroupVersionResource]*unstructured.Unstructured{Policies: policy, ClusterProcedures: procedure, Runtimes: runtime} {
				if _, err := e.platform.Resource(gvr).Update(t.Context(), obj, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			e.pass()
			if n := len(e.jobs()); n != 0 {
				t.Fatalf("%d Jobs", n)
			}
			if st := e.policyStatus(); st["listError"] == nil || !strings.Contains(st["listError"].(string), c.want) {
				t.Fatalf("the policy's status: %v", st)
			}
		})
	}
}

// Every pass serves, from what the DataSets record, which policy lists each data set (so an alert on a data set's age
// can stand back while its policy's listing fails), and whether the points' maker has its schedule switched off. A
// data set's count of points removed early starts at 0, so its first removal is an increase.
func TestTheListedDataSetsSayTheirPolicyAndASwitchedOffSchedule(t *testing.T) {
	e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"), snapshotSet("carts-snapshots", "db-2"))
	e.pass()
	t0 := e.now.Add(-time.Hour).Truncate(time.Second)
	e.finish(&externalpoints.Listing{
		Points:    []externalpoints.Point{listedPoint("s1", "db-1", t0, 1), listedPoint("s2", "db-2", t0, 1)},
		Schedules: []externalpoints.Schedule{{Resource: "db-1", Every: time.Hour}, {Resource: "db-2", Every: time.Hour, Disabled: true}},
	}, nil)
	e.pass()
	e.pass() // the pass after the listing serves what it recorded
	out := e.series()
	for _, want := range []string{
		`yoink_external_dataset_info{dataset="shop/orders-snapshots",location="region-a",source="database-snapshots"} 1`,
		`yoink_external_schedule_disabled{dataset="shop/orders-snapshots",location="region-a"} 0`,
		`yoink_external_schedule_disabled{dataset="shop/carts-snapshots",location="region-a"} 1`,
		`yoink_external_points_removed_early_total{dataset="shop/orders-snapshots"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %s:\n%s", want, out)
		}
	}
	// a data set that is gone loses its series
	if err := e.platform.Resource(BoundSets).Namespace("shop").Delete(t.Context(), "carts-snapshots", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if out := e.series(); strings.Contains(out, `yoink_external_schedule_disabled{dataset="shop/carts-snapshots"`) || strings.Contains(out, `yoink_external_dataset_info{dataset="shop/carts-snapshots"`) {
		t.Fatalf("a deleted data set keeps its series:\n%s", out)
	}
}

// The DataSet of a policy's resource, which no Kubernetes object stands for, takes its points from the listing like a
// store's: by the resource it names.
func TestAResourcesDataSetTakesItsPointsFromTheListing(t *testing.T) {
	ds := snapshotSet("ledger-db", "db-9")
	unstructured.RemoveNestedField(ds.Object, "spec", "subjectRef")
	e := newListEnv(t, ds)
	e.pass()
	t0 := e.now.Add(-3 * time.Hour).Truncate(time.Second)
	e.finish(&externalpoints.Listing{Points: []externalpoints.Point{listedPoint("s1", "db-9", t0, 1000), listedPoint("s2", "db-1", t0, 7)}}, nil)
	e.pass()
	if got := e.externalOf("ledger-db"); got.Points != 1 || got.Newest != stamp(t0) || got.Resource == nil || got.Resource.ID != "db-9" {
		t.Fatalf("%+v", got)
	}
}

// A listing's points of no resource are counted in the policy's status and series, never a failed listing.
func TestAListingsPointsOfNoResourceAreCounted(t *testing.T) {
	e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"))
	e.pass()
	e.finish(&externalpoints.Listing{Points: []externalpoints.Point{listedPoint("s1", "db-1", e.now.Add(-time.Hour), 10)}, Unattributed: 34}, nil)
	e.pass()
	if st := e.policyStatus(); st["unattributedPoints"] != int64(34) || st["points"] != int64(1) || st["listError"] != nil {
		t.Fatalf("the policy's status: %v", st)
	}
	if out := e.series(); !strings.Contains(out, `yoink_external_points_unattributed{source="database-snapshots"} 34`) || !strings.Contains(out, `yoink_external_list_up{source="database-snapshots"} 1`) {
		t.Fatalf("the series:\n%s", out)
	}
}

// A list step's runtime files reach its container as any External step's do.
func TestAListStepGetsItsRuntimesFiles(t *testing.T) {
	e := newListEnv(t, snapshotSet("orders-snapshots", "db-1"))
	if _, err := e.platform.Resource(Runtimes).Create(t.Context(), clientRuntime(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	proc, err := e.platform.Resource(ClusterProcedures).Get(t.Context(), "snapshots", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	list, _, _ := unstructured.NestedSlice(proc.Object, "spec", "actions", "list")
	list[1].(map[string]any)["runtimeRef"] = map[string]any{"kind": "ClusterBackupRuntime", "name": "client"}
	_ = unstructured.SetNestedSlice(proc.Object, list, "spec", "actions", "list")
	if _, err := e.platform.Resource(ClusterProcedures).Update(t.Context(), proc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	jobs := e.jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d Jobs", len(jobs))
	}
	assertRuntimeFiles(t, e.kube, &jobs[0], "list-2")
}
