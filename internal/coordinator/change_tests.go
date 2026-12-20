package coordinator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/contentdigest"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// LabelChangeTest, "true" on a DataSet, has the coordinator prove each change of its procedure with a restore test:
// whenever the procedure's content digest (contentdigest) changes, it tests a restore of the DataSet (ChangeTester).
// LabelChangeTestAttempt on such a restore test, or on the capture before it, is its attempt, 1 or 2;
// AnnotationChangeTestProcedure names the procedure (<kind>/<name>) whose change it proves.
var (
	LabelChangeTest               = api.LabelChangeTest
	LabelChangeTestRecover        = api.LabelChangeTestRecover
	LabelChangeTestAttempt        = api.Key("change-test-attempt")
	AnnotationChangeTestProcedure = api.Key("change-test-procedure")
)

// changeTestScheduled is the value of a change test's label <Domain>/scheduled, on its restore tests and its captures.
const changeTestScheduled = "change-test"

// supersededBy is the start of a change test's stop reason when a newer digest of its procedure superseded it.
const supersededBy = "superseded by digest "

// The stages of a change test, its metrics' label stage: a DataSet of Sealed points is captured, then tested by a
// restore; one of External points is tested by a restore only.
const (
	stageCapture = "capture"
	stageDrill   = "drill"
)

// ChangeTester starts the change tests: per labelled DataSet and content digest of its procedure, under the
// coordinator's own identity like the tiers' restore tests, one restore test. A DataSet of External points tests a
// restore of its newest point, whose restore runs the procedure as it is now. A Sealed point restores with the
// procedure frozen at its capture, which a change does not reach, so a registered DataSet of Sealed points is first
// captured with the current procedure (a change-test Backup, which waits while another Backup of the DataSet runs) and
// then the point that capture sealed is tested by a restore, under the capture's name. Two passes over the same content
// start nothing again (the names carry the digest); a newer digest stops the captures and restore tests of an older one
// that still run, through the normal stop, which ends their steps and releases their copies; a capture or restore test
// that failed with a transient class (failure.Transient) is tried once more as <name>-retry, once per change test, and
// so is a capture that failed while its subject was not Ready, once the subject is Ready again (retryWait).
type ChangeTester struct {
	Platform dynamic.Interface
	// Image is the platform image whose program the change tests' steps run with, repository@sha256: the
	// coordinator's --change-test-platform-image, else its own image.
	Image string
	// CandidateDigestFile supplies a worker digest for change tests in CandidateNamespace only.
	CandidateDigestFile, CandidateNamespace string
	// Identity is the coordinator's username, the requester of the stops it adds.
	Identity string
	Now      func() time.Time
	Log      *slog.Logger
	// CaptureRefused says why the platform refuses a new capture of a data set now, "" when it does not, as for the
	// scheduler's Backups (Storage.CaptureRefused); nil refuses none.
	CaptureRefused func(namespace, name string) string
	// Subjects resolves a DataSet's subject kind and those of its readiness refs: a capture of a DataSet whose subject
	// has never been Ready with them waits as its first slot does (subject_ready.go); nil waits for none.
	Subjects Subjects

	tested, started, finished *metrics.Family
	// waiting are the captures a pass did not start, by why: a held namespace ("held"), a refusing quota ("refused") or a
	// subject that has never been Ready ("subjectNotReady");
	// served as their change tests' results until a pass starts them
	waiting map[string]map[string]string
	// gaveUp are the captures, failed while their subject was not Ready, whose retry was given up, so it is logged once
	gaveUp map[string]bool
}

