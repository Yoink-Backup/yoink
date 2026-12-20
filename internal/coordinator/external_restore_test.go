package coordinator

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kt "k8s.io/client-go/testing"
)

// restorableProcedure is the snapshots procedure with restore, verify and release actions: the fake provider's.
func restorableProcedure(change func(spec map[string]any)) *unstructured.Unstructured {
	p := snapshotProcedure()
	spec := p.Object["spec"].(map[string]any)
	actions := spec["actions"].(map[string]any)
	actions["restore"] = []any{
		map[string]any{"exec": []any{"cli", "snapshot", "restore", "$(point.id)", "name=$(copy.name)", "size=$(point.outputs.size)", "region=$(point.location)"}, "stdout": map[string]any{"file": "/work/copy.json"}},
		map[string]any{"exec": []any{"cli", "endpoint", "private", "$(copy.id)", "network=$(source.network)"}},
		map[string]any{"exec": []any{"cli", "instance", "get", "$(copy.id)"}, "stdout": map[string]any{"file": "/work/ready.json"}},
	}
	actions["verify"] = []any{map[string]any{"bind": "store", "runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "provider-cli"},
		"exec": []any{"dump", "--file", "/dev/null"}, "env": map[string]any{"HOST": "$(copy.outputs.host)"}}}
	actions["release"] = []any{map[string]any{"exec": []any{"cli", "instance", "delete", "$(copy.id)", "region=$(point.location)"}}}
	actions["inspect"] = []any{map[string]any{"exec": []any{"cli", "instance", "get", "$(copy.id)", "region=$(point.location)"}, "stdout": map[string]any{"file": "/work/inspected.json"}}}
	ep := spec["externalPoints"].(map[string]any)
	ep["points"].(map[string]any)["outputs"] = map[string]any{"size": "node_type"}
	ep["copy"] = map[string]any{"from": "copy.json", "id": "id", "name": "name",
		"state":   map[string]any{"from": "ready.json", "outputs": map[string]any{"host": "endpoints.0.ip"}, "public": map[string]any{"items": "endpoints", "path": "public"}},
		"inspect": map[string]any{"from": "inspected.json", "id": "id", "name": "name"}}
	ep["verifyBinding"] = map[string]any{"grantRef": "database-reader", "configRef": "database-env"}
	if change != nil {
		change(spec)
	}
	return p
}

// storeSubject answers for the DataSet's store, the binding's source.
type storeSubject struct{ Registrations }

func (storeSubject) BindingSource(_ context.Context, namespace, apiVersion, kind, name string, uid types.UID) (*unstructured.Unstructured, error) {
	if namespace != "shop" || kind != "Database" || name != "orders" || uid != "uid-orders" {
		return nil, fmt.Errorf("unexpected binding source %s/%s %s", namespace, name, uid)
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"namespace": namespace, "name": name, "uid": string(uid)}, "status": map[string]any{"secretName": "orders-credentials"}}}, nil
}

// copyRestoreEnv is a Runner over the lister's fake cluster with one External DataSet, its restorable procedure, a fresh
// restore credential and one Restore of the point snap-2.
type copyRestoreEnv struct {
	*listEnv
	runner  *Runner
	reports map[string]string
}

const restoreUID = "0a1b2c3d-4e5f-6789-aaaa-bbbbbbbbbbbb"

var restoreCopy = externalpoints.CopyName(restoreUID)

func newCopyRestoreEnv(t *testing.T, mode string, change func(spec map[string]any)) *copyRestoreEnv {
	t.Helper()
	policy := snapshotPolicy()
	_ = unstructured.SetNestedField(policy.Object, "provider-restorer", "spec", "credentials", "restoreSecretRef", "name")
	_ = unstructured.SetNestedField(policy.Object, "network-1", "spec", "source", "network")
	restore := object(g, "Restore", "shop", "orders-snapshots-test", map[string]any{"mode": mode, "dataSetRef": map[string]any{"name": "orders-snapshots"},
		"recoveryPointRef": map[string]any{"id": "snap-2"}, "authorization": map[string]any{"subjectUID": "uid-orders"}})
	restore.SetUID(restoreUID)
	grant := object(g, "ClusterBackupGrant", "", "database-reader", map[string]any{"subjects": []any{map[string]any{"apiVersion": "stores.example.com/v1", "kind": "Database",
		"secret": map[string]any{"nameFrom": "status.secretName"}, "keys": []any{"password", "user"}}}})
	format := object(g, "ClusterBindingFormat", "", "database-env", map[string]any{"env": map[string]any{"DB_PASSWORD": "password", "DB_USER": "user"}})
	e := newListEnv(t)
	e.platform = dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		BoundSets: "DataSetList", Policies: "ExternalPointPolicyList", ClusterProcedures: "ClusterBackupProcedureList", Runtimes: "ClusterBackupRuntimeList",
		Restores: "RestoreList", Grants: "ClusterBackupGrantList", Formats: "ClusterBindingFormatList", Backups: "BackupList",
	}, policy, restorableProcedure(change), providerRuntime(), snapshotSet("orders-snapshots", "instance-1"), restore, grant, format)
	e.lister.Platform = coordinatorAPI.Dynamic(e.platform)
	for _, s := range []*core.Secret{
		{ObjectMeta: metav1.ObjectMeta{Namespace: listNamespace, Name: "provider-restorer", CreationTimestamp: metav1.NewTime(e.now.Add(-30 * time.Minute))}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "orders-credentials"}, Data: map[string][]byte{"password": []byte("secret"), "user": []byte("orders"), "admin": []byte("never")}},
	} {
		if _, err := e.kube.CoreV1().Secrets(s.Namespace).Create(t.Context(), s, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	r := &copyRestoreEnv{listEnv: e, reports: map[string]string{}}
	e.lister.Logs = func(_ context.Context, _, pod, _ string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(r.reports[strings.TrimSuffix(pod, "-x")])), nil
	}
	r.runner = &Runner{Cluster: "east", Kube: e.lister.Kube, Platform: e.lister.Platform, Journal: testJournal, Now: func() time.Time { return e.now },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), External: e.lister, Registrations: storeSubject{}}
	return r
}

func (e *copyRestoreEnv) restore() *unstructured.Unstructured {
	e.t.Helper()
	obj, err := e.platform.Resource(Restores).Namespace("shop").Get(e.t.Context(), "orders-snapshots-test", metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return obj
}

// move makes passes over the Restore until one changes nothing, as the coordinator's loop does.
func (e *copyRestoreEnv) move() restoreStatus {
	e.t.Helper()
	for range 8 {
		obj := e.restore()
		version := obj.GetResourceVersion()
		if err := e.runner.ReconcileRestore(e.t.Context(), obj); err != nil {
			e.t.Fatal(err)
		}
		if obj.GetResourceVersion() == version {
			break
		}
	}
	var status restoreStatus
	if err := api.Decode(e.restore().Object, &status, "status"); err != nil {
		e.t.Fatal(err)
	}
	return status
}

func (e *copyRestoreEnv) job(action string) *batch.Job {
	e.t.Helper()
	job, err := e.kube.BatchV1().Jobs(listNamespace).Get(e.t.Context(), shortName(restoreUID, "x-"+action), metav1.GetOptions{})
	if err != nil {
		e.t.Fatalf("the %s Job: %v (Jobs: %v)", action, err, e.jobNames())
	}
	return job
}

func (e *copyRestoreEnv) jobNames() []string {
	var names []string
	for _, j := range e.jobs() {
		names = append(names, j.Name)
	}
	slices.Sort(names)
	return names
}

// end ends an action's Job as the Job controller would, with the report its last container printed.
func (e *copyRestoreEnv) end(action string, ok bool, report string) {
	e.t.Helper()
	job := e.job(action)
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: listNamespace, Name: job.Name + "-x", Labels: map[string]string{"job-name": job.Name}}}
	if _, err := e.kube.CoreV1().Pods(listNamespace).Create(e.t.Context(), pod, metav1.CreateOptions{}); err != nil {
		e.t.Fatal(err)
	}
	condition := batch.JobComplete
	if !ok {
		condition = batch.JobFailed
	}
	job.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue, LastTransitionTime: metav1.NewTime(e.now)}}
	if _, err := e.kube.BatchV1().Jobs(listNamespace).UpdateStatus(e.t.Context(), job, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
	e.reports[job.Name] = report
}

