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
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// LabelChangeTest, "true" on a DataSet, has the coordinator prove each change of its procedure with a restore test:
// whenever the procedure's content digest (contentdigest) changes, it starts one drill of the DataSet's newest point.
// LabelChangeTestAttempt on such a drill is its attempt, 1 or 2; AnnotationChangeTestProcedure names the procedure
// (<kind>/<name>) whose change it proves.
var (
	LabelChangeTest               = api.LabelChangeTest
	LabelChangeTestAttempt        = api.Key("change-test-attempt")
	AnnotationChangeTestProcedure = api.Key("change-test-procedure")
)

// changeTestScheduled is the value of a change test's label <Domain>/scheduled.
const changeTestScheduled = "change-test"

// supersededBy is the start of a change test's stop reason when a newer digest of its procedure superseded it.
const supersededBy = "superseded by digest "

// ChangeTester starts the change tests: one drill per labelled DataSet and content digest of its procedure, under the
// coordinator's own identity like the tiers' restore tests. Two passes over the same content start nothing again (the
// drill's name carries the digest); a newer digest stops the drills of an older one that still run, through the normal
// stop, which ends their steps and releases their copies; a drill that failed with a transient class (failure.Transient)
// is tried once more. Only DataSets of External points are tested: their restore runs the procedure as it is now, while a
// Sealed point restores with the procedure it was captured with, which a change does not reach.
type ChangeTester struct {
	Platform dynamic.Interface
	// Image is the platform image whose program the change tests' steps run with, repository@sha256: the
	// coordinator's --change-test-platform-image, else its own image.
	Image string
	// Identity is the coordinator's username, the requester of the stops it adds.
	Identity string
	Now      func() time.Time
	Log      *slog.Logger

	tested, started, finished *metrics.Family
}

// Register serves the change tests' metrics: yoink_procedure_tested is 1 for each change test with its result
// (running, succeeded, failed, superseded or stopped); yoink_procedure_test_started_timestamp_seconds and
// yoink_procedure_test_finished_timestamp_seconds are when it was made and ended. Labels: namespace, data_set,
// procedure, digest and restore.
func (c *ChangeTester) Register(reg *metrics.Registry) {
	c.tested = reg.New("yoink_procedure_tested", "gauge", "1 for each change test of a procedure's content digest, by its result.")
	c.started = reg.New("yoink_procedure_test_started_timestamp_seconds", "gauge", "When a change test of a procedure's content digest was made.")
	c.finished = reg.New("yoink_procedure_test_finished_timestamp_seconds", "gauge", "When a change test of a procedure's content digest ended.")
}

// changeTest is what the tester reads of one of its drills.
type changeTest struct {
	obj     *unstructured.Unstructured
	dataSet string
	digest  string
	phase   string
	class   string
	stopped string // the stop's reason, "" without a stop
	stop    bool
	ended   time.Time
}

