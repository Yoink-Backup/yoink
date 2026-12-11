package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/record"
)

// Tiers are the admin's BackupTiers; DataSets v1alpha2 are the registrations the scheduler serves; Namespaces are read
// for their hold, and ConfigMaps for the restore hold's parameter object.
var (
	Tiers      = api.BackupTiers
	BoundSets  = api.DataSets
	Namespaces = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	ConfigMaps = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

// RestoreHold is the parameter object of the chart's restore hold (switchover.holdNamespaces,
// files/policies/restore-hold.yaml), a ConfigMap of the platform's namespace: its key namespaces lists the namespaces
// whose writers wait for a switchover's data step. The scheduler holds those namespaces as it holds one labelled
// LabelHold, so no scheduled run's Pods meet the hold.
const RestoreHold = "yoink-restore-hold"

// LabelHold on a Namespace holds it: the scheduler starts no Backup and no restore test of its DataSets, and records
// why on each (class NamespaceHeld). Whatever holds the namespace's writers sets it, such as a restore whose data step
// has not restored their stores yet, so that no run's Pods meet the hold; the annotation of the same key says why.
var LabelHold = api.Key("hold")

// Scheduler creates one Backup per registered DataSet and tier slot. A slot whose Backup cannot start because an
// earlier run of the same DataSet is still going waits for it; once the slot has passed without its Backup it is
// recorded as skipped: the gap is visible, nothing piles up. Each DataSet's status says when its next backup and
// restore test are due and which slot waits or was skipped, naming the run that held it up.
type Scheduler struct {
	Platform dynamic.Interface
	Now      func() time.Time
	Log      *slog.Logger
	// Events reports a waiting and a skipped slot on the DataSet; nil reports none.
	Events record.EventRecorder
	// HoldNamespace is the namespace of the restore hold's ConfigMap RestoreHold, the platform's own; "" reads none.
	HoldNamespace string
	// Refused serves yoink_restore_test_refused: 1 for each DataSet whose scheduled restore test the cluster refused
	// in the last pass (labels namespace and data_set), for its alert; nil serves none.
	Refused *metrics.Family
	// UnknownTier serves yoink_external_tier_unknown: 1 for each External DataSet whose store names a tier that does
	// not exist (labels namespace and data_set); nil serves none.
	UnknownTier *metrics.Family
	// CaptureRefused says why the platform refuses a new capture of a data set now, "" when it does not
	// (Storage.CaptureRefused): an exceeded quota whose enforcement is Refuse. nil refuses none.
	CaptureRefused func(namespace, name string) string
	// Subjects resolves a DataSet's subject kind, so that the pass records when a subject is first seen Ready
	// (status.subjectReadySince, subject_ready.go); nil records none.
	Subjects Subjects
	// SubjectNotReady serves yoink_backup_subject_not_ready: 1 for each DataSet whose subject has never been Ready and
	// whose first slot's Backup waits for it (state Waiting) or whose newest finished scheduled Backup ended
	// SubjectNotReady (state Ended), with labels namespace, data_set and state; nil serves none.
	SubjectNotReady *metrics.Family
	reported        map[string]bool
}

// Slot is the start of the cadence slot that contains now. Slots are counted in UTC from the zero time (time.Truncate),
// Monday 1 January of the year 1: a cadence that divides a day has its slots from midnight, a day's slot starts at
// midnight and a week's on a Monday.
func Slot(now time.Time, every time.Duration) time.Time {
	return now.UTC().Truncate(every)
}

// BackupName is the name for a new scheduled Backup of a DataSet in one slot.
func BackupName(dataSet string, slot time.Time) string {
	name, _ := scheduledNames(dataSet, slot)
	return name
}

// scheduledNames returns the new run name and, at the length limit, the name an earlier scheduler may have used.
// A compact name has a separate label for the slot, so an ordinary name ending in -<slot> cannot match it.
func scheduledNames(stem string, slot time.Time) (name, legacy string) {
	stamp := slot.UTC().Format("20060102t1504z")
	name = api.RunName(stem, stamp)
	limit := validation.DNS1123SubdomainMaxLength - 1 - len(stamp)
	if len(stem) < limit {
		return name, ""
	}
	return name, stem[:limit] + "-" + stamp
}

// slotName preserves a previously scheduled run only for its own data set.
func (s *Scheduler) slotName(ctx context.Context, resource schema.GroupVersionResource, ds *unstructured.Unstructured, stem string, slot time.Time) (string, error) {
	name, legacy := scheduledNames(stem, slot)
	if legacy == "" || len(validation.IsDNS1123Subdomain(legacy)) != 0 {
		return name, nil
	}
	run, err := s.Platform.Resource(resource).Namespace(ds.GetNamespace()).Get(ctx, legacy, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return name, nil
	}
	if err != nil {
		return "", err
	}
	owner, _, _ := unstructured.NestedString(run.Object, "spec", "dataSetRef", "name")
	if owner == ds.GetName() {
		return legacy, nil
	}
	return name, nil
}

// tierSpec is what the scheduler reads of a BackupTier: its capture cadence and its restore-test rules.
type tierSpec struct {
	CaptureEvery string     `json:"captureEvery"`
	RestoreTests []tierTest `json:"restoreTests"`
	// ExternalPoints are the restore tests of the external points of the tier's stores.
	ExternalPoints struct {
		RestoreTests []tierTest `json:"restoreTests"`
	} `json:"externalPoints"`
}

// tier is a BackupTier the scheduler serves, with its capture cadence parsed.
type tier struct {
	tierSpec
	every time.Duration
}

// Pass schedules the current slot of every registered DataSet.
func (s *Scheduler) Pass(ctx context.Context) error {
	tiers := map[string]tier{}
	list, err := s.Platform.Resource(Tiers).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list tiers: %w", err)
	}
	for _, t := range list.Items {
		var spec tierSpec
		if err := api.Decode(t.Object, &spec, "spec"); err != nil {
			return err
		}
		if every, err := api.ParseCadence(spec.CaptureEvery); err == nil {
			tiers[t.GetName()] = tier{spec, every}
		}
	}
	sets, err := s.Platform.Resource(BoundSets).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list DataSets: %w", err)
	}
	runs, err := s.Platform.Resource(Backups).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Backups: %w", err)
	}
	// a prune that fails (one namespace's webhook, a denial) is reported, but never holds up the next slots
	errs := []error{s.prune(ctx, runs.Items), s.pruneTests(ctx)}
	active := map[string]string{}
	points := map[types.NamespacedName]api.SealedPoint{}
	exists := map[string]bool{}
	refused, refusedLabels := map[string]float64{}, map[string]map[string]string{}
	unknown, unknownLabels := map[string]float64{}, map[string]map[string]string{}
	notReady, notReadyLabels := map[string]float64{}, map[string]map[string]string{}
	// of each DataSet: whether a scheduled Backup waits for its subject, and how its newest finished one ended
	waiting, ended := map[string]bool{}, map[string]endedRun{}
	for _, b := range runs.Items {
		exists[b.GetNamespace()+"/"+b.GetName()] = true
		dataSet, _, _ := unstructured.NestedString(b.Object, "spec", "dataSetRef", "name")
		key := types.NamespacedName{Namespace: b.GetNamespace(), Name: dataSet}
		points[key] = points[key].WithBackup(&b)
		var spec runSpec
		var status RunStatus
		if api.Decode(b.Object, &spec, "spec") != nil || api.Decode(b.Object, &status, "status") != nil {
			continue
		}
		own := b.GetNamespace() + "/" + spec.DataSetRef.Name
		if !terminal(status.Phase) {
			active[own] = b.GetName()
		}
		if spec.Trigger != "schedule" || spec.Schedule == nil {
			continue
		}
		if waitsForSubject(status) {
			waiting[own] = true
		}
		if terminal(status.Phase) && !spec.Schedule.Slot.Time.Before(ended[own].slot) {
			ended[own] = endedRun{slot: spec.Schedule.Slot.Time, phase: status.Phase}
		}
	}
	storeTiers := registeredStoreTiers(sets.Items)
	held := s.holds()
	for _, ds := range sets.Items {
		var reg struct {
			ProcedureRef struct {
				Name string `json:"name"`
			} `json:"procedureRef"`
			Points     string       `json:"points"`
			SubjectRef api.StoreRef `json:"subjectRef"`
		}
		var status struct {
			api.ScheduleStatus
			Enrollment struct {
				State string `json:"state"`
				Tier  string `json:"tier"`
			} `json:"enrollment"`
		}
		if api.Decode(ds.Object, &reg, "spec") != nil || api.Decode(ds.Object, &status, "status") != nil {
			continue
		}
		if reg.Points == api.PointsExternal && ds.GetLabels()[LabelExternalPolicy] != "" && api.Decode(ds.Object, &reg, "spec") == nil {
			// the points someone else makes are tested on the rules of the tier their store is registered with, else of
			// the tier the store names (ExternalPointPolicy tierAnnotation); a store without either is observed only
			name, registered := storeTiers[storeKey(ds.GetNamespace(), reg.SubjectRef)]
			if !registered {
				name = ds.GetAnnotations()[AnnotationExternalTier]
				_, known := tiers[name]
				if name != "" && !known {
					key := ds.GetNamespace() + "/" + ds.GetName()
					unknown[key], unknownLabels[key] = 1, map[string]string{"namespace": ds.GetNamespace(), "data_set": ds.GetName()}
				}
				errs = append(errs, s.tierKnown(ctx, &ds, name, name == "" || known))
			}
			rules := tiers[name].ExternalPoints.RestoreTests
			next := api.ScheduleStatus{}
			if why, err := held(ctx, ds.GetNamespace()); err != nil || why != "" {
				errs = append(errs, err)
				if why != "" {
					next.RefusedRestoreTest = &api.RefusedRun{Slot: metav1.NewTime(s.Now()), Class: failure.NamespaceHeld, Message: why}
				}
			} else if len(rules) > 0 {
				latest, _, _ := unstructured.NestedString(ds.Object, "status", "external", "newestPoint")
				refusal, err := s.scheduleTests(ctx, &ds, name, rules, latest)
				errs = append(errs, err)
				next = api.ScheduleStatus{NextRestoreTest: nextTest(s.Now(), name, rules, latest), RefusedRestoreTest: refusal}
				if refusal != nil {
					key := ds.GetNamespace() + "/" + ds.GetName()
					refused[key], refusedLabels[key] = 1, map[string]string{"namespace": ds.GetNamespace(), "data_set": ds.GetName()}
				}
			}
			errs = append(errs, s.record(ctx, &ds, status.ScheduleStatus, next))
			continue
		}
		name := status.Enrollment.Tier
		t, ok := tiers[name]
		if reg.ProcedureRef.Name == "" || reg.Points == api.PointsExternal || status.Enrollment.State != "Registered" || !ok {
			// a DataSet the scheduler does not serve has no next run: one that is not registered, and one whose points
			// are someone else's, which the platform never captures
			errs = append(errs, s.record(ctx, &ds, status.ScheduleStatus, api.ScheduleStatus{}))
			continue
		}
		now := s.Now()
		latest := points[types.NamespacedName{Namespace: ds.GetNamespace(), Name: ds.GetName()}].ID
		if subject := dataSetSubject(&ds); s.Subjects != nil && subject.Name != "" && !subjectWasReady(&ds) {
			// the record that the subject has been Ready, from the first pass that sees it Ready
			if ready, err := dataSetReadiness(ctx, s.Platform, s.Subjects, &ds, now); err != nil {
				errs = append(errs, fmt.Errorf("the readiness of the subject of DataSet %s/%s: %w", ds.GetNamespace(), ds.GetName(), err))
			} else if ready.Ready {
				errs = append(errs, recordSubjectReady(ctx, s.Platform, &ds, ready.Since))
			}
		}
		if own := ds.GetNamespace() + "/" + ds.GetName(); firstSlotWaits(&ds, latest) {
			for state, on := range map[string]bool{"Waiting": waiting[own], "Ended": ended[own].phase == PhaseSubjectNotReady} {
				if on {
					notReady[own+"/"+state] = 1
					notReadyLabels[own+"/"+state] = map[string]string{"namespace": ds.GetNamespace(), "data_set": ds.GetName(), "state": state}
				}
			}
		}
		slot := Slot(now, t.every)
		hold, err := held(ctx, ds.GetNamespace())
		if err != nil || hold != "" {
			// a held namespace (or one whose hold cannot be read) gets no run: its Pods would meet the hold
			errs = append(errs, err)
			next := status.ScheduleStatus
			if hold != "" {
				next.RefusedBackup = &api.RefusedRun{Slot: metav1.NewTime(slot), Class: failure.NamespaceHeld, Message: hold}
				next.NextBackup = &api.NextRun{At: metav1.NewTime(slot.Add(t.every)), Tier: name, Every: t.CaptureEvery}
			}
			errs = append(errs, s.record(ctx, &ds, status.ScheduleStatus, next))
			continue
		}
		refusal, err := s.scheduleTests(ctx, &ds, name, t.RestoreTests, latest)
		errs = append(errs, err)
		key := ds.GetNamespace() + "/" + ds.GetName()
		if refusal != nil {
			refused[key], refusedLabels[key] = 1, map[string]string{"namespace": ds.GetNamespace(), "data_set": ds.GetName()}
		}
		next := api.ScheduleStatus{
			NextBackup:         &api.NextRun{At: metav1.NewTime(slot.Add(t.every)), Tier: name, Every: t.CaptureEvery},
			NextRestoreTest:    nextTest(now, name, t.RestoreTests, latest),
			SkippedSlot:        status.SkippedSlot,
			RefusedRestoreTest: refusal,
		}
		own, err := s.slotName(ctx, Backups, &ds, ds.GetName(), slot)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		why := ""
		if s.CaptureRefused != nil && !exists[ds.GetNamespace()+"/"+own] {
			why = s.CaptureRefused(ds.GetNamespace(), ds.GetName())
		}
		if blocking, running := active[key]; why != "" {
			// a quota refuses: the slot's Backup is not made, and the DataSet says which quota and that nothing is deleted
			next.RefusedBackup = &api.RefusedRun{Slot: metav1.NewTime(slot), Class: failure.StorageQuotaExceeded, Message: why}
		} else if !running {
			errs = append(errs, s.create(ctx, &ds, own, api.RunSchedule{Slot: metav1.NewTime(slot), Tier: name, Every: t.CaptureEvery}))
		} else if blocking != own && !exists[ds.GetNamespace()+"/"+own] {
			next.WaitingSlot = &api.BlockedSlot{Slot: metav1.NewTime(slot), BlockedBy: blocking}
		}
		if w := status.WaitingSlot; w != nil && w.Slot.Time.Before(slot) {
			previous, err := s.slotName(ctx, Backups, &ds, ds.GetName(), w.Slot.Time)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !exists[ds.GetNamespace()+"/"+previous] {
				next.SkippedSlot = w
			}
		}
		errs = append(errs, s.record(ctx, &ds, status.ScheduleStatus, next))
	}
	if s.Refused != nil {
		s.Refused.Replace(refused, refusedLabels)
	}
	if s.UnknownTier != nil {
		s.UnknownTier.Replace(unknown, unknownLabels)
	}
	if s.SubjectNotReady != nil {
		s.SubjectNotReady.Replace(notReady, notReadyLabels)
	}
	return errors.Join(errs...)
}