// listed ends the Restore's own list Job with a listing: two points of the DataSet's store, one of another's.
func (e *copyRestoreEnv) listed() {
	e.t.Helper()
	old, fresh := listedPoint("snap-1", "instance-1", e.now.Add(-25*time.Hour), 10), listedPoint("snap-2", "instance-1", e.now.Add(-time.Hour), 10)
	fresh.Outputs = map[string]string{"size": "small"}
	other := listedPoint("snap-9", "instance-9", e.now.Add(-time.Hour), 10)
	making := listedPoint("snap-3", "instance-1", e.now.Add(-time.Minute), 0)
	making.Ready = false
	var b bytes.Buffer
	if err := externalpoints.WriteReport(externalpoints.Listing{Points: []externalpoints.Point{old, fresh, other, making}}, &b); err != nil {
		e.t.Fatal(err)
	}
	e.end("list", true, b.String())
}

// runReport is the report a restore Job's last container printed.
func runReport(t *testing.T, r externalpoints.RunReport) string {
	t.Helper()
	var b strings.Builder
	if err := externalpoints.WriteRunReport(r, &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func (e *copyRestoreEnv) privateCopy() *externalpoints.Copy {
	return &externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Outputs: map[string]string{"host": "10.0.0.7"},
		Created: e.now.Add(-5 * time.Minute), PrivateSince: e.now.Add(-3 * time.Minute), ExposedSeconds: 120}
}

// plans are the plans of a Job's step containers, without the inspects between them (inspects).
func plans(t *testing.T, job *batch.Job) []externalpoints.ActionPlan {
	t.Helper()
	return containerPlans(t, job, false)
}

// inspects are the plans of a Job's inspect containers.
func inspects(t *testing.T, job *batch.Job) []externalpoints.ActionPlan {
	t.Helper()
	return containerPlans(t, job, true)
}

// containers are the names of a Job's step containers, inspects among them, in their order.
func containers(job *batch.Job) string {
	var names []string
	for _, c := range job.Spec.Template.Spec.InitContainers[1:] {
		names = append(names, c.Name)
	}
	return strings.Join(names, " ")
}

func containerPlans(t *testing.T, job *batch.Job, inspect bool) []externalpoints.ActionPlan {
	t.Helper()
	var out []externalpoints.ActionPlan
	for _, c := range job.Spec.Template.Spec.InitContainers[1:] {
		if strings.HasPrefix(c.Name, "inspect-") != inspect {
			continue
		}
		var plan externalpoints.ActionPlan
		if err := json.Unmarshal([]byte(c.Env[0].Value), &plan); err != nil {
			t.Fatal(err)
		}
		out = append(out, plan)
	}
	return out
}

func credentialOf(job *batch.Job) string {
	var names []string
	for _, c := range job.Spec.Template.Spec.InitContainers[1:] {
		for _, from := range c.EnvFrom {
			names = append(names, from.SecretRef.Name)
		}
	}
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ",")
}

// A restore test of an external point lists the points again, restores the point as a copy under the coordinator's
// name with the restore credential, verifies the copy with the store's own credential and no other, releases it with
// the ID the restore reported, and records the point, the copy and the seconds it was exposed.
func TestADrillOfAnExternalPointRestoresVerifiesAndReleasesItsCopy(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	if st := e.move(); st.Phase != api.Running || stepState(st, "list") != api.Running {
		t.Fatalf("status: %+v", st)
	}
	if list := e.job("list"); credentialOf(list) != "provider-lister" {
		t.Fatalf("the list Job's credential: %s", credentialOf(list))
	}
	e.listed()
	st := e.move()
	if st.External.Point == nil || st.External.Point.ID != "snap-2" || stepState(st, "restore") != api.Running || st.External.CredentialAgeSeconds != 1800 {
		t.Fatalf("status: %+v", st.External)
	}
	restore := e.job("restore")
	steps := plans(t, restore)
	if credentialOf(restore) != "provider-restorer" || len(steps) != 3 || steps[0].CopyName != restoreCopy || steps[0].TimeoutSeconds != 600 ||
		strings.Join(steps[0].Exec, " ") != "cli snapshot restore snap-2 name="+restoreCopy+" size=small region=region-a" ||
		strings.Join(steps[1].Exec, " ") != "cli endpoint private $(copy.id) network=network-1" {
		t.Fatalf("the restore Job: %s, %+v", credentialOf(restore), steps)
	}
	if restore.Labels[LabelExternalPolicy] != "" {
		t.Fatal("a restore Job carries the label of the Jobs whose report is a listing")
	}
	// the steps that name the copy each run right after an inspect of it, with the restore credential
	guards := inspects(t, restore)
	if got := containers(restore); got != "restore-1 inspect-2 restore-2 inspect-3 restore-3" || len(guards) != 2 ||
		guards[0].Guards != "restore-2" || guards[0].GuardsAction != "restore" || guards[0].Inspect == nil || guards[0].Inspect.From != "inspected.json" ||
		guards[0].Copy == nil || guards[0].CopyName != restoreCopy || guards[0].CopyID != "" ||
		strings.Join(guards[0].Exec, " ") != "cli instance get $(copy.id) region=region-a" || guards[1].Guards != "restore-3" {
		t.Fatalf("the restore Job's inspects: %s, %+v", got, guards)
	}
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
	st = e.move()
	if st.External.Copy == nil || st.External.Copy.ID != "copy-1" || st.External.ExposedSeconds == nil || *st.External.ExposedSeconds != 120 || stepState(st, "verify") != api.Running {
		t.Fatalf("status: %+v", st.External)
	}
	verify := e.job("verify")
	step := verify.Spec.Template.Spec.InitContainers[1]
	if credentialOf(verify) != "" || len(step.Env) != 3 || step.Env[1].Name != "DB_PASSWORD" || step.Env[1].ValueFrom.SecretKeyRef.Name != verify.Name+"-grant" ||
		plans(t, verify)[0].Env["HOST"] != "10.0.0.7" {
		t.Fatalf("the verify Job: %+v", step)
	}
	// the store's credential is copied for the run: exactly the granted keys, owned by the verify Job
	grant, err := e.kube.CoreV1().Secrets(listNamespace).Get(t.Context(), verify.Name+"-grant", metav1.GetOptions{})
	if err != nil || len(grant.Data) != 2 || string(grant.Data["password"]) != "secret" || grant.OwnerReferences[0].Name != verify.Name {
		t.Fatalf("the granted copy: %+v, %v", grant, err)
	}
	e.end("verify", true, "")
	st = e.move()
	if stepState(st, "release") != api.Running || st.Phase != api.Running {
		t.Fatalf("status: %+v", st)
	}
	release := e.job("release-1")
	rel := plans(t, release)
	if credentialOf(release) != "provider-restorer" || rel[0].CopyID != "copy-1" || rel[0].CopyName != restoreCopy || strings.Join(rel[0].Exec, " ") != "cli instance delete copy-1 region=region-a" {
		t.Fatalf("the release Job: %+v", rel)
	}
	if guard := inspects(t, release); containers(release) != "inspect-1 release-1" || guard[0].Guards != "release-1" || guard[0].GuardsAction != "release" ||
		guard[0].CopyID != "copy-1" || guard[0].CopyName != restoreCopy || strings.Join(guard[0].Exec, " ") != "cli instance get $(copy.id) region=region-a" {
		t.Fatalf("the release Job's inspect: %s, %+v", containers(release), guard)
	}
	e.end("release-1", true, "")
	st = e.move()
	c := st.Conditions[0]
	if st.Phase != api.Succeeded || c.Reason != "Verified" || st.External.Released == "" || st.External.Isolation != "provider" ||
		!strings.Contains(c.Message, "beyond the allowed ones for 120 seconds") || !strings.Contains(c.Message, "The copy was removed") || !strings.Contains(c.Message, "no capture to compare") {
		t.Fatalf("outcome: %s, %+v, %+v", st.Phase, c, st.External)
	}
}

