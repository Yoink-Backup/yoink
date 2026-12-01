package coordinator

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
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
	if len(raw) == 0 {
		return nil, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var records []RestoreRecord
	return records, json.NewDecoder(zr).Decode(&records)
}

func packRecords(records []RestoreRecord) ([]byte, error) {
	raw, err := json.Marshal(records)
	if err != nil {
		return nil, err
	}
	var packed bytes.Buffer
	zw := gzip.NewWriter(&packed)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return packed.Bytes(), nil
}

// recordRestore keeps the record of a Restore that ends: in the journal, and the newest in short in its DataSet's
// status. Every Restore's end goes through it before the Restore reports that end, whatever its mode and whoever
// made its point, so a Restore that says it ended has its record.
func (r *Runner) recordRestore(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus) error {
	if spec.DataSetRef.Name == "" {
		return nil
	}
	tier, err := r.restoreTier(ctx, restore)
	if err != nil {
		return fmt.Errorf("the restore's tier: %w", err)
	}
	records, err := r.keepRecord(ctx, r.recordOf(restore, spec, status, tier))
	if err != nil {
		return fmt.Errorf("the restore's record in the journal: %w", err)
	}
	if err := r.showRestores(ctx, restore.GetNamespace(), spec.DataSetRef.Name, records); err != nil {
		return fmt.Errorf("the restore's record in the DataSet's status: %w", err)
	}
	return nil
}

// restoreTier is the tier a Restore's times are held to: the tier of the rule that scheduled it, else its data set's
// as the enrollment records it; "" for a data set without one or one that is gone.
func (r *Runner) restoreTier(ctx context.Context, restore *unstructured.Unstructured) (string, error) {
	if tier, _, _ := unstructured.NestedString(restore.Object, "spec", "schedule", "tier"); tier != "" {
		return tier, nil
	}
	name, _, _ := unstructured.NestedString(restore.Object, "spec", "dataSetRef", "name")
	ds, err := r.Platform.Resource(BoundSets).Namespace(restore.GetNamespace()).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	tier, _, _ := unstructured.NestedString(ds.Object, "status", "enrollment", "tier")
	return tier, nil
}

// recordOf is the record of a Restore that ends now with the given status.
func (r *Runner) recordOf(restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus, tier string) RestoreRecord {
	now := r.Now()
	record := RestoreRecord{Restore: restore.GetName(), UID: string(restore.GetUID()), Namespace: restore.GetNamespace(), DataSet: spec.DataSetRef.Name,
		Mode: spec.Mode, RequestedBy: spec.Authorization.RequestedBy, Reason: spec.Reason, Tier: tier, Finished: stamp(now), Phase: status.Phase,
		Point: spec.RecoveryPointRef.ID, Backup: status.Backup, Target: status.Target}
	record.Schedule, _, _ = unstructured.NestedMap(restore.Object, "spec", "schedule")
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

// keepRecord writes a finished Restore's record into its data set's ConfigMap in the journal: once per Restore, by
// its UID, keeping the newest maxRestoreRecords. It returns the data set's records, oldest first.
func (r *Runner) keepRecord(ctx context.Context, record RestoreRecord) ([]RestoreRecord, error) {
	maps := r.Kube.CoreV1().ConfigMaps(r.Journal)
	name := RestoreRecordsName(record.Namespace, record.DataSet)
	cm, err := maps.Get(ctx, name, metav1.GetOptions{})
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		return nil, err
	}
	var records []RestoreRecord
	if !missing {
		// records that do not read back are not worth losing this one for
		records, _ = unpackRecords(cm.BinaryData[restoreRecordsKey])
	}
	if slices.ContainsFunc(records, func(have RestoreRecord) bool { return have.UID == record.UID }) {
		return records, nil
	}
	records = append(records, record)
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
				Annotations: map[string]string{api.Key("data-set"): record.Namespace + "/" + record.DataSet}},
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
	maxReason     = 256
)

// restoreSummary is one finished restore in a DataSet's status.restores (v1alpha2.DataSetRestore).
type restoreSummary struct {
	Restore        string `json:"restore"`
	Mode           string `json:"mode,omitempty"`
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
}

// shownRecords are the records a DataSet's status shows, oldest first: the newest shownRestores and, when they are
// older than those, the newest restore test and the newest restore a person asked for, so the status always says how
// each of the two last went.
func shownRecords(records []RestoreRecord) []RestoreRecord {
	from := max(0, len(records)-shownRestores)
	shown := slices.Clone(records[from:])
	for _, test := range []bool{false, true} {
		is := func(rec RestoreRecord) bool { return (rec.Mode == api.ModeDrill) == test }
		if slices.ContainsFunc(shown, is) {
			continue
		}
		for i := from - 1; i >= 0; i-- {
			if is(records[i]) {
				shown = append([]RestoreRecord{records[i]}, shown...)
				break
			}
		}
	}
	return shown
}

func summaryOf(rec RestoreRecord) restoreSummary {
	s := restoreSummary{Restore: rec.Restore, Mode: rec.Mode, RequestedBy: rec.RequestedBy, Reason: rec.Reason, Tier: rec.Tier, Finished: rec.Finished,
		Phase: rec.Phase, Point: rec.Point}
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