// Register serves the change tests' metrics: yoink_procedure_tested is 1 for each stage of a change test with its
// result (running, succeeded, failed, superseded or stopped; a capture that waits for a held namespace, a refusing quota or a subject that has never been Ready is held, refused or subjectNotReady); yoink_procedure_test_started_timestamp_seconds and
// yoink_procedure_test_finished_timestamp_seconds are when it was made and ended. Labels: namespace, data_set,
// procedure, digest, restore (the restore test's or the capture's name) and stage (`capture` or `drill`). A change test
// passed when its restore test succeeded; a failed capture or restore test fails it.
func (c *ChangeTester) Register(reg *metrics.Registry) {
	c.tested = reg.New("yoink_procedure_tested", "gauge", "1 for each stage of a change test of a procedure's content digest, by its result.")
	c.started = reg.New("yoink_procedure_test_started_timestamp_seconds", "gauge", "When a stage of a change test of a procedure's content digest was made.")
	c.finished = reg.New("yoink_procedure_test_finished_timestamp_seconds", "gauge", "When a stage of a change test of a procedure's content digest ended.")
}

// changeTest is what the tester reads of one of its restore tests (Restores) or captures (Backups).
type changeTest struct {
	obj     *unstructured.Unstructured
	stage   string
	dataSet string
	digest  string
	phase   string
	class   string
	point   string // a capture's sealed point, a restore test's point
	stopped string // the stop's reason, "" without a stop
	stop    bool
	ended   time.Time
	// notReady is why a failed capture's subject or a readiness ref of its DataSet was not Ready when it failed
	notReady string
}

// readChangeTest reads the fields restore tests and captures share.
func readChangeTest(o *unstructured.Unstructured, stage string) changeTest {
	t := changeTest{obj: o, stage: stage}
	t.dataSet, _, _ = unstructured.NestedString(o.Object, "spec", "dataSetRef", "name")
	t.digest, _, _ = unstructured.NestedString(o.Object, "spec", "changeTest", "digest")
	t.phase, _, _ = unstructured.NestedString(o.Object, "status", "phase")
	if stop, found, _ := unstructured.NestedMap(o.Object, "spec", "stop"); found {
		t.stop = true
		t.stopped, _ = stop["reason"].(string)
	}
	return t
}

// readDrill reads a change test's Restore: its outcome's class and end from the condition Succeeded.
func readDrill(r *unstructured.Unstructured) changeTest {
	t := readChangeTest(r, stageDrill)
	t.point, _, _ = unstructured.NestedString(r.Object, "spec", "recoveryPointRef", "id")
	var status struct {
		Conditions []metav1.Condition `json:"conditions"`
	}
	if api.Decode(r.Object, &status, "status") == nil {
		if cond := meta.FindStatusCondition(status.Conditions, Succeeded); cond != nil && cond.Status != metav1.ConditionUnknown {
			t.class, t.ended = cond.Reason, cond.LastTransitionTime.Time
		}
	}
	return t
}

// readCapture reads a change test's Backup: the point it sealed, a failed run's class (status.reason) and its end.
func readCapture(b *unstructured.Unstructured) changeTest {
	t := readChangeTest(b, stageCapture)
	var status RunStatus
	if api.Decode(b.Object, &status, "status") == nil {
		t.class, t.notReady = status.Reason, status.NotReadyAtFailure
		if status.Point != nil {
			t.point = status.Point.ID
		}
		if status.FinishedAt != nil {
			t.ended = status.FinishedAt.Time
		}
	}
	return t
}

// finished says whether the restore test or capture ended.
func (t changeTest) finished() bool {
	if t.stage == stageCapture {
		return terminal(t.phase)
	}
	return api.RestoreFinished(t.phase)
}

// result is the stage's result as the metric says it.
func (t changeTest) result() string {
	switch {
	case t.phase == api.Succeeded:
		return "succeeded"
	case strings.HasPrefix(t.stopped, supersededBy):
		return "superseded"
	case t.phase == api.RunStopped:
		return "stopped"
	case t.phase == api.Failed:
		return "failed"
	default:
		return "running"
	}
}

// retryable says whether the stage failed transiently on its first attempt and no <name>-retry exists among the
// change test's others. A capture that failed while its subject was not Ready failed transiently, whatever its class.
func (t changeTest) retryable(others ...[]changeTest) bool {
	transient := failure.Transient(failure.Class(t.class)) || t.notReady != ""
	if t.phase != api.Failed || !transient || t.obj.GetLabels()[LabelChangeTestAttempt] != "1" {
		return false
	}
	for _, list := range others {
		if named(list, t.obj.GetName()+"-retry") {
			return false
		}
	}
	return true
}