// endedRun is a DataSet's newest finished scheduled Backup: its slot and how it ended.
type endedRun struct {
	slot  time.Time
	phase string
}

// holds returns, for one pass, why a namespace is held ("" when it is not), reading each namespace once and the restore
// hold once: the annotation LabelHold of a namespace labelled LabelHold, or a default; or the restore hold that lists
// it. A namespace that does not exist holds nothing, and neither does a restore hold that does not exist.
func (s *Scheduler) holds() func(context.Context, string) (string, error) {
	seen := map[string]string{}
	var restoreHold map[string]bool
	return func(ctx context.Context, namespace string) (string, error) {
		if why, ok := seen[namespace]; ok {
			return why, nil
		}
		if restoreHold == nil {
			held, err := s.restoreHeld(ctx)
			if err != nil {
				return "", err
			}
			restoreHold = held
		}
		ns, err := s.Platform.Resource(Namespaces).Get(ctx, namespace, metav1.GetOptions{})
		why := ""
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return "", fmt.Errorf("namespace %s: %w", namespace, err)
		case ns.GetLabels()[LabelHold] != "":
			why = ns.GetAnnotations()[LabelHold]
			if why == "" {
				why = "the namespace is held (label " + LabelHold + ")"
			}
			why = "namespace " + namespace + " is held: " + why
		}
		if why == "" && restoreHold[namespace] {
			why = "namespace " + namespace + " is held: the restore hold (ConfigMap " + s.HoldNamespace + "/" + RestoreHold +
				") holds its writers until a switchover's data step restored its stores"
		}
		seen[namespace] = why
		return why, nil
	}
}

