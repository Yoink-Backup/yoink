package coordinator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	drills "github.com/Yoink-Backup/yoink/internal/drill"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The procedures' resources, beside the runtimes' (Runtimes, NamespacedRuntimes).
var (
	ClusterProcedures    = api.DataSets.GroupVersion().WithResource("clusterbackupprocedures")
	NamespacedProcedures = api.DataSets.GroupVersion().WithResource("backupprocedures")
)

// The results of a replacement check (api's ReplacementCheck).
const (
	CheckPending   = "Pending"
	CheckRunning   = "Running"
	CheckSucceeded = "Succeeded"
	CheckFailed    = "Failed"
	CheckSkipped   = "Skipped"
)

// replacementLabel marks a replacement check's Restore, with a digest of what it checks.
const replacementLabel = "replacement-check"

// Replacements proves replacements (spec.replaces) on the points they take over. Whenever a procedure or a runtime
// declares a replacement, new or changed (its generation), the coordinator lists, per data set, the points frozen with
// each replaced procedure generation or runtime image and starts a restore test (a Restore of mode `drill` into the
// isolated target, as the tiers' tests) of the oldest stored one (StoredPoints) and of the newest one of a succeeded
// Backup, one at a time in the cluster. A data set whose tier runs no restore tests is skipped, as the tier decides.
// While the oldest stored points cannot be read, no check of the declaration starts. The declaration's
// status records each check and the condition ReplacementsVerified; the metric yoink_replacement_checks_failed counts
// the failed ones per declaration.
type Replacements struct {
	*Runner
	Failed     *metrics.Family
	Points     StoredPoints
	objectSets map[string]bool // by frozen procedure spec digest, for as long as a point retains it
	stored     map[string]storedAnswer
}

// storedAnswer is what the broker last said of a data set's (<namespace>/<name>) stored points.
type storedAnswer struct {
	at     time.Time
	points []frozenPoint // oldest first
	why    string
	err    error
}

// storedFresh is how long the broker's answer about a data set serves: for one, the broker reads each kept catalog.
const storedFresh = time.Hour

// unstored begins what the condition ReplacementsVerified adds where a check's oldest point is that of the Backups
// alone.
const unstored = " The oldest points checked are those of the Backup runs, not of the stored points: "

// NewReplacementMetrics registers the replacement checks' family.
func NewReplacementMetrics(reg *metrics.Registry) *metrics.Family {
	return reg.New("yoink_replacement_checks_failed", "gauge",
		"Per procedure or runtime that declares replacements, the restore tests of points it takes over that failed.")
}

// StoredPoints names, of the sealed points a data set's repository surely keeps long enough for a restore test, the oldest
// of each set of frozen declarations; why is why it cannot tell (BrokerCatalogs.OldestPoints).
type StoredPoints interface {
	OldestPoints(ctx context.Context, namespace, dataSet string) (points []broker.OldestPoint, why string, err error)
}

// replacer is a procedure or runtime that declares replacements, as the checks read it.
type replacer struct {
	obj      *unstructured.Unstructured
	resource schema.GroupVersionResource
}

func (d replacer) key() string {
	return d.obj.GetKind() + "/" + d.obj.GetNamespace() + "/" + d.obj.GetName()
}

// frozenPoint is a sealed point with what it froze: a succeeded Backup's, or one the broker names (stored).
type frozenPoint struct {
	namespace, dataSet, id, run string
	started                     time.Time
	status                      RunStatus
	stored                      bool
}