func named(tests []changeTest, name string) bool {
	for _, t := range tests {
		if t.obj.GetName() == name {
			return true
		}
	}
	return false
}

// Pass starts the change tests the labelled DataSets' current digests need, stops superseded ones, retries a transient
// failure once and serves the metrics.
func (c *ChangeTester) Pass(ctx context.Context) error {
	c.waiting = map[string]map[string]string{}
	if c.gaveUp == nil {
		c.gaveUp = map[string]bool{}
	}
	sets, err := c.Platform.Resource(BoundSets).List(ctx, metav1.ListOptions{LabelSelector: LabelChangeTest + "=true"})
	if err != nil {
		return fmt.Errorf("list change-tested DataSets: %w", err)
	}
	restores, err := c.Platform.Resource(Restores).List(ctx, metav1.ListOptions{LabelSelector: api.Key("scheduled") + "=" + changeTestScheduled})
	if err != nil {
		return fmt.Errorf("list change tests: %w", err)
	}
	backups, err := c.Platform.Resource(Backups).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Backups: %w", err)
	}
	var tests []changeTest
	for i := range restores.Items {
		tests = append(tests, readDrill(&restores.Items[i]))
	}
	active := map[string]string{} // a Backup of each DataSet that runs, as the scheduler keeps it
	for i := range backups.Items {
		b := &backups.Items[i]
		if b.GetLabels()[api.Key("scheduled")] == changeTestScheduled {
			tests = append(tests, readCapture(b))
		}
		dataSet, _, _ := unstructured.NestedString(b.Object, "spec", "dataSetRef", "name")
		if phase, _, _ := unstructured.NestedString(b.Object, "status", "phase"); !terminal(phase) {
			active[b.GetNamespace()+"/"+dataSet] = b.GetName()
		}
	}
	byDataSet := map[string][]changeTest{}
	for _, t := range tests {
		key := t.obj.GetNamespace() + "/" + t.dataSet
		byDataSet[key] = append(byDataSet[key], t)
	}
	// A pass shares its bookkeeping maps, but never changes the configured image.
	candidate := *c
	var errs []error
	if c.CandidateDigestFile != "" {
		candidate.Image, err = candidateImage(c.Image, c.CandidateDigestFile)
		errs = append(errs, err)
	}
	for i := range sets.Items {
		ds := &sets.Items[i]
		tester := c
		if c.CandidateDigestFile != "" && ds.GetNamespace() == c.CandidateNamespace {
			if err != nil {
				continue
			}
			tester = &candidate
		}
		key := ds.GetNamespace() + "/" + ds.GetName()
		errs = append(errs, tester.dataSet(ctx, ds, byDataSet[key], active[key]))
	}
	c.serve(tests)
	return errors.Join(errs...)
}