// restoreHeld is the set of namespaces the restore hold lists, empty (not nil) when it holds none.
func (s *Scheduler) restoreHeld(ctx context.Context) (map[string]bool, error) {
	return RestoreHeld(ctx, s.Platform, s.HoldNamespace)
}

// RestoreHeld is the set of namespaces that the restore hold's ConfigMap RestoreHold in namespace lists, empty (not
// nil) when it holds none or namespace is "".
func RestoreHeld(ctx context.Context, platform dynamic.Interface, namespace string) (map[string]bool, error) {
	held := map[string]bool{}
	if namespace == "" {
		return held, nil
	}
	cm, err := platform.Resource(ConfigMaps).Namespace(namespace).Get(ctx, RestoreHold, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return held, nil
	case err != nil:
		return nil, fmt.Errorf("the restore hold %s/%s: %w", namespace, RestoreHold, err)
	}
	listed, _, _ := unstructured.NestedString(cm.Object, "data", "namespaces")
	for _, n := range strings.Split(listed, ",") {
		if n = strings.TrimSpace(n); n != "" {
			held[n] = true
		}
	}
	return held, nil
}

// nextTest is the restore test due next among a tier's rules that the scheduler runs: a "latest" rule, once the
// DataSet has a sealed point; of rules due at the same time, the more frequent one's.
func nextTest(now time.Time, tier string, rules []tierTest, latest string) *api.NextRun {
	if latest == "" {
		return nil
	}
	var next *api.NextRun
	var cadence time.Duration // the next's
	for i, rule := range rules {
		every, err := api.ParseCadence(rule.Every)
		if err != nil || !slices.Contains(rule.Select, "latest") {
			continue
		}
		at := Slot(now, every).Add(every)
		// of rules due together the more frequent one is the next: its cadence is the one the tests are expected at
		if next == nil || at.Before(next.At.Time) || (at.Equal(next.At.Time) && every < cadence) {
			next, cadence = &api.NextRun{At: metav1.NewTime(at), Tier: tier, Every: rule.Every, Rule: i + 1, Select: "latest"}, every
		}
	}
	return next
}