// Pass moves the checks once: it records ended Restores, plans the checks of new declarations and starts the next one.
func (r *Replacements) Pass(ctx context.Context) error {
	var decls []replacer
	for _, gvr := range []schema.GroupVersionResource{ClusterProcedures, NamespacedProcedures, Runtimes, NamespacedRuntimes} {
		list, err := r.Platform.Resource(gvr).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		for i := range list.Items {
			d := replacer{&list.Items[i], gvr}
			if replaces, _, _ := unstructured.NestedSlice(d.obj.Object, "spec", "replaces"); len(replaces) > 0 {
				decls = append(decls, d)
			} else if err := r.withdraw(ctx, d); err != nil {
				r.Log.Error("the withdrawn replacement checks' status", "declaration", d.key(), "error", err)
			}
		}
	}
	if len(decls) == 0 {
		r.objectSets, r.stored = nil, nil
		r.Failed.Replace(nil, nil)
		return nil
	}
	points, err := r.points(ctx)
	if err != nil {
		return err
	}
	testing, sealed, err := r.testingTiers(ctx)
	if err != nil {
		return err
	}
	running := false
	statuses := make([]api.ReplacementStatusView, len(decls))
	notes, unpicked := make([]string, len(decls)), make([]string, len(decls))
	for i, d := range decls {
		statuses[i] = r.read(d)
		if statuses[i].ObservedGeneration != d.obj.GetGeneration() {
			var checks []api.ReplacementCheckView
			checks, notes[i], unpicked[i] = r.plan(ctx, d, points, testing, sealed)
			statuses[i] = api.ReplacementStatusView{ObservedGeneration: d.obj.GetGeneration(), ReplacementChecks: checks}
			if unpicked[i] != "" {
				// no generation observed: the next pass plans again
				statuses[i] = api.ReplacementStatusView{}
			}
		} else {
			if err := r.progress(ctx, &statuses[i]); err != nil {
				return err
			}
			statuses[i].ReplacementChecks = r.stillTakenOver(ctx, d, points, statuses[i].ReplacementChecks)
		}
		running = running || slices.ContainsFunc(statuses[i].ReplacementChecks, func(c api.ReplacementCheckView) bool { return c.Result == CheckRunning })
	}
	values, labelSets := map[string]float64{}, map[string]map[string]string{}
	for i, d := range decls {
		if !running {
			if j := slices.IndexFunc(statuses[i].ReplacementChecks, func(c api.ReplacementCheckView) bool { return c.Result == CheckPending }); j >= 0 {
				if err := r.start(ctx, d, &statuses[i].ReplacementChecks[j]); err != nil {
					return err
				}
				running = true
			}
		}
		failed := 0
		for _, c := range statuses[i].ReplacementChecks {
			if c.Result == CheckFailed {
				failed++
			}
		}
		values[d.key()] = float64(failed)
		labelSets[d.key()] = map[string]string{"kind": d.obj.GetKind(), "namespace": d.obj.GetNamespace(), "name": d.obj.GetName()}
		if err := r.write(ctx, d, statuses[i], notes[i], unpicked[i]); err != nil {
			r.Log.Error("the replacement checks' status", "declaration", d.key(), "error", err)
		}
	}
	r.Failed.Replace(values, labelSets)
	return nil
}

// points are the sealed points of the cluster's succeeded Backups.
func (r *Replacements) points(ctx context.Context) ([]frozenPoint, error) {
	list, err := r.Platform.Resource(Backups).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	retained := map[string]bool{}
	var out []frozenPoint
	for _, item := range list.Items {
		var s RunStatus
		if err := api.Decode(item.Object, &s, "status"); err != nil || s.Phase != PhaseSucceeded || s.Point == nil || s.Point.ID == "" {
			continue
		}
		var spec struct {
			DataSetRef struct {
				Name string `json:"name"`
			} `json:"dataSetRef"`
		}
		_ = api.Decode(item.Object, &spec, "spec")
		if f := s.Procedure; f != nil {
			if old, ok := r.objectSets[f.Digest]; ok {
				retained[f.Digest] = old
			}
		}
		started := item.GetCreationTimestamp().Time
		if s.StartedAt != nil {
			started = s.StartedAt.Time
		}
		out = append(out, frozenPoint{namespace: item.GetNamespace(), dataSet: spec.DataSetRef.Name, id: s.Point.ID, run: s.Point.Run, started: started, status: s})
	}
	r.objectSets = retained
	slices.SortFunc(out, func(a, b frozenPoint) int { return a.started.Compare(b.started) })
	return out, nil
}

// testingTiers are the data sets (<namespace>/<name>) whose tier runs restore tests, and of those the ones with sealed
// points, whose repository the broker reads.
func (r *Replacements) testingTiers(ctx context.Context) (map[string]bool, []string, error) {
	sets, err := r.Platform.Resource(api.DataSets).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}
	tiers := map[string]bool{}
	out := map[string]bool{}
	var sealed []string
	for _, ds := range sets.Items {
		tier, _, _ := unstructured.NestedString(ds.Object, "status", "enrollment", "tier")
		if tier == "" {
			continue
		}
		tests, seen := tiers[tier]
		if !seen {
			t, err := r.Platform.Resource(api.BackupTiers).Get(ctx, tier, metav1.GetOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, nil, err
			}
			if t != nil {
				rules, _, _ := unstructured.NestedSlice(t.Object, "spec", "restoreTests")
				tests = len(rules) > 0
			}
			tiers[tier] = tests
		}
		name := ds.GetNamespace() + "/" + ds.GetName()
		out[name] = tests
		if points, _, _ := unstructured.NestedString(ds.Object, "spec", "points"); tests && points != api.PointsExternal {
			sealed = append(sealed, name)
		}
	}
	return out, sealed, nil
}