// The point a Restore names must stand in the fresh listing as a ready point of the DataSet's own store: a point that
// is gone, another store's, or still being made restores nothing.
func TestARestoreOfAPointThatIsNotTheDataSetsRestoresNothing(t *testing.T) {
	for name, tc := range map[string]struct{ id, refused string }{
		"a point that is not listed":    {"snap-0", "not listed"},
		"a point of another store":      {"snap-9", "belongs to another resource"},
		"a point that is not ready":     {"snap-3", "not ready"},
		"the store's own id as a point": {"instance-1", "not listed"},
		"another run's copy as a point": {"yoink-copy-ffffffffffff", "not listed"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, nil)
			obj := e.restore()
			_ = unstructured.SetNestedField(obj.Object, tc.id, "spec", "recoveryPointRef", "id")
			if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), obj, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			e.move()
			e.listed()
			st := e.move()
			if st.Phase != api.Failed || !strings.Contains(st.cause(), tc.refused) || len(e.jobNames()) != 1 {
				t.Fatalf("status: %s %q, Jobs %v", st.Phase, st.cause(), e.jobNames())
			}
		})
	}
}

// What a restore reports is a copy only under the name the coordinator gave this run's copy and with an ID that is
// neither the store's nor the point's. Anything else is never recorded, so no release is ever given it.
func TestWhatIsNotThisRunsCopyIsNeverReleased(t *testing.T) {
	for name, c := range map[string]externalpoints.Copy{
		"the store's own id":      {ID: "instance-1", Name: restoreCopy},
		"the point's id":          {ID: "snap-2", Name: restoreCopy},
		"a name without a prefix": {ID: "copy-1", Name: "orders"},
		"another run's copy":      {ID: "copy-7", Name: "yoink-copy-ffffffffffff"},
		"no id":                   {Name: restoreCopy},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, nil)
			e.move()
			e.listed()
			e.move()
			e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: &c}))
			st := e.move()
			if st.Phase != api.Failed || st.External.Copy != nil || !strings.Contains(st.cause(), "no copy of this run") {
				t.Fatalf("status: %s %q %+v", st.Phase, st.cause(), st.External)
			}
			for _, job := range e.jobNames() {
				if strings.Contains(job, "release") || strings.Contains(job, "verify") {
					t.Fatalf("a %s ran for what is no copy", job)
				}
			}
		})
	}
}

// The verify steps do not start for a copy that is not shown reachable only privately, unless the procedure accepts
// that; the copy is released all the same.
func TestVerifyDoesNotStartWhileTheCopyIsPublic(t *testing.T) {
	public := externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Public: true, Outputs: map[string]string{"host": "203.0.113.7"}}
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	e.move()
	e.listed()
	e.move()
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: &public}))
	st := e.move()
	if !strings.Contains(st.cause(), "not shown reachable only privately") || st.Conditions[0].Reason != "TargetNotIsolated" || st.External.ExposedSeconds == nil || *st.External.ExposedSeconds != 0 {
		t.Fatalf("status: %q %+v", st.cause(), st.Conditions)
	}
	if names := strings.Join(e.jobNames(), " "); strings.Contains(names, "verify") || !strings.Contains(names, "release-1") {
		t.Fatalf("Jobs: %s", names)
	}
	e.end("release-1", true, "")
	if st = e.move(); st.Phase != api.Failed || st.External.Released == "" {
		t.Fatalf("status: %s %+v", st.Phase, st.External)
	}

	allowed := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) { spec["externalPoints"].(map[string]any)["allowPublicVerify"] = true })
	allowed.move()
	allowed.listed()
	allowed.move()
	allowed.end("restore", true, runReport(t, externalpoints.RunReport{Copy: &public}))
	if st := allowed.move(); stepState(st, "verify") != api.Running {
		t.Fatalf("a procedure that accepts a public copy: %+v", st.Steps)
	}
}

// A restore credential that has not changed for longer than the policy lets it grow, or that is missing, starts no
// restore: nothing is made at the points' maker.
func TestAStaleRestoreCredentialStartsNoRestore(t *testing.T) {
	for name, age := range map[string]time.Duration{"stale": 3 * time.Hour, "missing": 0} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, nil)
			secrets := e.kube.CoreV1().Secrets(listNamespace)
			if err := secrets.Delete(t.Context(), "provider-restorer", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			want := "does not exist"
			if age > 0 {
				want = "has not changed for 3h0m0s"
				if _, err := secrets.Create(t.Context(), &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: listNamespace, Name: "provider-restorer",
					CreationTimestamp: metav1.NewTime(e.now.Add(-age))}}, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			e.move()
			e.listed()
			st := e.move()
			if st.Phase != api.Failed || !strings.Contains(st.cause(), want) || len(e.jobNames()) != 1 {
				t.Fatalf("status: %s %q, Jobs %v", st.Phase, st.cause(), e.jobNames())
			}
		})
	}
}

// A credential's age counts from its last change, not from its creation: a Secret that a generator rewrites stays
// fresh however old the object is.
func TestACredentialsAgeCountsFromItsLastChange(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	written, earlier := metav1.NewTime(now.Add(-10*time.Minute)), metav1.NewTime(now.Add(-24*time.Hour))
	secret := &core.Secret{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(now.Add(-48 * time.Hour)),
		ManagedFields: []metav1.ManagedFieldsEntry{{Time: &earlier}, {Time: &written}, {}}}}
	if got := secretChanged(secret); !got.Equal(written.Time) {
		t.Fatalf("changed %s", got)
	}
	if got := secretChanged(&core.Secret{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: earlier}}); !got.Equal(earlier.Time) {
		t.Fatalf("changed %s", got)
	}
}

// A restore test whose restore or verify failed still releases the copy the restore reported, and a release that fails
// is tried again with a new Job until one succeeds; until then the Restore says that the copy is not released.
func TestAFailedDrillStillReleasesAndAFailedReleaseIsTriedAgain(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	e.move()
	e.listed()
	e.move()
	// the second restore step failed after the first made the copy, which a state showed private
	made := externalpoints.Copy{ID: "copy-1", Name: restoreCopy}
	e.end("restore", false, runReport(t, externalpoints.RunReport{Copy: &made, Failed: &externalpoints.StepFailure{Step: "restore-2", Message: "cli: exit status 3"}}))
	st := e.move()
	if !strings.Contains(st.cause(), "restore-2 failed: cli: exit status 3") || stepState(st, "release") != api.Running || st.Phase != api.Running {
		t.Fatalf("status: %s %q %+v", st.Phase, st.cause(), st.Steps)
	}
	e.end("release-1", false, "")
	st = e.move()
	if st.Phase != api.Running || !strings.Contains(st.External.Unreleased, "release attempt 1") || st.External.Released != "" {
		t.Fatalf("status: %s %+v", st.Phase, st.External)
	}
	// no second attempt before its time
	e.now = e.now.Add(5 * time.Minute)
	if e.move(); slices.Contains(e.jobNames(), shortName(restoreUID, "x-release-2")) {
		t.Fatal("a release attempt started before its time")
	}
	e.now = e.now.Add(6 * time.Minute)
	if st = e.move(); st.External.ReleaseAttempts != 2 {
		t.Fatalf("status: %+v", st.External)
	}
	if got := plans(t, e.job("release-2")); got[0].CopyID != "copy-1" {
		t.Fatalf("the second release: %+v", got)
	}
	e.end("release-2", true, "")
	st = e.move()
	if st.Phase != api.Failed || st.External.Released == "" || st.External.Unreleased != "" || !strings.Contains(st.cause(), "restore-2 failed") {
		t.Fatalf("status: %s %q %+v", st.Phase, st.cause(), st.External)
	}
}