func readChangeTest(r *unstructured.Unstructured) changeTest {
	t := changeTest{obj: r}
	t.dataSet, _, _ = unstructured.NestedString(r.Object, "spec", "dataSetRef", "name")
	t.digest, _, _ = unstructured.NestedString(r.Object, "spec", "changeTest", "digest")
	t.phase, _, _ = unstructured.NestedString(r.Object, "status", "phase")
	if stop, found, _ := unstructured.NestedMap(r.Object, "spec", "stop"); found {
		t.stop = true
		t.stopped, _ = stop["reason"].(string)
	}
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

// result is the change test's result as the metric says it.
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

// Pass starts the change tests the labelled DataSets' current digests need, stops superseded ones, retries a transient
// failure once and serves the metrics.
func (c *ChangeTester) Pass(ctx context.Context) error {
	sets, err := c.Platform.Resource(BoundSets).List(ctx, metav1.ListOptions{LabelSelector: LabelChangeTest + "=true"})
	if err != nil {
		return fmt.Errorf("list change-tested DataSets: %w", err)
	}
	restores, err := c.Platform.Resource(Restores).List(ctx, metav1.ListOptions{LabelSelector: api.Key("scheduled") + "=" + changeTestScheduled})
	if err != nil {
		return fmt.Errorf("list change tests: %w", err)
	}
	byDataSet := map[string][]changeTest{}
	for i := range restores.Items {
		t := readChangeTest(&restores.Items[i])
		key := restores.Items[i].GetNamespace() + "/" + t.dataSet
		byDataSet[key] = append(byDataSet[key], t)
	}
	var errs []error
	for i := range sets.Items {
		errs = append(errs, c.dataSet(ctx, &sets.Items[i], byDataSet[sets.Items[i].GetNamespace()+"/"+sets.Items[i].GetName()]))
	}
	c.serve(restores.Items)
	return errors.Join(errs...)
}

// dataSet starts, stops and retries one labelled DataSet's change tests.
func (c *ChangeTester) dataSet(ctx context.Context, ds *unstructured.Unstructured, tests []changeTest) error {
	if points, _, _ := unstructured.NestedString(ds.Object, "spec", "points"); points != api.PointsExternal {
		c.warn(ds, "change tests run on DataSets of External points only")
		return nil
	}
	point, _, _ := unstructured.NestedString(ds.Object, "status", "external", "newestPoint")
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
	kind, _, _ := unstructured.NestedString(policy.Object, "spec", "procedureRef", "kind")
	name, _, _ := unstructured.NestedString(policy.Object, "spec", "procedureRef", "name")
	digest, err := LiveContentDigest(ctx, c.Platform, kind, ds.GetNamespace(), name, c.Image)
	if err != nil {
		c.warn(ds, "no content digest: "+err.Error())
		return nil
	}
	var errs []error
	current := false
	for _, t := range tests {
		if t.digest == digest {
			current = true
			continue
		}
		if !t.stop && !api.RestoreFinished(t.phase) {
			errs = append(errs, c.stop(ctx, t.obj, supersededBy+digest))
		}
	}
	if !current {
		errs = append(errs, c.create(ctx, ds, changeTestName(ds.GetName(), digest), kind+"/"+name, digest, point, 1))
	}
	for _, t := range tests {
		if t.digest == digest && t.phase == api.Failed && failure.Transient(failure.Class(t.class)) && t.obj.GetLabels()[LabelChangeTestAttempt] == "1" &&
			!retried(tests, t.obj.GetName()) {
			errs = append(errs, c.create(ctx, ds, t.obj.GetName()+"-retry", kind+"/"+name, digest, point, 2))
		}
	}
	return errors.Join(errs...)
}

func retried(tests []changeTest, name string) bool {
	for _, t := range tests {
		if t.obj.GetName() == name+"-retry" {
			return true
		}
	}
	return false
}

// changeTestName is a DataSet's change test of one digest: the DataSet's name and the digest's first 40 bits.
func changeTestName(dataSet, digest string) string {
	suffix := "-change-" + strings.TrimPrefix(digest, "sha256:")[:10]
	if len(dataSet)+len(suffix)+len("-retry") > 253 {
		dataSet = dataSet[:253-len(suffix)-len("-retry")]
	}
	return dataSet + suffix
}

func (c *ChangeTester) create(ctx context.Context, ds *unstructured.Unstructured, name, procedure, digest, point string, attempt int) error {
	restore := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": Restores.GroupVersion().String(), "kind": "Restore",
		"metadata": map[string]any{
			"namespace": ds.GetNamespace(), "name": name,
			"labels":          map[string]any{api.Key("scheduled"): changeTestScheduled, LabelChangeTestAttempt: fmt.Sprint(attempt)},
			"annotations":     map[string]any{AnnotationChangeTestProcedure: procedure},
			"ownerReferences": dataSetOwner(ds),
		},
		"spec": map[string]any{"mode": api.ModeDrill, "dataSetRef": map[string]any{"name": ds.GetName()}, "recoveryPointRef": map[string]any{"id": point},
			"changeTest": map[string]any{"digest": digest, "stepImage": c.Image}},
	}}
	_, err := c.Platform.Resource(Restores).Namespace(ds.GetNamespace()).Create(ctx, restore, metav1.CreateOptions{})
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

// stop adds the coordinator's stop to a change test that still runs.
func (c *ChangeTester) stop(ctx context.Context, r *unstructured.Unstructured, reason string) error {
	patch := fmt.Appendf(nil, `{"spec":{"stop":{"requestedBy":%q,"reason":%q}}}`, c.Identity, reason)
	_, err := c.Platform.Resource(Restores).Namespace(r.GetNamespace()).Patch(ctx, r.GetName(), types.MergePatchType, patch, metav1.PatchOptions{})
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

// serve replaces the metrics with the change tests the pass found.
func (c *ChangeTester) serve(restores []unstructured.Unstructured) {
	if c.tested == nil {
		return
	}
	tested, testedLabels := map[string]float64{}, map[string]map[string]string{}
	started, startedLabels := map[string]float64{}, map[string]map[string]string{}
	finished, finishedLabels := map[string]float64{}, map[string]map[string]string{}
	for i := range restores {
		t := readChangeTest(&restores[i])
		_, procedure, _ := strings.Cut(restores[i].GetAnnotations()[AnnotationChangeTestProcedure], "/")
		labels := map[string]string{"namespace": restores[i].GetNamespace(), "data_set": t.dataSet, "procedure": procedure, "digest": t.digest, "restore": restores[i].GetName()}
		key := restores[i].GetNamespace() + "/" + restores[i].GetName()
		started[key], startedLabels[key] = float64(restores[i].GetCreationTimestamp().Unix()), labels
		if !t.ended.IsZero() && api.RestoreFinished(t.phase) {
			finished[key], finishedLabels[key] = float64(t.ended.Unix()), labels
		}
		withResult := map[string]string{"result": t.result()}
		for k, v := range labels {
			withResult[k] = v
		}
		tested[key], testedLabels[key] = 1, withResult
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