// oldestStored is what the broker says of a data set's (<namespace>/<name>) stored points, asked again after
// storedFresh, and after pickRetry when it failed.
func (r *Replacements) oldestStored(ctx context.Context, dataSet string) storedAnswer {
	a, ok := r.stored[dataSet]
	fresh := storedFresh
	if a.err != nil {
		fresh = pickRetry
	}
	if ok && r.Now().Sub(a.at) < fresh {
		return a
	}
	namespace, name, _ := strings.Cut(dataSet, "/")
	points, why, err := r.Points.OldestPoints(ctx, namespace, name)
	a = storedAnswer{at: r.Now(), why: why, err: err}
	if err != nil {
		r.Log.Error("the oldest stored points", "dataSet", dataSet, "error", err)
	}
	for _, p := range points {
		started, _ := repository.RunTime(p.Run)
		a.points = append(a.points, frozenPoint{namespace: namespace, dataSet: name, id: p.Point, run: p.Run, started: started, stored: true,
			status: RunStatus{Procedure: p.Procedure, Runtimes: p.Runtimes}})
	}
	slices.SortFunc(a.points, func(a, b frozenPoint) int { return a.started.Compare(b.started) })
	if r.stored == nil {
		r.stored = map[string]storedAnswer{}
	}
	r.stored[dataSet] = a
	return a
}

// objectSetPoint recognizes the retired archive format by the artifact that made the seal write
// objectsets/ entries. Read the original procedure, before any replacement. A catalog read failure
// proves nothing about the format, so leave the point subject to the normal restore check.
func (r *Replacements) objectSetPoint(ctx context.Context, p frozenPoint) bool {
	f := p.status.Procedure
	if f != nil {
		if old, ok := r.objectSets[f.Digest]; ok {
			return old
		}
	}
	declared, err := r.Catalogs.PointCatalog(ctx, p.namespace, p.dataSet, p.id)
	if err != nil {
		return false
	}
	var c enrollment.CaptureCatalog
	if json.Unmarshal(declared.Catalog, &c) != nil || c.Procedure == nil {
		return false
	}
	artifacts, _, _ := unstructured.NestedMap(c.Procedure.Object, "spec", "artifacts")
	old := false
	for _, a := range artifacts {
		if artifact, ok := a.(map[string]any); ok && artifact["type"] == "versionedObjectSet" {
			old = true
			break
		}
	}
	if digest, err := procedure.SpecDigest(c.Procedure); err == nil && f != nil && f.Digest == digest {
		r.objectSets[digest] = old
	}
	return old
}

// stillTakenOver keeps the recorded checks of a declaration whose generation is unchanged that test a point it still
// takes over, or that are running (their Restore ends first). A check of a point it no longer takes over, recorded by
// an earlier build's matching or of a point gone since, says nothing about the declaration any more and is dropped,
// so its failure stops counting; no check is added. An oldest point outlives its Backup: a passed check of it stays, a
// failed one while the repository still holds the point as the oldest, and a pending one moves to the point that is the
// oldest now.
func (r *Replacements) stillTakenOver(ctx context.Context, d replacer, points []frozenPoint, checks []api.ReplacementCheckView) []api.ReplacementCheckView {
	var kept []api.ReplacementCheckView
	for _, c := range checks {
		if c.Result == CheckRunning {
			kept = append(kept, c)
			continue
		}
		if i := slices.IndexFunc(points, func(p frozenPoint) bool { return p.namespace+"/"+p.dataSet == c.DataSet && p.id == c.Point }); i >= 0 {
			if r.replaced(d, points[i]) == c.Replaced && !r.objectSetPoint(ctx, points[i]) {
				kept = append(kept, c)
			}
			continue
		}
		if c.Which != "oldest" || c.Result == CheckSkipped {
			continue
		}
		if c.Result != CheckSucceeded {
			a := r.oldestStored(ctx, c.DataSet)
			// a broker that cannot be read proves no point gone
			if a.err == nil {
				i := slices.IndexFunc(a.points, func(p frozenPoint) bool { return r.replaced(d, p) == c.Replaced })
				if i < 0 || c.Result == CheckFailed && a.points[i].id != c.Point {
					continue
				}
				c.Point = a.points[i].id
			}
		}
		kept = append(kept, c)
	}
	return kept
}