// record stores the DataSet's schedule when it changed, merging it into the status the enrollment writes, and reports a
// slot that newly waits or was skipped as an Event on the DataSet.
func (s *Scheduler) record(ctx context.Context, ds *unstructured.Unstructured, before, now api.ScheduleStatus) error {
	if sameSchedule(before, now) {
		return nil
	}
	field := func(v any, set bool) any {
		if !set {
			return nil // removes the field
		}
		return v
	}
	patch, err := json.Marshal(map[string]any{"status": map[string]any{
		"nextBackup":         field(now.NextBackup, now.NextBackup != nil),
		"nextRestoreTest":    field(now.NextRestoreTest, now.NextRestoreTest != nil),
		"waitingSlot":        field(now.WaitingSlot, now.WaitingSlot != nil),
		"skippedSlot":        field(now.SkippedSlot, now.SkippedSlot != nil),
		"refusedRestoreTest": field(now.RefusedRestoreTest, now.RefusedRestoreTest != nil),
		"refusedBackup":      field(now.RefusedBackup, now.RefusedBackup != nil),
	}})
	if err != nil {
		return err
	}
	if _, err := s.Platform.Resource(BoundSets).Namespace(ds.GetNamespace()).Patch(ctx, ds.GetName(), types.MergePatchType, patch,
		metav1.PatchOptions{FieldManager: "yoink-scheduler"}, "status"); err != nil {
		return fmt.Errorf("the schedule of DataSet %s/%s: %w", ds.GetNamespace(), ds.GetName(), err)
	}
	if s.Events == nil {
		return nil
	}
	if k := now.SkippedSlot; k != nil && !sameSlot(before.SkippedSlot, k) {
		s.Events.Eventf(reference(ds), core.EventTypeWarning, "BackupSlotSkipped", "slot %s passed without a backup: %s had not finished",
			k.Slot.UTC().Format(time.RFC3339), k.BlockedBy)
	}
	if r := now.RefusedRestoreTest; r != nil && !sameRefusal(before.RefusedRestoreTest, r) {
		s.Events.Eventf(reference(ds), core.EventTypeWarning, "RestoreTestRefused", "the restore test of slot %s was refused (%s): %s",
			r.Slot.UTC().Format(time.RFC3339), r.Class, r.Message)
	}
	if r := now.RefusedBackup; r != nil && !sameRefusal(before.RefusedBackup, r) {
		s.Events.Eventf(reference(ds), core.EventTypeWarning, "BackupRefused", "the backup of slot %s was not started (%s): %s",
			r.Slot.UTC().Format(time.RFC3339), r.Class, r.Message)
	}
	if w := now.WaitingSlot; w != nil && !sameSlot(before.WaitingSlot, w) {
		s.Events.Eventf(reference(ds), core.EventTypeNormal, "BackupSlotWaiting", "the backup of slot %s waits for %s, which has not finished",
			w.Slot.UTC().Format(time.RFC3339), w.BlockedBy)
	}
	return nil
}