// dataSet starts, stops and retries one labelled DataSet's change tests; active is a Backup of it that runs, if any.
func (c *ChangeTester) dataSet(ctx context.Context, ds *unstructured.Unstructured, tests []changeTest, active string) error {
	external := false
	if points, _, _ := unstructured.NestedString(ds.Object, "spec", "points"); points == api.PointsExternal {
		external = true
	}
	var kind, name, point string
	if external {
		point, _, _ = unstructured.NestedString(ds.Object, "status", "external", "newestPoint")
		policyName := ds.GetLabels()[LabelExternalPolicy]
		if point == "" || policyName == "" {
			return nil
		}
		policy, err := c.Platform.Resource(Policies).Get(ctx, policyName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		kind, _, _ = unstructured.NestedString(policy.Object, "spec", "procedureRef", "kind")
		name, _, _ = unstructured.NestedString(policy.Object, "spec", "procedureRef", "name")
	} else {
		// Sealed points: only a registered DataSet is captured, with the procedure it binds
		state, _, _ := unstructured.NestedString(ds.Object, "status", "enrollment", "state")
		kind, _, _ = unstructured.NestedString(ds.Object, "spec", "procedureRef", "kind")
		name, _, _ = unstructured.NestedString(ds.Object, "spec", "procedureRef", "name")
		if state != "Registered" || name == "" {
			return nil
		}
	}
	digest, err := LiveContentDigest(ctx, c.Platform, kind, ds.GetNamespace(), name, c.Image)
	if err != nil {
		c.warn(ds, "no content digest: "+err.Error())
		return nil
	}
	procedure := kind + "/" + name
	var errs []error
	var drills, captures []changeTest
	for _, t := range tests {
		switch {
		case t.digest != digest:
			if !t.stop && !t.finished() {
				errs = append(errs, c.stop(ctx, t, supersededBy+digest))
			}
		case t.stage == stageCapture:
			captures = append(captures, t)
		default:
			drills = append(drills, t)
		}
	}
	if external {
		if len(drills) == 0 {
			errs = append(errs, c.drill(ctx, ds, changeTestName(ds.GetName(), digest), procedure, digest, point, 1))
		}
	} else {
		errs = append(errs, c.sealed(ctx, ds, drills, captures, active, procedure, digest))
	}
	for _, t := range drills {
		if t.retryable(drills, captures) {
			// a restore test of a Sealed point retries the point its capture sealed, one of an External point the
			// newest point
			retryPoint := t.point
			if external {
				retryPoint = point
			}
			errs = append(errs, c.drill(ctx, ds, t.obj.GetName()+"-retry", procedure, digest, retryPoint, 2))
		}
	}
	return errors.Join(errs...)
}

// sealed captures a DataSet of Sealed points for the current digest when nothing of it exists yet, retries a capture
// that failed transiently and tests a restore of the point each capture of the digest sealed, under the capture's name
// and attempt. A capture waits while active, another Backup of the DataSet, runs.
func (c *ChangeTester) sealed(ctx context.Context, ds *unstructured.Unstructured, drills, captures []changeTest, active, procedure, digest string) error {
	var errs []error
	// capture makes the change test's capture name; failed is the capture it retries, nil for a first one
	capture := func(name string, attempt int, failed *changeTest) {
		// a held namespace or a refusing quota gets no capture, as it gets no scheduled Backup: its Pods would meet the
		// hold, its point the quota
		why, err := (&Scheduler{Platform: c.Platform}).holds()(ctx, ds.GetNamespace())
		result := "held"
		if err != nil {
			errs = append(errs, err)
			return
		}
		if why == "" && c.CaptureRefused != nil {
			why, result = c.CaptureRefused(ds.GetNamespace(), ds.GetName()), "refused"
		}
		if why == "" {
			// the first backup of a new data set, which a change test's capture may be, waits for its subject as the
			// first slot does, and the retry of one that failed while its subject was not Ready waits for it again
			giveUp := false
			if failed != nil && failed.notReady != "" {
				why, giveUp, err = c.retryWait(ctx, ds, *failed)
			} else {
				why, err = c.subjectWait(ctx, ds)
			}
			result = "subjectNotReady"
			if err != nil {
				errs = append(errs, err)
				return
			}
			if giveUp {
				return
			}
		}
		if why != "" {
			if c.Log != nil {
				c.Log.Info("change test: the capture "+name+" waits: "+why, "namespace", ds.GetNamespace(), "data_set", ds.GetName())
			}
			_, proc, _ := strings.Cut(procedure, "/")
			c.waiting[ds.GetNamespace()+"/"+name+"/capture"] = map[string]string{"namespace": ds.GetNamespace(), "data_set": ds.GetName(), "procedure": proc,
				"digest": digest, "restore": name, "stage": "capture", "result": result}
			return
		}
		if active != "" {
			if c.Log != nil {
				c.Log.Info("change test: the capture "+name+" waits for Backup "+active+" of the DataSet", "namespace", ds.GetNamespace(), "data_set", ds.GetName())
			}
			return
		}
		errs = append(errs, c.capture(ctx, ds, name, procedure, digest, attempt))
	}
	if len(captures) == 0 && len(drills) == 0 {
		capture(changeTestName(ds.GetName(), digest), 1, nil)
	}
	for _, t := range captures {
		attempt := 1
		if t.obj.GetLabels()[LabelChangeTestAttempt] == "2" {
			attempt = 2
		}
		switch {
		case t.phase == api.Succeeded && t.point != "" && !named(drills, t.obj.GetName()):
			errs = append(errs, c.drill(ctx, ds, t.obj.GetName(), procedure, digest, t.point, attempt))
		case t.retryable(captures, drills):
			capture(t.obj.GetName()+"-retry", 2, &t)
		}
	}
	return errors.Join(errs...)
}

// subjectWait says why a change-test capture of the DataSet waits for its subject, as a first slot would: its subject,
// with its readiness refs, has never been Ready and the data set has no point. "" when it does not wait.
func (c *ChangeTester) subjectWait(ctx context.Context, ds *unstructured.Unstructured) (string, error) {
	if c.Subjects == nil || dataSetSubject(ds).Name == "" || subjectWasReady(ds) {
		return "", nil
	}
	runs, err := c.Platform.Resource(Backups).Namespace(ds.GetNamespace()).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	if !firstSlotWaits(ds, api.NewestPoint(runs.Items, ds.GetNamespace(), ds.GetName())) {
		return "", nil
	}
	ready, err := dataSetReadiness(ctx, c.Platform, c.Subjects, ds, c.Now())
	if err != nil || ready.Ready {
		return "", err
	}
	return "the subject has never been Ready: " + ready.Why, nil
}

// retryWait says why the retry of a capture that failed while its DataSet's subject or a readiness ref was not Ready
// waits: while one of them is still not Ready, for as long as a first slot would, the tier's captureEvery after the
// failure. "" once all of them are Ready. giveUp once that time passed without the retry: the change test ends failed,
// as it would never end if it waited for good. Without Subjects to read the retry does not wait; without a tier it
// is not made.
func (c *ChangeTester) retryWait(ctx context.Context, ds *unstructured.Unstructured, failed changeTest) (why string, giveUp bool, err error) {
	if c.Subjects == nil {
		return "", false, nil
	}
	ended := failed.ended
	if ended.IsZero() {
		ended = failed.obj.GetCreationTimestamp().Time
	}
	every, err := c.captureEvery(ctx, ds)
	if err != nil {
		return "", false, err
	}
	now, end := c.Now(), ended.Add(every)
	if !now.Before(end) {
		key := failed.obj.GetNamespace() + "/" + failed.obj.GetName()
		if !c.gaveUp[key] {
			c.gaveUp[key] = true
			c.warn(ds, fmt.Sprintf("the capture %s, which failed while %s, is not retried: its subject was not Ready again within %s of the failure",
				failed.obj.GetName(), failed.notReady, every))
		}
		return "", true, nil
	}
	ready, err := dataSetReadiness(ctx, c.Platform, c.Subjects, ds, now)
	if err != nil || ready.Ready {
		return "", false, err
	}
	return fmt.Sprintf("the capture %s failed while %s; it is retried once all are Ready, or not at all after %s, and now %s",
		failed.obj.GetName(), failed.notReady, end.UTC().Format(time.RFC3339), ready.Why), false, nil
}

// captureEvery is the cadence of the tier the DataSet's enrollment assigns; 0 for a DataSet without one.
func (c *ChangeTester) captureEvery(ctx context.Context, ds *unstructured.Unstructured) (time.Duration, error) {
	name, _, _ := unstructured.NestedString(ds.Object, "status", "enrollment", "tier")
	if name == "" {
		return 0, nil
	}
	tier, err := c.Platform.Resource(api.BackupTiers).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("tier %s: %w", name, err)
	}
	every, _, _ := unstructured.NestedString(tier.Object, "spec", "captureEvery")
	d, err := api.ParseCadence(every)
	if err != nil {
		return 0, fmt.Errorf("tier %s: %w", name, err)
	}
	return d, nil
}