// plan lists the checks of a declaration: per data set and replaced generation or image, the oldest stored point it
// takes over and the newest of a succeeded Backup. note is what the condition adds when an oldest point is that of the
// Backups alone. unpicked is why nothing is planned: a data set's stored points could not be read.
func (r *Replacements) plan(ctx context.Context, d replacer, points []frozenPoint, testing map[string]bool, sealed []string) (checks []api.ReplacementCheckView, note, unpicked string) {
	var all []frozenPoint
	for _, dataSet := range sealed {
		if namespace, _, _ := strings.Cut(dataSet, "/"); d.obj.GetNamespace() != "" && namespace != d.obj.GetNamespace() {
			continue
		}
		a := r.oldestStored(ctx, dataSet)
		if a.err != nil {
			why := "the broker could not be read; the coordinator's log says why"
			if unreadable := UnreadablePoint(""); errors.As(a.err, &unreadable) {
				why = string(unreadable)
			}
			return nil, "", fmt.Sprintf("No restore test starts until the oldest stored point of %s is known: %s.", dataSet, why)
		}
		if a.why != "" {
			note = unstored + firstCharacters(a.why, 512) + "."
		}
		all = append(all, a.points...)
	}
	all = append(all, points...)
	slices.SortStableFunc(all, func(a, b frozenPoint) int { return a.started.Compare(b.started) })
	type group struct{ replaced, dataSet string }
	type candidates struct {
		stored *frozenPoint // the oldest the repository holds
		runs   []frozenPoint
	}
	byGroup := map[group]*candidates{}
	var order []group
	for _, p := range all {
		replaced := r.replaced(d, p)
		if replaced == "" {
			continue
		}
		g := group{replaced, p.namespace + "/" + p.dataSet}
		c, ok := byGroup[g]
		if !ok {
			c = &candidates{}
			byGroup[g], order = c, append(order, g)
		}
		switch {
		case !p.stored:
			c.runs = append(c.runs, p)
		case c.stored == nil:
			c.stored = &p
		}
	}
	for _, g := range order {
		ps, oldest := byGroup[g].runs, byGroup[g].stored
		for len(ps) > 0 && r.objectSetPoint(ctx, ps[0]) {
			ps = ps[1:]
		}
		for len(ps) > 1 && r.objectSetPoint(ctx, ps[len(ps)-1]) {
			ps = ps[:len(ps)-1]
		}
		if oldest == nil {
			if len(ps) == 0 {
				continue
			}
			oldest = &ps[0]
			if testing[g.dataSet] && note == "" {
				note = unstored + fmt.Sprintf("the repository surely keeps none of them for another %s.", drills.TestMargin)
			}
		}
		picks := []struct {
			which string
			p     frozenPoint
		}{{"oldest", *oldest}}
		if len(ps) > 0 && ps[len(ps)-1].id != oldest.id {
			picks = append(picks, struct {
				which string
				p     frozenPoint
			}{"newest", ps[len(ps)-1]})
		}
		for _, pick := range picks {
			c := api.ReplacementCheckView{Replaced: g.replaced, DataSet: g.dataSet, Point: pick.p.id, Which: pick.which, Result: CheckPending}
			if !testing[g.dataSet] {
				c.Result, c.Message = CheckSkipped, "the data set's tier runs no restore tests"
			}
			checks = append(checks, c)
		}
		if len(checks) >= 256 {
			break
		}
	}
	// the status takes 256 (ReplacementStatus)
	return checks[:min(len(checks), 256)], note, ""
}

