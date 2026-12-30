package coordinator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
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
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
)

// Tiers are the admin's BackupTiers; DataSets v1alpha2 are the registrations the scheduler serves; Namespaces are read
// for their hold.
var (
	Tiers      = api.BackupTiers
	BoundSets  = api.DataSets
	Namespaces = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// LabelHold on a Namespace holds it: the scheduler starts no Backup and no restore test of its DataSets, and records
// why on each (class NamespaceHeld). Whatever holds the namespace's writers sets it, so that no run's Pods meet the
// hold; the annotation of the same key says why.
var LabelHold = api.Key("hold")

// Scheduler creates a Backup per registered DataSet and tier slot and may retry once after an input update.
// A slot whose Backup cannot start because an earlier run of the same DataSet is still going waits for it; once the slot has passed without its Backup it is
// recorded as skipped: the gap is visible, nothing piles up. Each DataSet's status says when its next backup and
// restore test are due and which slot waits or was skipped, naming the run that held it up.
type Scheduler struct {
	// DisablePeriodicRuns stops tier-based captures and restore tests while retaining normal history pruning.
	DisablePeriodicRuns bool
	Platform            dynamic.Interface
	// Points picks the points of the random restore tests of Sealed data sets; Kube and Journal hold the listings
	// those of External ones are picked from.
	Points  PointPicker
	Kube    kubernetes.Interface
	Journal string
	Now     func() time.Time
	Log     *slog.Logger
	// Events reports a waiting and a skipped slot on the DataSet; nil reports none.
	Events record.EventRecorder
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
	missed          map[string]missedPick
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
	maps.DeleteFunc(s.missed, func(_ string, m missedPick) bool { return s.Now().Sub(m.at) >= pickRetry })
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
	retry := map[string]captureRetry{}
	succeeded := map[string]time.Time{}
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
		if status.Phase == PhaseSucceeded && status.FinishedAt != nil && status.FinishedAt.After(succeeded[own]) {
			succeeded[own] = status.FinishedAt.Time
		}
		if spec.Trigger != "schedule" || spec.Schedule == nil {
			continue
		}
		if owner := metav1.GetControllerOf(&b); owner != nil && status.Phase == PhaseFailed &&
			status.Reason == string(failure.CaptureInputUpdated) && status.FinishedAt != nil && spec.Stop == nil {
			retry[b.GetNamespace()+"/"+b.GetName()] = captureRetry{owner.UID, *spec.Schedule, status.FinishedAt.Time}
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
		if s.DisablePeriodicRuns {
			errs = append(errs, s.record(ctx, &ds, status.ScheduleStatus, api.ScheduleStatus{OnDemand: true}))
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
				tests, err := s.scheduleTests(ctx, &ds, name, rules, latest, status.UnavailableRestoreTests)
				errs = append(errs, err)
				next = api.ScheduleStatus{NextRestoreTest: nextTest(s.Now(), name, rules, latest), RestoreTestCadences: testCadences(name, rules, latest),
					UnavailableRestoreTests: tests.unavailable, RefusedRestoreTest: tests.refusal}
				if tests.refusal != nil {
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
		tests, err := s.scheduleTests(ctx, &ds, name, t.RestoreTests, latest, status.UnavailableRestoreTests)
		errs = append(errs, err)
		key := ds.GetNamespace() + "/" + ds.GetName()
		if tests.refusal != nil {
			refused[key], refusedLabels[key] = 1, map[string]string{"namespace": ds.GetNamespace(), "data_set": ds.GetName()}
		}
		next := api.ScheduleStatus{
			NextBackup:              &api.NextRun{At: metav1.NewTime(slot.Add(t.every)), Tier: name, Every: t.CaptureEvery},
			NextRestoreTest:         nextTest(now, name, t.RestoreTests, latest),
			RestoreTestCadences:     testCadences(name, t.RestoreTests, latest),
			UnavailableRestoreTests: tests.unavailable,
			SkippedSlot:             status.SkippedSlot,
			RefusedRestoreTest:      tests.refusal,
		}
		own, err := s.slotName(ctx, Backups, &ds, ds.GetName(), slot)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		schedule := api.RunSchedule{Slot: metav1.NewTime(slot), Tier: name, Every: t.CaptureEvery}
		// Keep the failed run and its frozen approval intact. Only the original name can trigger the
		// retry. Its distinct suffix cannot collide with another DataSet's ordinary slot name.
		if r, ok := retry[ds.GetNamespace()+"/"+own]; ok && r.owner == ds.GetUID() &&
			r.schedule.Slot.Time.Equal(slot) && r.schedule.Tier == name && r.schedule.Every == t.CaptureEvery &&
			!now.Before(r.finished.Add(time.Minute)) && succeeded[key].Before(r.finished) {
			own = api.RunName(ds.GetName(), slot.UTC().Format("20060102t1504z")+"-retry")
		}
		why := ""
		if s.CaptureRefused != nil && !exists[ds.GetNamespace()+"/"+own] {
			why = s.CaptureRefused(ds.GetNamespace(), ds.GetName())
		}
		if blocking, running := active[key]; why != "" {
			// a quota refuses: the slot's Backup is not made, and the DataSet says which quota and that nothing is deleted
			next.RefusedBackup = &api.RefusedRun{Slot: metav1.NewTime(slot), Class: failure.StorageQuotaExceeded, Message: why}
		} else if !running {
			errs = append(errs, s.create(ctx, &ds, own, schedule))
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

type captureRetry struct {
	owner    types.UID
	schedule api.RunSchedule
	finished time.Time
}

// endedRun is a DataSet's newest finished scheduled Backup: its slot and how it ended.
type endedRun struct {
	slot  time.Time
	phase string
}

// holds returns, for one pass, why a namespace is held ("" when it is not), reading each namespace once: the annotation
// LabelHold of a namespace labelled LabelHold, or a default. A namespace that does not exist holds nothing.
func (s *Scheduler) holds() func(context.Context, string) (string, error) {
	seen := map[string]string{}
	return func(ctx context.Context, namespace string) (string, error) {
		if why, ok := seen[namespace]; ok {
			return why, nil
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
		seen[namespace] = why
		return why, nil
	}
}

// runnable are the selections of restore-test rules the scheduler runs, in the order a tie between them is broken.
var runnable = []string{api.SelectLatest, api.SelectOldest, api.SelectRandom}

// nextTest is the restore test due next among a tier's rules that the scheduler runs, once the DataSet has a sealed
// point; of tests due at the same time, the more frequent rule's, and of those the one of the newest point.
func nextTest(now time.Time, tier string, rules []tierTest, latest string) *api.NextRun {
	if latest == "" {
		return nil
	}
	var next *api.NextRun
	var cadence time.Duration // the next's
	for _, site := range testedSites(rules) {
		for _, sel := range runnable {
			for i, rule := range rules {
				every, err := api.ParseCadence(rule.Every)
				if err != nil || rule.SiteRef != site || !slices.Contains(rule.Select, sel) {
					continue
				}
				at := Slot(now, every).Add(every)
				// of rules due together the more frequent one is the next: its cadence is the one the tests are expected at
				if next == nil || at.Before(next.At.Time) || (at.Equal(next.At.Time) && every < cadence) {
					next, cadence = &api.NextRun{At: metav1.NewTime(at), Tier: tier, Every: rule.Every, Rule: i + 1, Select: sel, Site: site}, every
				}
			}
		}
	}
	return next
}

// testedSites are the sites a tier's rules name, sorted, those that name none ("") first.
func testedSites(rules []tierTest) []string {
	sites := make([]string, len(rules))
	for i, rule := range rules {
		sites[i] = rule.SiteRef
	}
	slices.Sort(sites)
	return slices.Compact(sites)
}

// testCadences is how often each selection of a tier's rules is tested at each site they name, the shortest cadence of
// each, once the DataSet has a sealed point. A tier whose rules test the newest point alone and name no site has none:
// nextRestoreTest says its cadence.
func testCadences(tier string, rules []tierTest, latest string) []api.TestCadence {
	if latest == "" {
		return nil
	}
	var out []api.TestCadence
	for _, site := range testedSites(rules) {
		for _, sel := range runnable {
			shortest := api.TestCadence{Tier: tier, Select: sel, Site: site}
			var cadence time.Duration
			for _, rule := range rules {
				every, err := api.ParseCadence(rule.Every)
				if err == nil && rule.SiteRef == site && slices.Contains(rule.Select, sel) && (shortest.Every == "" || every < cadence) {
					shortest.Every, cadence = rule.Every, every
				}
			}
			if shortest.Every != "" {
				out = append(out, shortest)
			}
		}
	}
	if len(out) == 1 && out[0].Select == api.SelectLatest && out[0].Site == "" {
		return nil
	}
	return out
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
		"onDemand":                field(now.OnDemand, now.OnDemand),
		"nextBackup":              field(now.NextBackup, now.NextBackup != nil),
		"nextRestoreTest":         field(now.NextRestoreTest, now.NextRestoreTest != nil),
		"restoreTestCadences":     field(now.RestoreTestCadences, now.RestoreTestCadences != nil),
		"unavailableRestoreTests": field(now.UnavailableRestoreTests, now.UnavailableRestoreTests != nil),
		"waitingSlot":             field(now.WaitingSlot, now.WaitingSlot != nil),
		"skippedSlot":             field(now.SkippedSlot, now.SkippedSlot != nil),
		"refusedRestoreTest":      field(now.RefusedRestoreTest, now.RefusedRestoreTest != nil),
		"refusedBackup":           field(now.RefusedBackup, now.RefusedBackup != nil),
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
		return x.At.Equal(&y.At) && x.Tier == y.Tier && x.Every == y.Every && x.Rule == y.Rule && x.Select == y.Select && x.Site == y.Site
	}
	slot := func(x, y *api.BlockedSlot) bool { return (x == nil && y == nil) || sameSlot(x, y) }
	refusal := func(x, y *api.RefusedRun) bool { return (x == nil && y == nil) || sameRefusal(x, y) }
	return a.OnDemand == b.OnDemand && run(a.NextBackup, b.NextBackup) && run(a.NextRestoreTest, b.NextRestoreTest) && slot(a.WaitingSlot, b.WaitingSlot) &&
		slices.Equal(a.RestoreTestCadences, b.RestoreTestCadences) && slices.Equal(a.UnavailableRestoreTests, b.UnavailableRestoreTests) &&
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

// tierTest is one restore-test rule of a tier: how often, which points and, where it names one, the site whose copy of
// them it tests.
type tierTest struct {
	Every   string   `json:"every"`
	Select  []string `json:"select"`
	SiteRef string   `json:"siteRef"`
}

// dueTest is a selection's restore test of the current slot of a tier rule.
type dueTest struct {
	selection  string
	site       string // the rule's siteRef
	rule       int    // from 1
	every      string
	slot, ends time.Time
	name       string
	point      string
}

// scheduled is what scheduleTests found of a DataSet's restore tests besides the Restores it created.
type scheduled struct {
	refusal     *api.RefusedRun
	unavailable []api.UnavailableTest
}

// scheduleTests creates the restore tests that are due: one per selection, site and slot of the tier's rules, its
// Restore named after all three and holding the point it restores, chosen when it is created (pickPoint) and by no
// later pass. A rule's site says where the test reads the point, never which point it selects, so that a point whose
// copy the site lacks is tested, and not one the site happens to hold.
// Where a rule selects more than the newest point or names a site, a DataSet's scheduled restore tests run one after
// the other, the longest waiting slot first; since a test may never end, the newest point's of the rules that name no
// site waits for a quarter of its slot at most, and selections that come to the same point at the same site become one
// test that says it covers them all.
// A DataSet without a sealed point gets no restore test until it has one. A selection that cannot be tested is returned
// for the DataSet's status, and so is a restore test the cluster's admission refuses: the refusal names what to fix, and
// every other test and DataSet goes on.
func (s *Scheduler) scheduleTests(ctx context.Context, ds *unstructured.Unstructured, tier string, rules []tierTest, latest string, previous []api.UnavailableTest) (scheduled, error) {
	var out scheduled
	var errs []error
	var due []dueTest
	ordered := false // whether a rule selects more than the newest point or names a site
	for i, rule := range rules {
		every, err := api.ParseCadence(rule.Every)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, sel := range rule.Select {
			if !slices.Contains(runnable, sel) {
				out.unavailable = append(out.unavailable, api.UnavailableTest{Select: sel, Site: rule.SiteRef, Rule: i + 1, Reason: api.ReasonUnsupportedSelection,
					Message: fmt.Sprintf("this build of the platform cannot run the selection %q", sel)})
				continue
			}
			ordered = ordered || sel != api.SelectLatest || rule.SiteRef != ""
			slot := Slot(s.Now(), every)
			if latest == "" || slices.ContainsFunc(due, func(t dueTest) bool {
				return t.selection == sel && t.site == rule.SiteRef && t.slot.Equal(slot)
			}) {
				continue
			}
			stem := ds.GetName() + "-test-" + sel
			if rule.SiteRef != "" {
				stem += "-" + rule.SiteRef
			}
			name, err := s.slotName(ctx, Restores, ds, stem, slot)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			due = append(due, dueTest{selection: sel, site: rule.SiteRef, rule: i + 1, every: rule.Every, slot: slot, ends: slot.Add(every), name: name})
		}
	}
	busy, covered := false, []coveredTest{}
	if ordered && len(due) > 0 {
		var err error
		if busy, covered, err = s.testsOf(ctx, ds); err != nil {
			return out, errors.Join(append(errs, err)...)
		}
	}
	var pending []dueTest
	for _, t := range due {
		if slices.ContainsFunc(covered, func(c coveredTest) bool {
			return c.Select == t.selection && c.site == t.site && c.Slot.Time.Equal(t.slot)
		}) {
			continue
		}
		// the slot's Restore holds its choice: a later pass chooses nothing
		if _, err := s.Platform.Resource(Restores).Namespace(ds.GetNamespace()).Get(ctx, t.name, metav1.GetOptions{}); err == nil {
			continue
		} else if !apierrors.IsNotFound(err) {
			errs = append(errs, err)
			continue
		}
		pending = append(pending, t)
	}
	if busy {
		// nothing is chosen while a test runs, so what was found of the waiting ones stays
		for _, u := range previous {
			if slices.ContainsFunc(pending, func(t dueTest) bool { return t.selection == u.Select && t.site == u.Site }) {
				out.unavailable = append(out.unavailable, u)
			}
		}
		pending = slices.DeleteFunc(pending, func(t dueTest) bool {
			return t.selection != api.SelectLatest || t.site != "" || s.Now().Before(t.slot.Add(t.ends.Sub(t.slot)/4))
		})
	}
	slices.SortStableFunc(pending, func(a, b dueTest) int {
		return cmp.Or(a.slot.Compare(b.slot), cmp.Compare(a.site, b.site), cmp.Compare(slices.Index(runnable, a.selection), slices.Index(runnable, b.selection)))
	})
	chosen := pending[:0]
	for _, t := range pending {
		point, unavailable, err := s.choose(ctx, ds, t, latest)
		errs = append(errs, err)
		if unavailable != nil {
			out.unavailable = append(out.unavailable, *unavailable)
		}
		if point != "" {
			t.point = point
			chosen = append(chosen, t)
		}
	}
	for len(chosen) > 0 {
		// the tests of one point at one site become one, named after the one whose slot lasts longest: the Restore is kept
		// while its slot runs, and with it what it covers. The same point at two sites is two tests
		var same, rest []dueTest
		for _, t := range chosen {
			if t.point == chosen[0].point && t.site == chosen[0].site {
				same = append(same, t)
			} else {
				rest = append(rest, t)
			}
		}
		chosen = rest
		slices.SortStableFunc(same, func(a, b dueTest) int { return b.ends.Compare(a.ends) })
		created, refusal, err := s.createTest(ctx, ds, tier, same[0], same[1:])
		errs = append(errs, err)
		if refusal != nil {
			out.refusal = refusal
		}
		if created && ordered {
			break // the others wait for this one
		}
	}
	slices.SortFunc(out.unavailable, func(a, b api.UnavailableTest) int {
		return cmp.Or(cmp.Compare(a.Select, b.Select), cmp.Compare(a.Site, b.Site), cmp.Compare(a.Rule, b.Rule))
	})
	return out, errors.Join(errs...)
}

// coveredTest is a selection and slot a scheduled restore test covers besides its own, at the site whose copy it reads.
type coveredTest struct {
	api.CoveredTest
	site string
}

// testsOf is what a DataSet's scheduled restore tests say: whether one has not finished, and the selections and slots
// they cover besides their own.
func (s *Scheduler) testsOf(ctx context.Context, ds *unstructured.Unstructured) (bool, []coveredTest, error) {
	list, err := s.Platform.Resource(Restores).Namespace(ds.GetNamespace()).List(ctx, metav1.ListOptions{LabelSelector: api.Key("scheduled") + "=restore-test"})
	if err != nil {
		return false, nil, err
	}
	busy, covered := false, []coveredTest{}
	for _, r := range list.Items {
		var spec restoreSpec
		var status restoreStatus
		if err := errors.Join(api.Decode(r.Object, &spec, "spec"), api.Decode(r.Object, &status, "status")); err != nil {
			return false, nil, err
		}
		if spec.DataSetRef.Name != ds.GetName() {
			continue
		}
		busy = busy || !api.RestoreFinished(status.Phase)
		for _, c := range spec.Schedule.Covers {
			covered = append(covered, coveredTest{c, spec.Schedule.Site})
		}
	}
	return busy, covered, nil
}

// createTest creates the Restore of a due test that also stands for covered; it says whether it did, or why the cluster
// refused.
func (s *Scheduler) createTest(ctx context.Context, ds *unstructured.Unstructured, tier string, t dueTest, covered []dueTest) (bool, *api.RefusedRun, error) {
	schedule := api.RunSchedule{Slot: metav1.NewTime(t.slot), Tier: tier, Every: t.every, Rule: t.rule, Select: t.selection, Site: t.site}
	for _, c := range covered {
		schedule.Covers = append(schedule.Covers, api.CoveredTest{Select: c.selection, Slot: metav1.NewTime(c.slot)})
	}
	started, err := encodeSchedule(schedule)
	if err != nil {
		return false, nil, err
	}
	restore := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": Restores.GroupVersion().String(), "kind": "Restore",
		"metadata": map[string]any{
			"namespace": ds.GetNamespace(), "name": t.name,
			"labels":          map[string]any{api.Key("scheduled"): "restore-test"},
			"ownerReferences": dataSetOwner(ds),
		},
		"spec": map[string]any{"mode": api.ModeDrill, "dataSetRef": map[string]any{"name": ds.GetName()}, "recoveryPointRef": map[string]any{"id": t.point},
			"schedule": started},
	}}
	_, err = s.Platform.Resource(Restores).Namespace(ds.GetNamespace()).Create(ctx, restore, metav1.CreateOptions{})
	switch {
	case err == nil || apierrors.IsAlreadyExists(err):
		return true, nil, nil
	case apierrors.IsForbidden(err) || apierrors.IsInvalid(err):
		return false, &api.RefusedRun{Slot: metav1.NewTime(t.slot), Rule: t.rule, Class: failure.AdmissionRefused, Message: refusalMessage(err)}, nil
	}
	return false, nil, err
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