// changeTestName is a DataSet's change test of one digest: the DataSet's name and the digest's first 40 bits.
func changeTestName(dataSet, digest string) string {
	suffix := "-change-" + strings.TrimPrefix(digest, "sha256:")[:10]
	if len(dataSet)+len(suffix)+len("-retry") > 253 {
		dataSet = dataSet[:253-len(suffix)-len("-retry")]
	}
	return dataSet + suffix
}

// drill creates a change test's restore test of one point.
func (c *ChangeTester) drill(ctx context.Context, ds *unstructured.Unstructured, name, procedure, digest, point string, attempt int) error {
	spec := map[string]any{
		"mode": api.ModeDrill, "dataSetRef": map[string]any{"name": ds.GetName()}, "recoveryPointRef": map[string]any{"id": point},
		"changeTest": map[string]any{"digest": digest, "stepImage": c.Image},
	}
	recovers, err := c.recovers(ctx, ds, procedure)
	if err != nil {
		return err
	}
	if recovers {
		// a disposable fixture that opted in: its store is overwritten with the point, after the point's restore test,
		// and nothing of it is kept
		spec["mode"], spec["finalPoint"] = api.ModeRecover, api.FinalPointSkip
		spec["reason"] = "the change test of " + procedure + " " + digest + " recovers its fixture"
	}
	return c.create(ctx, ds, Restores, "Restore", name, procedure, attempt, spec)
}