// A restore Job that ended without a report names no copy: nothing is released by guesswork, and the Restore says
// which name a copy may carry at the points' maker.
func TestARestoreJobWithoutAReportLeavesAWarningAndReleasesNothing(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	e.move()
	e.listed()
	e.move()
	e.end("restore", false, `{"copy":{"id":"copy-1","name":"`+restoreCopy+`","public":true}}`+"\n")
	st := e.move()
	if st.Phase != api.Failed || st.External.Copy != nil || !strings.Contains(st.External.Unreleased, "a copy named "+restoreCopy+" may exist") {
		t.Fatalf("status: %s %+v", st.Phase, st.External)
	}
	if names := strings.Join(e.jobNames(), " "); strings.Contains(names, "release") {
		t.Fatalf("Jobs: %s", names)
	}
}

// A beside keeps its copy for the person: no release ever runs, and the outcome names the copy.
func TestABesideOfAnExternalPointKeepsItsCopy(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeBeside, nil)
	e.move()
	e.listed()
	e.move()
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
	e.move()
	e.end("verify", true, "")
	st := e.move()
	if st.Phase != api.Succeeded || st.Conditions[0].Reason != "Restored" || !strings.Contains(st.Conditions[0].Message, "The copy "+restoreCopy+" (copy-1) stays") {
		t.Fatalf("status: %s %+v", st.Phase, st.Conditions)
	}
	if names := strings.Join(e.jobNames(), " "); strings.Contains(names, "release") {
		t.Fatalf("Jobs: %s", names)
	}
}

// A step reads only what its action is given: a release step that names the point or the store, a verify step that
// names the point, and a restore step that names an unknown value never become a Job.
func TestAStepThatNamesWhatItsActionIsNotGivenNeverRuns(t *testing.T) {
	scalars := copyScalars(map[string]string{"project": "p"}, externalpoints.Copy{ID: "copy-1", Name: restoreCopy})
	for _, arg := range []string{"$(point.id)", "$(resource.id)", "$(copy.outputs.host)", "$(anything)"} {
		if _, err := actionPlan(externalpoints.ActionRelease, 0, externalStep{Exec: []string{"cli", "delete", arg}}, scalars, externalpoints.ActionPlan{}); err == nil {
			t.Fatalf("a release step was given %s", arg)
		}
	}
	plan, err := actionPlan(externalpoints.ActionRelease, 0, externalStep{Exec: []string{"cli", "delete", "$(copy.id)", "project=$(source.project)"}}, scalars, externalpoints.ActionPlan{})
	if err != nil || strings.Join(plan.(externalpoints.ActionPlan).Exec, " ") != "cli delete copy-1 project=p" {
		t.Fatalf("plan: %+v, %v", plan, err)
	}
	// a release step in the procedure that names the point's ID fails the release without a Job, and the copy stays
	// reported as not released
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		spec["actions"].(map[string]any)["release"] = []any{map[string]any{"exec": []any{"cli", "snapshot", "delete", "$(point.id)"}}}
	})
	e.move()
	e.listed()
	e.move()
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
	e.move()
	e.end("verify", true, "")
	st := e.move()
	if st.Phase != api.Running || !strings.Contains(st.External.Unreleased, "a release step reads no $(point.id)") {
		t.Fatalf("status: %s %+v", st.Phase, st.External)
	}
	if names := strings.Join(e.jobNames(), " "); strings.Contains(names, "release") {
		t.Fatalf("Jobs: %s", names)
	}
}