// sameSchedule compares two schedules by instant: a decoded time is in the local zone, a computed one in UTC.
func sameSchedule(a, b api.ScheduleStatus) bool {
	run := func(x, y *api.NextRun) bool {
		if x == nil || y == nil {
			return x == y
		}
		return x.At.Equal(&y.At) && x.Tier == y.Tier && x.Every == y.Every && x.Rule == y.Rule && x.Select == y.Select
	}
	slot := func(x, y *api.BlockedSlot) bool { return (x == nil && y == nil) || sameSlot(x, y) }
	refusal := func(x, y *api.RefusedRun) bool { return (x == nil && y == nil) || sameRefusal(x, y) }
	return run(a.NextBackup, b.NextBackup) && run(a.NextRestoreTest, b.NextRestoreTest) && slot(a.WaitingSlot, b.WaitingSlot) &&
		slot(a.SkippedSlot, b.SkippedSlot) && refusal(a.RefusedRestoreTest, b.RefusedRestoreTest) && refusal(a.RefusedBackup, b.RefusedBackup)
}

func sameRefusal(a, b *api.RefusedRun) bool {
	return a != nil && b != nil && a.Slot.Equal(&b.Slot) && a.Rule == b.Rule && a.Class == b.Class && a.Message == b.Message
}

func sameSlot(a, b *api.BlockedSlot) bool {
	return a != nil && b != nil && a.Slot.Equal(&b.Slot) && a.BlockedBy == b.BlockedBy
}