// replaced names what of a point the declaration replaces, "" when it replaces nothing of it.
func (r *Replacements) replaced(d replacer, p frozenPoint) string {
	switch d.resource {
	case Runtimes, NamespacedRuntimes:
		var spec struct {
			Replaces []api.RuntimeReplacement `json:"replaces"`
		}
		if api.Decode(d.obj.Object, &spec, "spec") != nil {
			return ""
		}
		// only the points frozen with this runtime: a restore runs each point with its own runtime (procedure
		// RuntimeReplacements), so another runtime that shares the image, or one of another namespace, takes over nothing
		for _, rt := range p.status.Runtimes {
			if rt.Kind != d.obj.GetKind() || rt.Namespace != d.obj.GetNamespace() || rt.Name != d.obj.GetName() {
				continue
			}
			if slices.ContainsFunc(spec.Replaces, func(rp api.RuntimeReplacement) bool { return rp.Digest == rt.Digest }) {
				return rt.Digest
			}
		}
	default:
		f := p.status.Procedure
		if f == nil || f.Kind != d.obj.GetKind() || f.Namespace != d.obj.GetNamespace() || f.Name != d.obj.GetName() ||
			(f.UID == string(d.obj.GetUID()) && f.Generation == d.obj.GetGeneration()) {
			return ""
		}
		var spec struct {
			Replaces []api.ProcedureReplacement `json:"replaces"`
		}
		if api.Decode(d.obj.Object, &spec, "spec") != nil {
			return ""
		}
		if procedure.ReplacementIndex(spec.Replaces, d.obj, f.UID, f.Generation, f.Digest, p.run) >= 0 {
			return fmt.Sprintf("generation %d (%s)", f.Generation, firstCharacters(f.Digest, 19))
		}
	}
	return ""
}

// progress records the outcome of each running check's Restore.
func (r *Replacements) progress(ctx context.Context, s *api.ReplacementStatusView) error {
	for i := range s.ReplacementChecks {
		c := &s.ReplacementChecks[i]
		if c.Result != CheckRunning || c.Restore == "" {
			continue
		}
		namespace, _, _ := strings.Cut(c.DataSet, "/")
		restore, err := r.Platform.Resource(Restores).Namespace(namespace).Get(ctx, c.Restore, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			c.Result, c.Message = CheckFailed, "its Restore is gone before it ended"
			continue
		}
		if err != nil {
			return err
		}
		phase, _, _ := unstructured.NestedString(restore.Object, "status", "phase")
		message, _, _ := unstructured.NestedString(restore.Object, "status", "message")
		switch phase {
		case api.Succeeded, api.RestoreVerified:
			c.Result, c.Message = CheckSucceeded, ""
		case api.Failed, api.RestoreAborted, api.RunStopped:
			c.Result, c.Message = CheckFailed, firstCharacters(message, 1024)
		}
	}
	return nil
}

// start creates a check's Restore: a restore test of its point, which the restore reviewer admits for the coordinator
// alone.
func (r *Replacements) start(ctx context.Context, d replacer, c *api.ReplacementCheckView) error {
	namespace, dataSet, _ := strings.Cut(c.DataSet, "/")
	ds, err := r.Platform.Resource(api.DataSets).Namespace(namespace).Get(ctx, dataSet, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		c.Result, c.Message = CheckSkipped, "the data set is gone"
		return nil
	}
	if err != nil {
		return err
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %d %s %s %s", d.key(), d.obj.GetGeneration(), c.Replaced, c.Point, c.Which))
	suffix := fmt.Sprintf("-replace-%x", sum[:5])
	name := dataSet
	if len(name)+len(suffix) > 253 {
		name = name[:253-len(suffix)]
	}
	name += suffix
	restore := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": Restores.GroupVersion().String(), "kind": "Restore",
		"metadata": map[string]any{
			"namespace": namespace, "name": name,
			"labels":          map[string]any{api.Key(replacementLabel): fmt.Sprintf("%x", sum[:8])},
			"ownerReferences": dataSetOwner(ds),
		},
		"spec": map[string]any{"mode": api.ModeDrill, "dataSetRef": map[string]any{"name": dataSet}, "recoveryPointRef": map[string]any{"id": c.Point},
			"replacementCheck": map[string]any{"kind": d.obj.GetKind(), "namespace": d.obj.GetNamespace(), "name": d.obj.GetName(),
				"generation": d.obj.GetGeneration(), "replaced": c.Replaced, "which": c.Which}},
	}}
	if d.obj.GetNamespace() == "" {
		unstructured.RemoveNestedField(restore.Object, "spec", "replacementCheck", "namespace")
	}
	_, err = r.Platform.Resource(Restores).Namespace(namespace).Create(ctx, restore, metav1.CreateOptions{})
	switch {
	case err == nil || apierrors.IsAlreadyExists(err):
		c.Restore, c.Result = name, CheckRunning
	case apierrors.IsForbidden(err) || apierrors.IsInvalid(err):
		c.Result, c.Message = CheckFailed, firstCharacters("the restore test was refused: "+admissionMessage(err), 1024)
	default:
		return err
	}
	return nil
}