// recovers reports whether a change test of the DataSet recovers its point over the store instead of testing a restore
// of it: the DataSet opts in (LabelChangeTestRecover) and its procedure (<kind>/<name>) declares recover now.
func (c *ChangeTester) recovers(ctx context.Context, ds *unstructured.Unstructured, procedure string) (bool, error) {
	if ds.GetLabels()[LabelChangeTestRecover] != "true" {
		return false, nil
	}
	kind, name, _ := strings.Cut(procedure, "/")
	var procs dynamic.ResourceInterface = c.Platform.Resource(ClusterProcedures)
	if kind == "BackupProcedure" {
		procs = c.Platform.Resource(NamespacedProcedures).Namespace(ds.GetNamespace())
	}
	proc, err := procs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	declared, err := enrollment.Recover(proc)
	return err == nil && declared != nil, nil
}

// capture creates a change test's capture Backup.
func (c *ChangeTester) capture(ctx context.Context, ds *unstructured.Unstructured, name, procedure, digest string, attempt int) error {
	return c.create(ctx, ds, Backups, "Backup", name, procedure, attempt, map[string]any{
		"dataSetRef": map[string]any{"name": ds.GetName()}, "trigger": changeTestScheduled,
		"changeTest": map[string]any{"digest": digest, "stepImage": c.Image},
	})
}

func (c *ChangeTester) create(ctx context.Context, ds *unstructured.Unstructured, resource schema.GroupVersionResource, kind, name, procedure string, attempt int, spec map[string]any) error {
	run := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": resource.GroupVersion().String(), "kind": kind,
		"metadata": map[string]any{
			"namespace": ds.GetNamespace(), "name": name,
			"labels":          map[string]any{api.Key("scheduled"): changeTestScheduled, LabelChangeTestAttempt: fmt.Sprint(attempt)},
			"annotations":     map[string]any{AnnotationChangeTestProcedure: procedure},
			"ownerReferences": dataSetOwner(ds),
		},
		"spec": spec,
	}}
	_, err := c.Platform.Resource(resource).Namespace(ds.GetNamespace()).Create(ctx, run, metav1.CreateOptions{})
	switch {
	case err == nil || apierrors.IsAlreadyExists(err):
		return nil
	case apierrors.IsForbidden(err) || apierrors.IsInvalid(err):
		c.warn(ds, "the change test was refused: "+refusalMessage(err))
		return nil
	default:
		return err
	}
}