// storeKey names a store within its DataSets' namespace.
// AnnotationExternalTier is, on an External DataSet, the tier its store names, as enrollment read it off the store
// (ExternalPointPolicy tierAnnotation): the tier whose rules test the points when no Sealed DataSet registers the store.
var AnnotationExternalTier = api.Key("external-tier")

// ConditionTierKnown is the External DataSet's condition that is False while its store names a tier that does not
// exist: its points are then observed only, never tested on a tier it does not have.
const ConditionTierKnown = "TierKnown"

// tierKnown records whether the tier an External DataSet's store names exists. A data set that never named an unknown
// one carries no condition.
func (s *Scheduler) tierKnown(ctx context.Context, ds *unstructured.Unstructured, tier string, known bool) error {
	want := map[string]any{"type": ConditionTierKnown, "status": "True", "reason": "TierKnown", "observedGeneration": ds.GetGeneration(),
		"message": "The tier the store names exists, or the store names none."}
	if !known {
		want["status"], want["reason"] = "False", "UnknownTier"
		want["message"] = fmt.Sprintf("The store names the tier %q, which does not exist: its points are observed only and not tested.", tier)
	} else if existing, _, _ := unstructured.NestedSlice(ds.Object, "status", "conditions"); !slices.ContainsFunc(existing, func(c any) bool {
		m, ok := c.(map[string]any)
		return ok && m["type"] == ConditionTierKnown
	}) {
		return nil
	}
	return setDataSetCondition(ctx, s.Platform, ds, want, s.Now())
}

