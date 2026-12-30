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

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// maxRestoreRecords is how many finished restores of a data set the journal keeps, the newest.
const maxRestoreRecords = 500

// restoreRecordsKey is the key of a data set's records in its ConfigMap: JSON, gzip-compressed.
const restoreRecordsKey = "restores.json.gz"

// RestoreRecord is the record of one finished Restore, kept in the journal: a restore test, a separate copy, a
// restore into a store or a restore of an external point. It outlives the Restore, so who restored which point, how
// it ended, how long it took and how old the data was stay known after the Restore is deleted or pruned.
type RestoreRecord struct {
	Restore   string `json:"restore"`
	UID       string `json:"uid"`
	Namespace string `json:"namespace"`
	DataSet   string `json:"dataSet"`
	Mode      string `json:"mode"`
	// Check is api.CheckReplacement for a replacement check (spec.replacementCheck), a restore test of an older point with
	// the procedure that replaces its frozen one, and api.CheckOlderPoint for a person's restore test of an older point;
	// neither is a restore test of the data set's newest point.
	Check string `json:"check,omitempty"`
	// RequestedBy is the person admission recorded; Schedule the tier rule of a scheduled restore test.
	RequestedBy string         `json:"requestedBy,omitempty"`
	Reason      string         `json:"reason,omitempty"`
	Schedule    map[string]any `json:"schedule,omitempty"`
	// Tier is the tier whose recovery targets the restore is held to: the rule's of a scheduled restore test, else
	// the data set's when the restore ended.
	Tier string `json:"tier,omitempty"`
	// Started is the Restore's request, Finished when the coordinator recorded its end.
	Started  string `json:"started,omitempty"`
	Finished string `json:"finished"`
	// Seconds is how long the restore took, from its request to its end. DataAgeSeconds is how old the restored
	// data was at the request, from the point's time: what a restore at that moment loses; nil when the point's
	// time is not known, as for a restore that failed before it found its point.
	Seconds        float64  `json:"seconds"`
	DataAgeSeconds *float64 `json:"dataAgeSeconds,omitempty"`
	// Phase is how the restore ended, Class and Message its outcome condition's reason and message.
	Phase   string `json:"phase"`
	Class   string `json:"class,omitempty"`
	Message string `json:"message,omitempty"`
	// Point is the point restored: its ID, an into's final point, or an external point's name at its maker's.
	// Backup is the run of the backup a sealed point lies in.
	Point  string `json:"point,omitempty"`
	Backup string `json:"backup,omitempty"`
	// Target is the store the restore wrote: a separate copy's new store, or the existing store of an into.
	Target *statusTarget `json:"target,omitempty"`
	// External is the Restore's whole status.external: the copy at the points' maker, the seconds it was exposed
	// and whether it is released; nil for a sealed point.
	External *restoreExternal `json:"external,omitempty"`
}

// Passed reports whether the restore ended as asked: verified, or restored and checked.
func (r RestoreRecord) Passed() bool { return r.Phase == api.Succeeded }

// RestoreRecordsName names the ConfigMap in the journal that holds the records of a data set's finished restores.
func RestoreRecordsName(namespace, dataSet string) string {
	return fmt.Sprintf("yoink-restores-%x", sha256.Sum256([]byte(namespace+"/"+dataSet)))[:48]
}