// stop adds the coordinator's stop to a change test's restore test or capture that still runs.
func (c *ChangeTester) stop(ctx context.Context, t changeTest, reason string) error {
	resource := Restores
	if t.stage == stageCapture {
		resource = Backups
	}
	patch := fmt.Appendf(nil, `{"spec":{"stop":{"requestedBy":%q,"reason":%q}}}`, c.Identity, reason)
	_, err := c.Platform.Resource(resource).Namespace(t.obj.GetNamespace()).Patch(ctx, t.obj.GetName(), types.MergePatchType, patch, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (c *ChangeTester) warn(ds *unstructured.Unstructured, message string) {
	if c.Log != nil {
		c.Log.Warn("change test: "+message, "namespace", ds.GetNamespace(), "data_set", ds.GetName())
	}
}

// serve replaces the metrics with the change tests' restore tests and captures the pass found.
func (c *ChangeTester) serve(tests []changeTest) {
	if c.tested == nil {
		return
	}
	tested, testedLabels := map[string]float64{}, map[string]map[string]string{}
	started, startedLabels := map[string]float64{}, map[string]map[string]string{}
	finished, finishedLabels := map[string]float64{}, map[string]map[string]string{}
	for _, t := range tests {
		_, procedure, _ := strings.Cut(t.obj.GetAnnotations()[AnnotationChangeTestProcedure], "/")
		labels := map[string]string{"namespace": t.obj.GetNamespace(), "data_set": t.dataSet, "procedure": procedure, "digest": t.digest,
			"restore": t.obj.GetName(), "stage": t.stage}
		key := t.obj.GetNamespace() + "/" + t.obj.GetName() + "/" + t.stage
		started[key], startedLabels[key] = float64(t.obj.GetCreationTimestamp().Unix()), labels
		if !t.ended.IsZero() && t.finished() {
			finished[key], finishedLabels[key] = float64(t.ended.Unix()), labels
		}
		withResult := map[string]string{"result": t.result()}
		for k, v := range labels {
			withResult[k] = v
		}
		tested[key], testedLabels[key] = 1, withResult
	}
	for key, labels := range c.waiting {
		if _, made := tested[key]; !made {
			tested[key], testedLabels[key] = 1, labels
		}
	}
	c.tested.Replace(tested, testedLabels)
	c.started.Replace(started, startedLabels)
	c.finished.Replace(finished, finishedLabels)
}

// LiveContentDigest is the content digest (contentdigest) of a procedure as the cluster holds it now, with the runtimes
// it references (a BackupRuntime in namespace, the DataSet's) and the platform image its steps run with. A
// BackupProcedure is read in namespace too.
func LiveContentDigest(ctx context.Context, platform dynamic.Interface, kind, namespace, name, image string) (string, error) {
	var proc *unstructured.Unstructured
	var err error
	procNamespace := ""
	switch kind {
	case "ClusterBackupProcedure":
		proc, err = platform.Resource(ClusterProcedures).Get(ctx, name, metav1.GetOptions{})
	case "BackupProcedure":
		procNamespace = namespace
		proc, err = platform.Resource(NamespacedProcedures).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	default:
		return "", fmt.Errorf("procedure kind %q", kind)
	}
	if err != nil {
		return "", fmt.Errorf("procedure %s: %w", name, err)
	}
	spec, _, _ := unstructured.NestedMap(proc.Object, "spec")
	var runtimes []contentdigest.Object
	for _, ref := range contentdigest.RuntimeRefs(spec) {
		var rt *unstructured.Unstructured
		ns := ""
		switch ref.Kind {
		case "ClusterBackupRuntime":
			rt, err = platform.Resource(Runtimes).Get(ctx, ref.Name, metav1.GetOptions{})
		case "BackupRuntime":
			ns = namespace
			rt, err = platform.Resource(NamespacedRuntimes).Namespace(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
		default:
			return "", fmt.Errorf("runtime kind %q", ref.Kind)
		}
		if err != nil {
			return "", fmt.Errorf("runtime %s: %w", ref.Name, err)
		}
		rtSpec, _, _ := unstructured.NestedMap(rt.Object, "spec")
		runtimes = append(runtimes, contentdigest.Object{Kind: ref.Kind, Namespace: ns, Name: ref.Name, Spec: rtSpec})
	}
	return contentdigest.Of(contentdigest.Object{Kind: kind, Namespace: procNamespace, Name: name, Spec: spec}, runtimes, image)
}