// A Restore into a store, or of a data set whose policy names no restore credential, fails before anything runs.
func TestAnExternalRestoreThatCannotRunFailsBeforeAnyJob(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	p, _ := e.platform.Resource(Policies).Get(t.Context(), "database-snapshots", metav1.GetOptions{})
	unstructured.RemoveNestedField(p.Object, "spec", "credentials", "restoreSecretRef")
	if _, err := e.platform.Resource(Policies).Update(t.Context(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if st := e.move(); st.Phase != api.Failed || !strings.Contains(st.cause(), "names no restore credential") || len(e.jobNames()) != 0 {
		t.Fatalf("status: %s %q", st.Phase, st.cause())
	}
}

// A policy says whether its restore credential is fresh, and serves its age; a data set says while a restore left a
// copy that is not released, and how many did.
func TestThePolicySaysAStaleCredentialAndTheDataSetAnUnreleasedCopy(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	condition := func(obj *unstructured.Unstructured, kind string) (status, message string) {
		conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		for _, c := range conditions {
			if m := c.(map[string]any); m["type"] == kind {
				return m["status"].(string), m["message"].(string)
			}
		}
		return "", ""
	}
	policy := func() *unstructured.Unstructured {
		p, err := e.platform.Resource(Policies).Get(t.Context(), "database-snapshots", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	set := func() *unstructured.Unstructured {
		ds, err := e.platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-snapshots", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	e.pass()
	if st, _ := condition(policy(), ConditionCredentialFresh); st != "True" || !strings.Contains(e.series(), `yoink_external_restore_credential_age_seconds{source="database-snapshots"} 1800`) {
		t.Fatalf("fresh: %s\n%s", st, e.series())
	}
	if st, _ := condition(set(), ConditionCopyUnreleased); st != "" || !strings.Contains(e.series(), `yoink_external_copies_unreleased{dataset="shop/orders-snapshots"} 0`) {
		t.Fatalf("no copy: %q\n%s", st, e.series())
	}
	e.now = e.now.Add(2 * time.Hour)
	e.pass()
	if st, message := condition(policy(), ConditionCredentialFresh); st != "False" || !strings.Contains(message, "looks long-lived") {
		t.Fatalf("stale: %s %s", st, message)
	}
	// a restore whose release failed leaves its copy: the data set reads it from its ledger in the journal
	left := restoreStatus{Phase: api.Running, External: &restoreExternal{CopyName: restoreCopy, Copy: e.privateCopy(), Unreleased: "release attempt 1 failed"}}
	if err := e.runner.trackCopy(t.Context(), e.restore(), requestOf(e.restore()), left); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if st, message := condition(set(), ConditionCopyUnreleased); st != "True" || !strings.Contains(message, "orders-snapshots-test") ||
		!strings.Contains(e.series(), `yoink_external_copies_unreleased{dataset="shop/orders-snapshots"} 1`) {
		t.Fatalf("unreleased: %s %s\n%s", st, message, e.series())
	}
	left.External.Unreleased, left.External.Released = "", stamp(e.now)
	if err := e.runner.trackCopy(t.Context(), e.restore(), requestOf(e.restore()), left); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if st, _ := condition(set(), ConditionCopyUnreleased); st != "False" || !strings.Contains(e.series(), `yoink_external_copies_unreleased{dataset="shop/orders-snapshots"} 0`) {
		t.Fatalf("released: %s", st)
	}
}

// A finished restore of an external point leaves its record in the journal: who asked for which point and why, how
// it ended, how long the copy was exposed and whether it is released. The record is there from the start of the
// restore steps and complete once the restore ended; it outlives the Restore, a second pass writes it once, and the
// next restore's record joins it.
func TestAFinishedExternalRestoreLeavesItsRecordInTheJournal(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	obj := e.restore()
	_ = unstructured.SetNestedField(obj.Object, "alex@example.com", "spec", "authorization", "requestedBy")
	_ = unstructured.SetNestedField(obj.Object, "the state before the upgrade", "spec", "reason")
	if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.move()
	e.listed()
	e.move()
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
	e.move()
	e.end("verify", true, "")
	e.move()
	if got, _ := RestoreRecords(t.Context(), e.kube, testJournal, "shop", "orders-snapshots"); len(got) != 0 {
		t.Fatalf("a record before the restore ended: %+v", got)
	}
	e.end("release-1", true, "")
	e.move()
	records, err := RestoreRecords(t.Context(), e.kube, testJournal, "shop", "orders-snapshots")
	if err != nil || len(records) != 1 {
		t.Fatalf("records: %+v, %v", records, err)
	}
	r := records[0]
	if r.Restore != "orders-snapshots-test" || r.UID != restoreUID || r.Mode != api.ModeDrill || r.RequestedBy != "alex@example.com" || r.Reason != "the state before the upgrade" ||
		r.Phase != api.Succeeded || r.Finished == "" || r.Point != "snap-2" || r.External.Point.ID != "snap-2" || r.External.Copy.ID != "copy-1" || *r.External.ExposedSeconds != 120 || r.External.Released == "" {
		t.Fatalf("record: %+v", r)
	}
	// the DataSet's status shows it to whoever may read the DataSet
	ds, _ := e.platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-snapshots", metav1.GetOptions{})
	shown, _, _ := unstructured.NestedSlice(ds.Object, "status", "restores")
	if len(shown) != 1 || shown[0].(map[string]any)["restore"] != "orders-snapshots-test" || shown[0].(map[string]any)["requestedBy"] != "alex@example.com" ||
		shown[0].(map[string]any)["point"] != "snap-2" || shown[0].(map[string]any)["exposedSeconds"] != int64(120) {
		t.Fatalf("the DataSet's status: %v", shown)
	}
	// the Restore goes; its record stays, and a record is never written twice
	if err := e.runner.recordRestore(t.Context(), e.restore(), requestOf(e.restore()), e.move()); err != nil {
		t.Fatal(err)
	}
	if err := e.platform.Resource(Restores).Namespace("shop").Delete(t.Context(), "orders-snapshots-test", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	other := object(g, "Restore", "shop", "orders-snapshots-later", map[string]any{"mode": api.ModeDrill, "dataSetRef": map[string]any{"name": "orders-snapshots"}})
	other.SetUID("ffffffff-0000-0000-0000-000000000000")
	failed := restoreStatus{Phase: api.Failed, External: &restoreExternal{Unreleased: "a copy named yoink-copy-ffffffff0000 may exist"}}
	failed.outcome(metav1.ConditionFalse, "PlatformError", "restore: the restore Job ended without a report", 1, e.now)
	if err := e.runner.recordRestore(t.Context(), other, requestOf(other), failed); err != nil {
		t.Fatal(err)
	}
	records, err = RestoreRecords(t.Context(), e.kube, testJournal, "shop", "orders-snapshots")
	if err != nil || len(records) != 2 || records[0].UID != restoreUID || records[1].Phase != api.Failed || records[1].Class != "PlatformError" ||
		!strings.Contains(records[1].External.Unreleased, "may exist") {
		t.Fatalf("records: %+v, %v", records, err)
	}
}

// A procedure that restores without an inspect action, or without saying where its output names the object it read,
// restores nothing: no step may act on a copy that is not inspected right before it.
func TestAnExternalRestoreWithoutAnInspectFailsBeforeAnyJob(t *testing.T) {
	for name, change := range map[string]func(spec map[string]any){
		"no inspect action": func(spec map[string]any) { delete(spec["actions"].(map[string]any), "inspect") },
		"no inspect mapping": func(spec map[string]any) {
			delete(spec["externalPoints"].(map[string]any)["copy"].(map[string]any), "inspect")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, change)
			st := e.move()
			if st.Phase != api.Failed || !strings.Contains(st.cause(), "inspect") || len(e.jobNames()) != 0 {
				t.Fatalf("status: %s %q, Jobs %v", st.Phase, st.cause(), e.jobNames())
			}
		})
	}
}

// A restore step reads the copy's outputs from its state file as the step's own program fills them: the coordinator
// keeps $(copy.outputs.<name>) of a declared output for it, and refuses one the procedure does not declare.
func TestARestoreStepMayNameTheCopysDeclaredOutputs(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		restore := spec["actions"].(map[string]any)["restore"].([]any)
		restore[1] = map[string]any{"exec": []any{"cli", "endpoint", "check", "$(copy.outputs.host)"}}
	})
	e.move()
	e.listed()
	e.move()
	restore := e.job("restore")
	if steps := plans(t, restore); strings.Join(steps[1].Exec, " ") != "cli endpoint check $(copy.outputs.host)" || containers(restore) != "restore-1 inspect-2 restore-2 inspect-3 restore-3" {
		t.Fatalf("the restore Job: %s, %+v", containers(restore), steps)
	}
	e = newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		restore := spec["actions"].(map[string]any)["restore"].([]any)
		restore[1] = map[string]any{"exec": []any{"cli", "endpoint", "check", "$(copy.outputs.port)"}}
	})
	e.move()
	e.listed()
	if st := e.move(); st.Phase != api.Failed || !strings.Contains(st.cause(), "$(copy.outputs.port)") {
		t.Fatalf("status: %s %q", st.Phase, st.cause())
	}
}

// A restore step may write files of the copy's outputs, which its own program fills like its arguments: the step counts
// as naming the copy, so an inspect runs right before it. A file names no run secret or item of a list, which only the
// arguments and environment read.
func TestARestoreStepMayWriteFilesOfTheCopysOutputs(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		// an output of the state's own and one of a file of its own, such as the copy's certificate
		state := spec["externalPoints"].(map[string]any)["copy"].(map[string]any)["state"].(map[string]any)
		state["fileOutputs"] = map[string]any{"ca": map[string]any{"from": "cert.json"}}
		restore := spec["actions"].(map[string]any)["restore"].([]any)
		restore[1] = map[string]any{"exec": []any{"client", "grant"}, "files": map[string]any{"/tmp/host": "$(copy.outputs.host)", "/tmp/ca.pem": "$(copy.outputs.ca)"}}
	})
	e.move()
	e.listed()
	e.move()
	restore := e.job("restore")
	if steps := plans(t, restore); steps[1].Files["/tmp/host"] != "$(copy.outputs.host)" || steps[1].Files["/tmp/ca.pem"] != "$(copy.outputs.ca)" ||
		containers(restore) != "restore-1 inspect-2 restore-2 inspect-3 restore-3" {
		t.Fatalf("the restore Job: %s, %+v", containers(restore), steps)
	}
	for name, content := range map[string]string{"a run secret": "$(run.password)", "an item's field": "$(each.db.name)"} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
				runSecrets(spec)
				restore := spec["actions"].(map[string]any)["restore"].([]any)
				restore[1] = map[string]any{"exec": []any{"client", "$(each.db.name)"}, "files": map[string]any{"/tmp/x": content},
					"forEach": map[string]any{"from": "dbs.json", "as": "db"}}
			})
			e.move()
			e.listed()
			if st := e.move(); st.Phase != api.Failed || !strings.Contains(st.cause(), "/tmp/x") || !strings.Contains(st.cause(), content) {
				t.Fatalf("status: %s %q", st.Phase, st.cause())
			}
		})
	}
}

// runSecrets gives the fake provider's procedure a run secret: a restore step sets it as the copy's admin password,
// and the verify step reads the copy with it.
func runSecrets(spec map[string]any) {
	spec["externalPoints"].(map[string]any)["runSecrets"] = []any{"password"}
	actions := spec["actions"].(map[string]any)
	restore := actions["restore"].([]any)
	actions["restore"] = append(restore[:2:2], map[string]any{"exec": []any{"cli", "user", "update", "$(copy.id)", "admin"}, "env": map[string]any{"CLI_PASSWORD": "$(run.password)"}}, restore[2])
	verify := actions["verify"].([]any)[0].(map[string]any)
	verify["env"].(map[string]any)["PGPASSWORD"] = "$(run.password)"
}

// envFrom are a container's variables that come from a Secret's key, as name=secret/key.
func envFrom(c core.Container) []string {
	var out []string
	for _, e := range c.Env {
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			out = append(out, e.Name+"="+e.ValueFrom.SecretKeyRef.Name+"/"+e.ValueFrom.SecretKeyRef.Key)
		}
	}
	return out
}