// RestoreRecords reads the records of a data set's finished restores from the journal, oldest first; none when no
// restore of it ended yet.
func RestoreRecords(ctx context.Context, kube kubernetes.Interface, journal, namespace, dataSet string) ([]RestoreRecord, error) {
	cm, err := kube.CoreV1().ConfigMaps(journal).Get(ctx, RestoreRecordsName(namespace, dataSet), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return unpackRecords(cm.BinaryData[restoreRecordsKey])
}

func unpackRecords(raw []byte) ([]RestoreRecord, error) {
	var records []RestoreRecord
	err := unpackJSON(raw, &records)
	return records, err
}

func packRecords(records []RestoreRecord) ([]byte, error) {
	raw, err := json.Marshal(records)
	if err != nil {
		return nil, err
	}
	return packJSON(raw)
}

// recordRestore keeps the record of a Restore that ends: in the journal, and the newest in short in its DataSet's
// status. Every Restore's end goes through it before the Restore reports that end, whatever its mode and whoever
// made its point, so a Restore that says it ended has its record.
func (r *Runner) recordRestore(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus) error {
	if spec.DataSetRef.Name == "" {
		return nil
	}
	tier, err := r.dataSetTier(ctx, restore.GetNamespace(), spec.DataSetRef.Name)
	if err != nil {
		return fmt.Errorf("the restore's tier: %w", err)
	}
	return r.keepAndShow(ctx, restore.GetNamespace(), spec.DataSetRef.Name, recordOf(restore, spec, status, tier, r.Now()))
}

// keepAndShow writes records of one data set's finished Restores into the journal and the newest into its status.
func (r *Runner) keepAndShow(ctx context.Context, namespace, dataSet string, add ...RestoreRecord) error {
	records, err := r.keepRecords(ctx, namespace, dataSet, add...)
	if err != nil {
		return fmt.Errorf("the restore's record in the journal: %w", err)
	}
	if err := r.showRestores(ctx, namespace, dataSet, records); err != nil {
		return fmt.Errorf("the restore's record in the DataSet's status: %w", err)
	}
	return nil
}

// RecordFinished writes the record of every finished Restore that has none: one that ended before the coordinator
// kept records of every restore. Each gets the time its outcome was recorded as its end and joins its data set's
// records in the order they ended, so the DataSets' status and the restore series say how the newest restores went
// without waiting for the next one. Every Restore that ends later is recorded as it ends, so once the records of all
// the given Restores are written the Runner does not look again.
func (r *Runner) RecordFinished(ctx context.Context, restores []unstructured.Unstructured) error {
	if r.recorded {
		return nil
	}
	type dataSet struct{ namespace, name string }
	finished := map[dataSet][]*unstructured.Unstructured{}
	for i := range restores {
		restore := &restores[i]
		spec := requestOf(restore)
		if phase, _, _ := unstructured.NestedString(restore.Object, "status", "phase"); spec.DataSetRef.Name != "" && api.RestoreFinished(phase) {
			k := dataSet{restore.GetNamespace(), spec.DataSetRef.Name}
			finished[k] = append(finished[k], restore)
		}
	}
	var errs []error
	for ds, ended := range finished {
		have, err := RestoreRecords(ctx, r.Kube, r.Journal, ds.namespace, ds.name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		tier, err := r.dataSetTier(ctx, ds.namespace, ds.name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var add []RestoreRecord
		for _, restore := range ended {
			var status restoreStatus
			if slices.ContainsFunc(have, func(rec RestoreRecord) bool { return rec.UID == string(restore.GetUID()) }) || api.Decode(restore.Object, &status, "status") != nil {
				continue
			}
			at := restore.GetCreationTimestamp().Time
			if c := meta.FindStatusCondition(status.Conditions, Succeeded); c != nil && !c.LastTransitionTime.IsZero() {
				at = c.LastTransitionTime.Time
			}
			add = append(add, recordOf(restore, requestOf(restore), status, tier, at))
		}
		if len(add) > 0 {
			errs = append(errs, r.keepAndShow(ctx, ds.namespace, ds.name, add...))
		}
	}
	err := errors.Join(errs...)
	r.recorded = err == nil
	return err
}

// dataSetTier is a data set's tier as the enrollment records it; "" for a data set without one or one that is gone.
func (r *Runner) dataSetTier(ctx context.Context, namespace, name string) (string, error) {
	ds, err := r.Platform.Resource(BoundSets).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	tier, _, _ := unstructured.NestedString(ds.Object, "status", "enrollment", "tier")
	return tier, nil
}

// recordOf is the record of a Restore that ended at the given time with the given status. Its tier is the tier of
// the rule that scheduled it, else its data set's.
func recordOf(restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus, tier string, now time.Time) RestoreRecord {
	if scheduled, _, _ := unstructured.NestedString(restore.Object, "spec", "schedule", "tier"); scheduled != "" {
		tier = scheduled
	}
	record := RestoreRecord{Restore: restore.GetName(), UID: string(restore.GetUID()), Namespace: restore.GetNamespace(), DataSet: spec.DataSetRef.Name,
		Mode: spec.Mode, RequestedBy: spec.Authorization.RequestedBy, Reason: spec.Reason, Tier: tier, Finished: stamp(now), Phase: status.Phase,
		Point: spec.RecoveryPointRef.ID, Backup: status.Backup, Target: status.Target}
	record.Schedule, _, _ = unstructured.NestedMap(restore.Object, "spec", "schedule")
	if _, found, _ := unstructured.NestedMap(restore.Object, "spec", "replacementCheck"); found {
		record.Check = api.CheckReplacement
	} else if status.OlderPoint {
		record.Check = api.CheckOlderPoint
	}
	if c := meta.FindStatusCondition(status.Conditions, Succeeded); c != nil {
		record.Class, record.Message = c.Reason, c.Message
	}
	var made time.Time // the point's time
	if run, err := repository.RunTime(status.Backup); err == nil {
		made = run
	}
	switch {
	case status.External != nil:
		x := *status.External
		record.External = &x
		if x.Point != nil {
			record.Point = x.Point.ID
			made, _ = time.Parse(time.RFC3339, x.Point.Created)
		}
	case spec.Mode == api.ModeInto:
		record.Point = status.FinalPoint
		if spec.Import.Name != "" {
			record.Point = spec.Import.Point
		}
		if t := spec.Authorization.Target; t.Name != "" {
			record.Target = &statusTarget{APIVersion: t.APIVersion, Kind: t.Kind, Name: t.Name}
		}
	}
	started := restore.GetCreationTimestamp().Time
	if started.IsZero() {
		return record
	}
	record.Started, record.Seconds = stamp(started), now.Sub(started).Seconds()
	if !made.IsZero() {
		age := started.Sub(made).Seconds()
		record.DataAgeSeconds = &age
	}
	return record
}

// keepRecords writes finished Restores' records into their data set's ConfigMap in the journal: each once, by its
// Restore's UID, in the order the restores ended, keeping the newest maxRestoreRecords. It returns the data set's
// records, oldest first.
func (r *Runner) keepRecords(ctx context.Context, namespace, dataSet string, add ...RestoreRecord) ([]RestoreRecord, error) {
	maps := r.Kube.CoreV1().ConfigMaps(r.Journal)
	name := RestoreRecordsName(namespace, dataSet)
	cm, err := maps.Get(ctx, name, metav1.GetOptions{})
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		return nil, err
	}
	var records []RestoreRecord
	if !missing {
		// records that do not read back are not worth losing these for
		records, _ = unpackRecords(cm.BinaryData[restoreRecordsKey])
	}
	before := len(records)
	for _, record := range add {
		if !slices.ContainsFunc(records, func(have RestoreRecord) bool { return have.UID == record.UID }) {
			records = append(records, record)
		}
	}
	if len(records) == before {
		return records, nil
	}
	// a record of a restore that ended earlier than the newest kept one takes its place among them
	slices.SortStableFunc(records, func(a, b RestoreRecord) int { return strings.Compare(a.Finished, b.Finished) })
	if len(records) > maxRestoreRecords {
		records = records[len(records)-maxRestoreRecords:]
	}
	packed, err := packRecords(records)
	if err != nil {
		return nil, err
	}
	if missing {
		_, err = maps.Create(ctx, &core.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: r.Journal, Name: name, Labels: map[string]string{api.Key("component"): "restore-records"},
				Annotations: map[string]string{api.Key("data-set"): namespace + "/" + dataSet}},
			BinaryData: map[string][]byte{restoreRecordsKey: packed},
		}, metav1.CreateOptions{})
		return records, err
	}
	copy := cm.DeepCopy()
	copy.BinaryData = map[string][]byte{restoreRecordsKey: packed}
	_, err = maps.Update(ctx, copy, metav1.UpdateOptions{})
	return records, err
}