func storeKey(namespace string, s api.StoreRef) string {
	return namespace + "|" + s.APIVersion + "|" + s.Kind + "|" + s.Name
}

// registeredStoreTiers is the tier of every store a Sealed DataSet registers, by storeKey.
func registeredStoreTiers(sets []unstructured.Unstructured) map[string]string {
	out := map[string]string{}
	for i := range sets {
		var reg struct {
			Points     string       `json:"points"`
			SubjectRef api.StoreRef `json:"subjectRef"`
		}
		var status struct {
			Enrollment struct {
				State string `json:"state"`
				Tier  string `json:"tier"`
			} `json:"enrollment"`
		}
		if api.Decode(sets[i].Object, &reg, "spec") != nil || api.Decode(sets[i].Object, &status, "status") != nil ||
			reg.Points == api.PointsExternal || reg.SubjectRef.Name == "" || status.Enrollment.State != "Registered" {
			continue
		}
		out[storeKey(sets[i].GetNamespace(), reg.SubjectRef)] = status.Enrollment.Tier
	}
	return out
}

// tierTest is one restore-test rule of a tier: how often, and which points.
type tierTest struct {
	Every  string   `json:"every"`
	Select []string `json:"select"`
}

// scheduleTests creates one restore test's Restore per test rule and slot. The newest sealed point is the one a
// "latest" rule tests; "oldest" needs the listing of every retained point, which only the repository's reader has, so
// it is reported and skipped. A DataSet without a sealed point gets no restore test until it has one. A restore test
// the cluster's admission refuses is the DataSet's refusal, returned for its status, never the pass's error: the
// refusal names what to fix, and every other DataSet's runs go on.
func (s *Scheduler) scheduleTests(ctx context.Context, ds *unstructured.Unstructured, tier string, rules []tierTest, latest string) (*api.RefusedRun, error) {
	var errs []error
	var refusal *api.RefusedRun
	for i, rule := range rules {
		every, err := api.ParseCadence(rule.Every)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, sel := range rule.Select {
			if sel != "latest" {
				s.reportOnce(fmt.Sprintf("restore test selection %q is not available yet; tier rule skipped", sel))
				continue
			}
			if latest == "" {
				continue
			}
			slot := Slot(s.Now(), every)
			name, err := s.slotName(ctx, Restores, ds, ds.GetName()+"-test-"+sel, slot)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			started, err := encodeSchedule(api.RunSchedule{Slot: metav1.NewTime(slot), Tier: tier, Every: rule.Every, Rule: i + 1, Select: sel})
			if err != nil {
				return refusal, err
			}
			restore := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": Restores.GroupVersion().String(), "kind": "Restore",
				"metadata": map[string]any{
					"namespace": ds.GetNamespace(), "name": name,
					"labels":          map[string]any{api.Key("scheduled"): "restore-test"},
					"ownerReferences": dataSetOwner(ds),
				},
				"spec": map[string]any{"mode": api.ModeDrill, "dataSetRef": map[string]any{"name": ds.GetName()}, "recoveryPointRef": map[string]any{"id": latest},
					"schedule": started},
			}}
			_, err = s.Platform.Resource(Restores).Namespace(ds.GetNamespace()).Create(ctx, restore, metav1.CreateOptions{})
			switch {
			case err == nil || apierrors.IsAlreadyExists(err):
			case apierrors.IsForbidden(err) || apierrors.IsInvalid(err):
				refusal = &api.RefusedRun{Slot: metav1.NewTime(slot), Rule: i + 1, Class: failure.AdmissionRefused, Message: refusalMessage(err)}
			default:
				errs = append(errs, err)
			}
		}
	}
	return refusal, errors.Join(errs...)
}