// A procedure's run secrets are minted fresh for each Restore, before its restore Job, in one Secret of the namespace
// for external points. Only the restore and verify steps that name one get it, from that Secret: neither their plans
// nor the Jobs, the Restore, the DataSet or the journal ever hold the value, and the release never gets it. The
// Secret goes when the Restore ends.
func TestARestoresRunSecretsReachOnlyTheStepsThatNameThemAndGoWhenItEnds(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, runSecrets)
	e.move()
	e.listed()
	e.move()
	name := "yoink-run-0a1b2c3d4e5f"
	secret, err := e.kube.CoreV1().Secrets(listNamespace).Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the run's secrets: %v", err)
	}
	value := string(secret.Data["password"])
	if len(secret.Data) != 1 || len(value) != 32 || strings.Trim(value, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.~") != "" ||
		secret.Labels[api.Key("run")] != restoreUID || secret.Labels[api.Key("component")] != "external-run-secrets" {
		t.Fatalf("the run's secrets: %+v", secret)
	}
	restore := e.job("restore")
	steps := restore.Spec.Template.Spec.InitContainers[1:]
	for _, c := range steps {
		want := ""
		if c.Name == "restore-3" {
			want = "YOINK_RUN_PASSWORD=" + name + "/password"
		}
		if got := strings.Join(envFrom(c), " "); got != want {
			t.Fatalf("%s gets %q, want %q", c.Name, got, want)
		}
	}
	if p := plans(t, restore)[2]; strings.Join(p.Exec, " ") != "cli user update $(copy.id) admin" || p.Env["CLI_PASSWORD"] != "$(run.password)" || strings.Join(p.RunSecrets, ",") != "password" {
		t.Fatalf("the restore step's plan: %+v", p)
	}
	// the Pod's spec holds the value nowhere: no argument, no literal variable, only the Secret's key by reference
	for _, c := range restore.Spec.Template.Spec.InitContainers {
		for _, v := range c.Env {
			if strings.HasPrefix(v.Name, "YOINK_RUN_") && (v.Value != "" || v.ValueFrom == nil || v.ValueFrom.SecretKeyRef == nil) {
				t.Fatalf("%s gets %s otherwise than from the run's Secret: %+v", c.Name, v.Name, v)
			}
		}
		if strings.Contains(strings.Join(append(slices.Clone(c.Command), c.Args...), " "), value) {
			t.Fatalf("%s's command line holds the value", c.Name)
		}
	}
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
	e.move()
	verify := e.job("verify")
	if got := envFrom(verify.Spec.Template.Spec.InitContainers[1]); !slices.Contains(got, "YOINK_RUN_PASSWORD="+name+"/password") {
		t.Fatalf("the verify step gets %q", got)
	}
	e.end("verify", true, "")
	e.move()
	release := e.job("release-1")
	for _, c := range release.Spec.Template.Spec.InitContainers {
		if len(envFrom(c)) != 0 {
			t.Fatalf("the release's %s gets %v", c.Name, envFrom(c))
		}
	}
	e.end("release-1", true, "")
	if st := e.move(); st.Phase != api.Succeeded {
		t.Fatalf("status: %s %q", st.Phase, st.cause())
	}
	if _, err := e.kube.CoreV1().Secrets(listNamespace).Get(t.Context(), name, metav1.GetOptions{}); err == nil {
		t.Fatal("the run's secrets outlived the Restore")
	}
	// the value is nowhere else
	var written []any
	for _, j := range e.jobs() {
		written = append(written, j)
	}
	configMaps, _ := e.kube.CoreV1().ConfigMaps("").List(t.Context(), metav1.ListOptions{})
	events, _ := e.kube.CoreV1().Events("").List(t.Context(), metav1.ListOptions{})
	sets, _ := e.platform.Resource(BoundSets).List(t.Context(), metav1.ListOptions{})
	written = append(written, e.restore().Object, configMaps, events, sets)
	for _, cm := range configMaps.Items {
		for _, b := range cm.BinaryData {
			written = append(written, string(gunzipped(t, b)))
		}
	}
	raw, _ := json.Marshal(written)
	if strings.Contains(string(raw), value) {
		t.Fatal("a run secret's value is written outside its Secret")
	}
}

func gunzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return b
	}
	out, _ := io.ReadAll(r)
	return out
}

// A restore, verify or close step that names a run secret in an argument fails the Restore before any Job: the system's
// process list and a crash's dump show a process's arguments, so a run secret reaches a tool only through its
// environment. The failure names the step and the secret.
func TestARunSecretInAnArgumentFailsBeforeAnyJob(t *testing.T) {
	for name, change := range map[string]func(spec map[string]any){
		"restore": func(spec map[string]any) {
			restore := spec["actions"].(map[string]any)["restore"].([]any)
			restore[2] = map[string]any{"exec": []any{"cli", "user", "update", "$(copy.id)", "--password=$(run.password)"}}
		},
		"verify": func(spec map[string]any) {
			verify := spec["actions"].(map[string]any)["verify"].([]any)[0].(map[string]any)
			verify["exec"] = []any{"dump", "--password", "$(run.password)"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) { runSecrets(spec); change(spec) })
			e.move()
			e.listed()
			st := e.move()
			if name == "verify" {
				e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
				st = e.move()
			}
			if !strings.Contains(st.cause(), "in an argument") || !strings.Contains(st.cause(), name+" step") || !strings.Contains(st.cause(), "$(run.password)") || slices.Contains(e.jobNames(), shortName(restoreUID, "x-"+name)) {
				t.Fatalf("status: %s %q, Jobs %v", st.Phase, st.cause(), e.jobNames())
			}
		})
	}
}

// A release step that names a run secret is never given it: the release fails without a Job.
func TestAReleaseThatNamesARunSecretNeverRuns(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		runSecrets(spec)
		spec["actions"].(map[string]any)["release"] = []any{map[string]any{"exec": []any{"cli", "instance", "delete", "$(copy.id)"}, "env": map[string]any{"CLI_PASSWORD": "$(run.password)"}}}
	})
	e.move()
	e.listed()
	e.move()
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
	e.move()
	e.end("verify", true, "")
	st := e.move()
	if !strings.Contains(st.External.Unreleased, "$(run.password)") || strings.Contains(strings.Join(e.jobNames(), " "), "release") {
		t.Fatalf("status: %+v, Jobs %v", st.External, e.jobNames())
	}
}

// The run secrets of a Restore that ended or was deleted without removing them go on a later pass; a running
// Restore's stay.
func TestLeftoverRunSecretsGoOnALaterPass(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, runSecrets)
	e.move()
	e.listed()
	e.move() // the running Restore's secrets exist now
	var selectors []string
	e.kube.PrependReactor("delete-collection", "secrets", func(a kt.Action) (bool, kruntime.Object, error) {
		d := a.(kt.DeleteCollectionAction)
		if d.GetNamespace() == listNamespace {
			selectors = append(selectors, d.GetListRestrictions().Labels.String())
		}
		return false, nil, nil
	})
	if err := e.runner.CollectJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := api.Key("component") + "=external-run-secrets," + api.Key("run") + " notin (" + restoreUID + ")"
	if len(selectors) != 1 || selectors[0] != want {
		t.Fatalf("deleted %q, want %q", selectors, want)
	}
	// once the Restore ended, its secrets are no longer kept
	obj := e.restore()
	_ = unstructured.SetNestedField(obj.Object, api.Failed, "status", "phase")
	if _, err := e.platform.Resource(Restores).Namespace("shop").UpdateStatus(t.Context(), obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	selectors = nil
	if err := e.runner.CollectJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := api.Key("component") + "=external-run-secrets"; len(selectors) != 1 || selectors[0] != want {
		t.Fatalf("deleted %q, want %q", selectors, want)
	}
}