// withdraw drops the checks and the condition ReplacementsVerified of a declaration that no longer declares a
// replacement: they tested replacements it withdrew and say nothing about it any more. A check's Restore that still
// runs ends on its own.
func (r *Replacements) withdraw(ctx context.Context, d replacer) error {
	s := r.read(d)
	verified := slices.ContainsFunc(s.Conditions, func(c api.ConditionView) bool { return c.Type == "ReplacementsVerified" })
	if len(s.ReplacementChecks) == 0 && !verified {
		return nil
	}
	obj := d.obj.DeepCopy()
	unstructured.RemoveNestedField(obj.Object, "status", "replacementChecks")
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	conditions = slices.DeleteFunc(conditions, func(c any) bool {
		m, _ := c.(map[string]any)
		return m["type"] == "ReplacementsVerified"
	})
	if len(conditions) == 0 {
		unstructured.RemoveNestedField(obj.Object, "status", "conditions")
	} else if err := unstructured.SetNestedSlice(obj.Object, conditions, "status", "conditions"); err != nil {
		return err
	}
	_, err := r.Platform.Resource(d.resource).Namespace(d.obj.GetNamespace()).UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	return err
}

// read is the declaration's recorded checks.
func (r *Replacements) read(d replacer) api.ReplacementStatusView {
	var s api.ReplacementStatusView
	_ = api.Decode(d.obj.Object, &s, "status")
	return s
}

// write records the checks and the condition ReplacementsVerified, only when they changed; note and unpicked are plan's.
func (r *Replacements) write(ctx context.Context, d replacer, s api.ReplacementStatusView, note, unpicked string) error {
	status, reason, message := metav1.ConditionTrue, "AllPassed", "Every restore test of a point this declaration takes over passed."
	var failed []string
	pending := 0
	for _, c := range s.ReplacementChecks {
		switch c.Result {
		case CheckFailed:
			failed = append(failed, fmt.Sprintf("%s %s point of %s (%s)", c.Which, c.Replaced, c.DataSet, c.Restore))
		case CheckPending, CheckRunning:
			pending++
		}
	}
	switch {
	case unpicked != "":
		status, reason, message = metav1.ConditionUnknown, api.ReasonPickFailed, firstCharacters(unpicked, 1024)
	case len(failed) > 0:
		status, reason = metav1.ConditionFalse, "RestoreTestsFailed"
		message = firstCharacters("Restore tests of points this declaration takes over failed: "+strings.Join(failed, "; "), 1024)
	case pending > 0:
		status, reason, message = metav1.ConditionUnknown, "RestoreTestsRunning", fmt.Sprintf("%d restore test(s) of points this declaration takes over still to run.", pending)
	case len(s.ReplacementChecks) == 0:
		reason, message = "NoPoints", "No retained point is eligible for a replacement check of this declaration."
	}
	before := r.read(d)
	previous := slices.IndexFunc(before.Conditions, func(c api.ConditionView) bool { return c.Type == "ReplacementsVerified" })
	// later passes of the generation plan nothing and keep what its plan noted
	if note == "" && previous >= 0 && before.ObservedGeneration == s.ObservedGeneration {
		if _, why, ok := strings.Cut(before.Conditions[previous].Message, unstored); ok {
			note = unstored + why
		}
	}
	message = firstCharacters(message, 1024-len(note)) + note
	cond := api.ConditionView{Type: "ReplacementsVerified", Status: string(status), Reason: reason, Message: message,
		ObservedGeneration: d.obj.GetGeneration(), LastTransitionTime: r.Now().UTC().Format(time.RFC3339)}
	if previous >= 0 && before.Conditions[previous].Status == cond.Status {
		cond.LastTransitionTime = before.Conditions[previous].LastTransitionTime
	}
	s.Conditions = []api.ConditionView{cond}
	old, _ := json.Marshal(before)
	updated, _ := json.Marshal(s)
	if string(old) == string(updated) {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(updated, &m); err != nil {
		return err
	}
	obj := d.obj.DeepCopy()
	obj.Object["status"] = m
	_, err := r.Platform.Resource(d.resource).Namespace(d.obj.GetNamespace()).UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	return err
}