// shownRestores is how many finished restores a DataSet's status shows, the newest; maxReason how much of a reason.
const (
	shownRestores = 10
	// shownOlder bounds what the status shows besides them, so that no number of sites outgrows its CRD's list
	shownOlder = 100
	maxReason  = 256
)

// restoreSummary is one finished restore in a DataSet's status.restores (v1alpha2.DataSetRestore).
type restoreSummary struct {
	Restore        string `json:"restore"`
	Mode           string `json:"mode,omitempty"`
	Check          string `json:"check,omitempty"`
	Class          string `json:"class,omitempty"`
	RequestedBy    string `json:"requestedBy,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Tier           string `json:"tier,omitempty"`
	Finished       string `json:"finished"`
	Phase          string `json:"phase"`
	Point          string `json:"point,omitempty"`
	Seconds        *int64 `json:"seconds,omitempty"`
	DataAgeSeconds *int64 `json:"dataAgeSeconds,omitempty"`
	Copy           string `json:"copy,omitempty"`
	ExposedSeconds *int64 `json:"exposedSeconds,omitempty"`
	Released       string `json:"released,omitempty"`
	Unreleased     string `json:"unreleased,omitempty"`
	// Selects are what a scheduled restore test selected, where that is more than the newest point.
	Selects []string `json:"selects,omitempty"`
	// Site is the site whose copy a scheduled restore test read, where its rule names one.
	Site string `json:"site,omitempty"`
}

// shownRecords are the records a DataSet's status shows, oldest first: the newest shownRestores and, when they are
// older than those, the newest restore test, the newest restore a person asked for and the newest replacement check,
// so the status always says how each of the three last went; a restore test of each other selection than the newest
// point counts as a kind of its own, and so does each selection's at each site a rule names.
func shownRecords(records []RestoreRecord) []RestoreRecord {
	from := max(0, len(records)-shownRestores)
	kinds := []func(RestoreRecord) bool{
		func(rec RestoreRecord) bool { return recordKind(rec) == "restore" },
		func(rec RestoreRecord) bool { return recordKind(rec) == api.CheckReplacement },
	}
	sites := make([]string, len(records))
	for i, rec := range records {
		sites[i] = recordSite(rec)
	}
	slices.Sort(sites)
	for _, site := range slices.Compact(sites) {
		for _, selection := range runnable {
			kinds = append(kinds, func(rec RestoreRecord) bool {
				selections := recordSelections(rec)
				return recordKind(rec) == "drill" && recordSite(rec) == site &&
					(slices.Contains(selections, selection) || (selections == nil && selection == api.SelectLatest))
			})
		}
	}
	var kept []int // of the records older than the newest
	for _, is := range kinds {
		if slices.ContainsFunc(records[from:], is) {
			continue
		}
		for i := from - 1; i >= 0; i-- {
			if is(records[i]) {
				kept = append(kept, i)
				break
			}
		}
	}
	slices.Sort(kept)
	kept = slices.Compact(kept)
	var shown []RestoreRecord
	for _, i := range kept[max(0, len(kept)-shownOlder):] {
		shown = append(shown, records[i])
	}
	return append(shown, records[from:]...)
}

// recordSelections are what a scheduled restore test selected, itself and what it covers, where that is more than the
// newest point; nil otherwise: a test of the newest point, a person's, a change test and a replacement check select
// nothing. Only the scheduler records a select, so covers without one say nothing.
func recordSelections(rec RestoreRecord) []string {
	selection, _ := rec.Schedule["select"].(string)
	if selection == "" || recordKind(rec) != "drill" {
		return nil
	}
	out := []string{selection}
	covers, _ := rec.Schedule["covers"].([]any)
	for _, c := range covers {
		m, _ := c.(map[string]any)
		if covered, _ := m["select"].(string); covered != "" && !slices.Contains(out, covered) {
			out = append(out, covered)
		}
	}
	if len(out) == 1 && selection == api.SelectLatest {
		return nil
	}
	return out
}

// recordSite is the site whose copy a scheduled restore test read, "" where its rule names none and for every other
// restore.
func recordSite(rec RestoreRecord) string {
	site, _ := rec.Schedule["site"].(string)
	return site
}

// recordKind is what a record is: its Check where it has one, else a restore test (`drill`) or a restore a person
// asked for.
func recordKind(rec RestoreRecord) string {
	switch {
	case rec.Check != "":
		return rec.Check
	case rec.Mode == api.ModeDrill:
		return "drill"
	}
	return "restore"
}

func summaryOf(rec RestoreRecord) restoreSummary {
	s := restoreSummary{Restore: rec.Restore, Mode: rec.Mode, Check: rec.Check, Class: rec.Class, RequestedBy: rec.RequestedBy, Reason: rec.Reason, Tier: rec.Tier, Finished: rec.Finished,
		Phase: rec.Phase, Point: rec.Point, Selects: recordSelections(rec), Site: recordSite(rec)}
	if len(s.Reason) > maxReason {
		s.Reason = s.Reason[:maxReason]
	}
	if rec.Started != "" {
		seconds := int64(rec.Seconds)
		s.Seconds = &seconds
	}
	if rec.DataAgeSeconds != nil {
		age := int64(*rec.DataAgeSeconds)
		s.DataAgeSeconds = &age
	}
	if rec.Mode == api.ModeBeside && rec.Target != nil {
		s.Copy = rec.Target.Name
	}
	if x := rec.External; x != nil {
		s.ExposedSeconds, s.Released, s.Unreleased = x.ExposedSeconds, x.Released, x.Unreleased
		if len(s.Unreleased) > maxListError {
			s.Unreleased = s.Unreleased[:maxListError]
		}
		if x.Copy != nil {
			s.Copy = x.Copy.Name
		}
	}
	return s
}

// showRestores writes the newest of a data set's records into its DataSet's status.restores, where whoever may read
// the DataSet sees them after their Restores are gone, and the age reader takes the restore series from.
func (r *Runner) showRestores(ctx context.Context, namespace, dataSet string, records []RestoreRecord) error {
	records = shownRecords(records)
	shown := make([]restoreSummary, len(records))
	for i, rec := range records {
		shown[i] = summaryOf(rec)
	}
	patch, err := json.Marshal(map[string]any{"status": map[string]any{"restores": shown}})
	if err != nil {
		return err
	}
	_, err = r.Platform.Resource(BoundSets).Namespace(namespace).Patch(ctx, dataSet, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "yoink-restores"}, "status")
	if apierrors.IsNotFound(err) {
		return nil // the journal keeps the record of a data set that is gone
	}
	return err
}