// A verify step that binds the store has no store to bind for a resource no Kubernetes object stands for: the verify
// fails on the declaration, and the copy is released.
func TestAResourceWithoutAnObjectHasNoStoreToBind(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	ds, _ := e.platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-snapshots", metav1.GetOptions{})
	unstructured.RemoveNestedField(ds.Object, "spec", "subjectRef")
	if _, err := e.platform.Resource(BoundSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.move()
	e.listed()
	e.move()
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
	st := e.move()
	if !strings.Contains(st.cause(), "no Kubernetes object") || st.Conditions[0].Reason != "InvalidDeclaration" || !strings.Contains(strings.Join(e.jobNames(), " "), "release-1") {
		t.Fatalf("status: %q %+v, Jobs %v", st.cause(), st.Conditions, e.jobNames())
	}
}

// restricts gives the policy allowed addresses and the procedure an access list in the copy's state, which a restore
// step sets to the allowed addresses.
func (e *copyRestoreEnv) restricts() {
	e.t.Helper()
	p, _ := e.platform.Resource(Policies).Get(e.t.Context(), "database-snapshots", metav1.GetOptions{})
	_ = unstructured.SetNestedStringSlice(p.Object, []string{"192.0.2.0/24", "2001:db8:1::/56"}, "spec", "copyAccess", "allowedAddresses")
	if _, err := e.platform.Resource(Policies).Update(e.t.Context(), p, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
}

func restrictedProcedure(spec map[string]any) {
	state := spec["externalPoints"].(map[string]any)["copy"].(map[string]any)["state"].(map[string]any)
	state["restricted"] = map[string]any{"from": "acl.json", "address": "ip"}
	actions := spec["actions"].(map[string]any)
	restore := actions["restore"].([]any)
	actions["restore"] = append(restore, map[string]any{"exec": []any{"cli", "acl", "set", "$(copy.allowedAddresses)", "instance-id=$(copy.id)"},
		"env": map[string]any{"ALLOWED": "$(copy.allowedAddresses)"}, "stdout": map[string]any{"file": "/work/acl.json"}})
	verify := actions["verify"].([]any)[0].(map[string]any)
	verify["files"] = map[string]any{"/tmp/ca.pem": "$(copy.outputs.host)"}
}

// A copy restricted to the policy's allowed addresses passes the gate to verify; the restore steps get the allowed
// addresses one argument each where an argument is nothing else, else joined, and the steps' program gets them to
// judge the access list.
func TestARestrictedCopyPassesTheGateToVerify(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, restrictedProcedure)
	e.restricts()
	e.move()
	e.listed()
	e.move()
	restore := e.job("restore")
	steps := plans(t, restore)
	last := steps[len(steps)-1]
	if got := strings.Join(last.Exec, " "); got != "cli acl set 192.0.2.0/24 2001:db8:1::/56 instance-id=$(copy.id)" || last.Env["ALLOWED"] != "192.0.2.0/24,2001:db8:1::/56" {
		t.Fatalf("the restore step: %q %v", got, last.Env)
	}
	if st := last.Copy.State; st == nil || strings.Join(st.AllowedAddresses, ",") != "192.0.2.0/24,2001:db8:1::/56" || st.Restricted == nil || st.Restricted.From != "acl.json" {
		t.Fatalf("the restore step's mapping: %+v", last.Copy)
	}
	restricted := externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Public: true, Restricted: true, Outputs: map[string]string{"host": "203.0.113.7"}}
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: &restricted}))
	st := e.move()
	if stepState(st, "verify") != api.Running {
		t.Fatalf("the verify of a restricted copy: %q %+v", st.cause(), st.Steps)
	}
	if v := plans(t, e.job("verify"))[0]; v.Files["/tmp/ca.pem"] != "203.0.113.7" {
		t.Fatalf("the verify step's files: %+v", v.Files)
	}
}

// A copy that stays must be private: a beside whose copy is only restricted is released, and says why.
func TestABesidesRestrictedCopyIsNotKept(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeBeside, restrictedProcedure)
	e.restricts()
	e.move()
	e.listed()
	e.move()
	restricted := externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Public: true, Restricted: true, Outputs: map[string]string{"host": "203.0.113.7"}}
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: &restricted}))
	e.move()
	e.end("verify", true, "")
	st := e.move()
	if !strings.Contains(st.cause(), "restricted") || !strings.Contains(st.cause(), "private") || !slices.Contains(e.jobNames(), shortName(restoreUID, "x-release-1")) {
		t.Fatalf("status: %q, Jobs %v", st.cause(), e.jobNames())
	}
}

// A restore step may run once per item of a list an earlier step wrote: its plan keeps $(each.<as>.<path>) for the
// step's program and carries the list; a step without forEach that names an item never becomes a Job.
func TestARestoreStepForEachItemKeepsItsPlaceholders(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		actions := spec["actions"].(map[string]any)
		restore := actions["restore"].([]any)
		actions["restore"] = append(restore, map[string]any{"forEach": map[string]any{"from": "dbs.json", "as": "db", "where": map[string]any{"path": "name", "notEquals": "rdb"}},
			"exec": []any{"cli", "privilege", "set", "instance-id=$(copy.id)", "database-name=$(each.db.name)", "region=$(point.location)"}})
	})
	e.move()
	e.listed()
	e.move()
	steps := plans(t, e.job("restore"))
	last := steps[len(steps)-1]
	if got := strings.Join(last.Exec, " "); got != "cli privilege set instance-id=$(copy.id) database-name=$(each.db.name) region=region-a" ||
		last.ForEach == nil || last.ForEach.As != "db" || last.ForEach.Where == nil || last.ForEach.Where.NotEquals != "rdb" {
		t.Fatalf("the step for each item: %q %+v", got, last.ForEach)
	}
	e = newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		actions := spec["actions"].(map[string]any)
		actions["restore"] = append(actions["restore"].([]any), map[string]any{"exec": []any{"cli", "privilege", "set", "database-name=$(each.db.name)"}})
	})
	e.move()
	e.listed()
	if st := e.move(); st.Phase != api.Failed || !strings.Contains(st.cause(), "$(each.db.name)") {
		t.Fatalf("an item outside forEach: %s %q", st.Phase, st.cause())
	}
}

// A restore step that fails with a declared failure's class fails the Restore with that class and the step's message,
// which names the item a step for each item failed for; a step's declared failures reach its plan.
func TestARestoreStepsDeclaredFailureClassesTheRestore(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		restore := spec["actions"].(map[string]any)["restore"].([]any)
		restore[1].(map[string]any)["failures"] = []any{map[string]any{"class": "PermissionDenied", "pattern": "not managed by RDB service"}}
	})
	e.move()
	e.listed()
	e.move()
	if steps := plans(t, e.job("restore")); len(steps[1].Failures) != 1 || steps[1].Failures[0].Class != "PermissionDenied" {
		t.Fatalf("the step's plan: %+v", steps[1])
	}
	e.end("restore", false, runReport(t, externalpoints.RunReport{Copy: e.privateCopy(),
		Failed: &externalpoints.StepFailure{Step: "restore-2", Class: "PermissionDenied", Message: "for db 2 (name=relay): cli: exit status 1"}}))
	st := e.move()
	if st.Conditions[0].Reason != "PermissionDenied" || !strings.Contains(st.cause(), "name=relay") || stepState(st, "restore") != api.Failed {
		t.Fatalf("status: %s %q", st.Conditions[0].Reason, st.cause())
	}
}

// clientRuntime is a runtime whose files hold a client program, as a procedure's own scripts are.
func clientRuntime() *unstructured.Unstructured {
	return object(g, "ClusterBackupRuntime", "", "client", map[string]any{
		"image": map[string]any{"digest": "sha256:" + strings.Repeat("b", 64), "sources": []any{map[string]any{"registry": "registry.example.com/library/python"}}},
		"files": map[string]any{"mountPath": "/client", "items": map[string]any{"client.py": "print('client')\n", "lib.py": "x = 1\n"}}})
}