// admissionMessage extracts the API server's explanation of a refused request.
func admissionMessage(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Message != "" {
		return status.Status().Message
	}
	return err.Error()
}

// refusalMessage is the refusal's own words, at most what a status message holds, cut on a character's boundary.
func refusalMessage(err error) string {
	message := admissionMessage(err)
	if len(message) > maxRefusal {
		cut := maxRefusal
		for cut > 0 && !utf8.RuneStart(message[cut]) {
			cut--
		}
		message = message[:cut]
	}
	return message
}

// maxRefusal is the most of a refusal's message a DataSet's status keeps.
const maxRefusal = 1024

func (s *Scheduler) reportOnce(message string) {
	if s.reported == nil {
		s.reported = map[string]bool{}
	}
	if !s.reported[message] && s.Log != nil {
		s.Log.Warn(message)
	}
	s.reported[message] = true
}

// dataSetOwner makes a run its DataSet's child, so Argo CD shows it under the DataSet and deleting the DataSet removes
// its runs; as the field of the run's metadata.
func dataSetOwner(ds *unstructured.Unstructured) []any {
	return []any{map[string]any{"apiVersion": ds.GetAPIVersion(), "kind": ds.GetKind(), "name": ds.GetName(), "uid": string(ds.GetUID()), "controller": true}}
}

// encodeSchedule is a run's schedule as the field of its spec.
func encodeSchedule(started api.RunSchedule) (map[string]any, error) {
	raw, err := json.Marshal(started)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(raw, &m)
}

// create starts the Backup of a DataSet's tier slot, recording the slot and its tier rule.
func (s *Scheduler) create(ctx context.Context, ds *unstructured.Unstructured, name string, started api.RunSchedule) error {
	schedule, err := encodeSchedule(started)
	if err != nil {
		return err
	}
	b := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": Backups.GroupVersion().String(), "kind": "Backup",
		"metadata": map[string]any{"namespace": ds.GetNamespace(), "name": name,
			"ownerReferences": dataSetOwner(ds)},
		"spec": map[string]any{"dataSetRef": map[string]any{"name": ds.GetName()}, "trigger": "schedule", "schedule": schedule},
	}}
	_, err = s.Platform.Resource(Backups).Namespace(ds.GetNamespace()).Create(ctx, b, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}