// A step of an External action whose runtime declares files has them at the runtime's path, read-only, from a
// ConfigMap of the Job's name that the Job owns, so they go with it; a step of another runtime mounts none of them.
func TestAnExternalStepGetsItsRuntimesFilesAtTheirPath(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		restore := spec["actions"].(map[string]any)["restore"].([]any)
		restore[1] = map[string]any{"runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "client"}, "exec": []any{"python3", "/client/client.py", "$(copy.id)"}}
	})
	if _, err := e.platform.Resource(Runtimes).Create(t.Context(), clientRuntime(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.move()
	e.listed()
	e.move()
	job := e.job("restore")
	assertRuntimeFiles(t, e.kube, job, "restore-2")
}

// assertRuntimeFiles holds a Job to its runtime files: the container step mounts them at /client, read-only, from
// the ConfigMap of the Job's name, which holds them and is owned by the Job; no other container mounts them.
func assertRuntimeFiles(t *testing.T, kube kubernetes.Interface, job *batch.Job, step string) {
	t.Helper()
	pod := job.Spec.Template.Spec
	var volume string
	for _, c := range append(slices.Clone(pod.InitContainers), pod.Containers...) {
		for _, m := range c.VolumeMounts {
			if m.MountPath != "/client" {
				continue
			}
			if c.Name != step || !m.ReadOnly {
				t.Fatalf("%s mounts the runtime's files (read-only %v)", c.Name, m.ReadOnly)
			}
			volume = m.Name
		}
	}
	if volume == "" {
		t.Fatalf("%s does not mount its runtime's files", step)
	}
	i := slices.IndexFunc(pod.Volumes, func(v core.Volume) bool { return v.Name == volume })
	if i < 0 || pod.Volumes[i].ConfigMap == nil || pod.Volumes[i].ConfigMap.Name != job.Name {
		t.Fatalf("the files' volume: %+v", pod.Volumes)
	}
	paths := map[string]string{}
	for _, item := range pod.Volumes[i].ConfigMap.Items {
		paths[item.Key] = item.Path
	}
	if len(paths) != 2 || paths[FileKey(step, "client.py")] != "client.py" || paths[FileKey(step, "lib.py")] != "lib.py" {
		t.Fatalf("the files' items: %v", paths)
	}
	cm, err := kube.CoreV1().ConfigMaps(job.Namespace).Get(t.Context(), job.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the files' ConfigMap: %v", err)
	}
	if cm.Data[FileKey(step, "client.py")] != "print('client')\n" || len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].Kind != "Job" || cm.OwnerReferences[0].Name != job.Name {
		t.Fatalf("the files' ConfigMap: %+v", cm)
	}
}

// A change test's Jobs run the platform program of its step image, each within the step deadline, and the Restore
// records the procedure's content digest and that image before its first step; any other restore records its own image.
func TestAChangeTestRunsItsStepImageAndRecordsItsDigest(t *testing.T) {
	const step = "registry.example/yoink@sha256:" + "5555555555555555555555555555555555555555555555555555555555555555"
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	e.lister.PlatformImage = "registry.example/yoink@sha256:" + strings.Repeat("6", 64)
	r := e.restore()
	if err := unstructured.SetNestedMap(r.Object, map[string]any{"digest": "sha256:" + strings.Repeat("7", 64), "stepImage": step}, "spec", "changeTest"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), r, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	st := e.move()
	want, err := LiveContentDigest(t.Context(), e.platform, "ClusterBackupProcedure", "shop", "snapshots", step)
	if err != nil {
		t.Fatal(err)
	}
	if st.ProcedureDigest != want || st.StepImage != step {
		t.Fatalf("recorded digest %q image %q, want %q %q", st.ProcedureDigest, st.StepImage, want, step)
	}
	images := func(job *batch.Job) []string {
		var out []string
		for _, c := range append(job.Spec.Template.Spec.InitContainers, job.Spec.Template.Spec.Containers...) {
			if len(c.Command) == 1 && c.Command[0] == "/yoink" {
				out = append(out, c.Image)
			}
		}
		return out
	}
	list := e.job("list")
	if got := images(list); len(got) == 0 || slices.ContainsFunc(got, func(i string) bool { return i != step }) {
		t.Fatalf("the list Job's platform containers run %v, want %s", got, step)
	}
	e.listed()
	e.move()
	restore := e.job("restore")
	if got := images(restore); len(got) == 0 || slices.ContainsFunc(got, func(i string) bool { return i != step }) {
		t.Fatalf("the restore Job's platform containers run %v, want %s", got, step)
	}
	if d := restore.Spec.ActiveDeadlineSeconds; d == nil || *d <= 0 || *d > int64(e.lister.Deadline/time.Second)*int64(len(restore.Spec.Template.Spec.InitContainers)+1) {
		t.Fatalf("the restore Job's deadline %v does not bound its steps", d)
	}
}

// A list Job whose step failed with a declared class, which the step left in its container's termination message, fails
// the Restore's list stage with that class; a class no procedure may declare there is the tool's failure. The list
// step's declared failures reach its plan, and its container keeps its termination message.
func TestAListStepsDeclaredFailureClassesTheListStage(t *testing.T) {
	for _, c := range []struct{ class, want string }{{"SourceBusy", "SourceBusy"}, {"PlatformError", "ToolFailed"}, {"", "ToolFailed"}} {
		t.Run(c.want+" from "+cmp.Or(c.class, "no class"), func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
				list := spec["actions"].(map[string]any)["list"].([]any)
				list[1].(map[string]any)["failures"] = []any{map[string]any{"class": "SourceBusy", "pattern": "is in a transient state"}}
			})
			e.move()
			job := e.job("list")
			step := job.Spec.Template.Spec.InitContainers[2]
			var plan externalpoints.StepPlan
			if err := json.Unmarshal([]byte(step.Env[0].Value), &plan); err != nil || len(plan.Failures) != 1 || plan.Failures[0].Class != "SourceBusy" ||
				step.TerminationMessagePath != core.TerminationMessagePathDefault || step.TerminationMessagePolicy != core.TerminationMessageReadFile {
				t.Fatalf("the list step %s: %+v, %v", step.Name, plan, err)
			}
			e.end("list", false, "")
			message := fmt.Sprintf(`{"error":"for copy-2: cli: exit status 1","class":%q}`, c.class)
			pod, err := e.kube.CoreV1().Pods(listNamespace).Get(t.Context(), job.Name+"-x", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			pod.Status.InitContainerStatuses = []core.ContainerStatus{
				{Name: "install", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
				{Name: "list-1", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
				{Name: "list-2", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "Error", Message: message}}},
			}
			if _, err := e.kube.CoreV1().Pods(listNamespace).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			st := e.move()
			if st.Phase != api.Failed || st.Conditions[0].Reason != c.want || stepReasonOf(st, "list") != c.want || !strings.Contains(st.cause(), "could not be listed again") {
				t.Fatalf("status: %s %s %q", st.Phase, st.Conditions[0].Reason, st.cause())
			}
			if c.class == "SourceBusy" && !strings.Contains(st.cause(), "copy-2") {
				t.Fatalf("the cause does not say what the step said: %q", st.cause())
			}
		})
	}
}

func TestExternalRestoreKeepsTheImageRecordedBeforeListing(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	first := e.move()
	if first.StepImage == "" {
		t.Fatal("missing initial step image")
	}
	e.lister.PlatformImage = "registry.example/yoink@sha256:" + strings.Repeat("7", 64)
	e.listed()
	e.move()
	job := e.job("restore")
	found := false
	for _, c := range append(job.Spec.Template.Spec.InitContainers, job.Spec.Template.Spec.Containers...) {
		if len(c.Command) == 1 && c.Command[0] == "/yoink" {
			found = true
			if c.Image != first.StepImage {
				t.Fatalf("restore uses %q after upgrade, want %q", c.Image, first.StepImage)
			}
		}
	}
	if !found {
		t.Fatal("no platform containers")
	}
}
