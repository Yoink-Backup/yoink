package online

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// maxReason is the most characters of a person's reason, as the CRDs declare it.
const maxReason = 1024

// FieldManager is the program's own on the Backups and Restores it asks for and on the stops it adds to them.
const FieldManager = "yoink-cli"

// ReasonTooLong reports whether a person's reason is longer than the CRDs allow: they count characters, not bytes.
func ReasonTooLong(reason string) bool { return utf8.RuneCountInString(reason) > maxReason }

// ErrNoRun says that a namespace holds no Backup or procedure Restore of the name.
var ErrNoRun = errors.New("no Backup or procedure Restore of that name")

// pointRestores are the procedure Restores, which name a DataSet and a recovery point.
var pointRestores = schema.GroupVersionResource{Group: api.Group, Version: api.Version, Resource: "restores"}

// ErrNoPoint says that a data set has no sealed recovery point yet, so there is none to test.
var ErrNoPoint = errors.New("no sealed recovery point yet")

// ErrNotProcedure says that a data set is no procedure-bound DataSet.
var ErrNotProcedure = errors.New("no procedure-bound DataSet")

// RequestBackup asks for a backup of a procedure-bound DataSet now, with the caller's identity: a Backup with trigger
// request and the person's reason, named after the data set and the time. Admission records who asked
// (requestedBy), so the request names nobody. ErrNotProcedure: the data set is not procedure-bound.
func RequestBackup(ctx context.Context, dyn dynamic.Interface, namespace, dataSet, reason string, now time.Time) (string, error) {
	if err := ProcedureBound(ctx, dyn, namespace, dataSet); err != nil {
		return "", err
	}
	spec := map[string]any{"dataSetRef": map[string]any{"name": dataSet}, "trigger": "request"}
	if reason != "" {
		spec["reason"] = reason
	}
	b := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Backups.GroupVersion().String(), "kind": "Backup",
		"metadata": map[string]any{"namespace": namespace, "name": requestName(dataSet, "-r", now)},
		"spec":     spec,
	}}
	created, err := dyn.Resource(api.Backups).Namespace(namespace).Create(ctx, b, metav1.CreateOptions{FieldManager: FieldManager})
	if err != nil {
		return "", err
	}
	return created.GetName(), nil
}

// requestName is a run a person asks for: the data set's name, cut where name and suffix exceed a DNS subdomain's 253
// characters, the marker and the time in UTC to the second.
func requestName(dataSet, marker string, now time.Time) string {
	suffix := marker + strings.ToLower(now.UTC().Format("20060102t150405z"))
	if len(dataSet)+len(suffix) > 253 {
		dataSet = dataSet[:253-len(suffix)]
	}
	return dataSet + suffix
}

// ProcedureBound is nil for a data set the procedure API declares (its DataSet names a procedure), ErrNotProcedure for
// one it does not or does not serve, and the API's error otherwise.
func ProcedureBound(ctx context.Context, dyn dynamic.Interface, namespace, dataSet string) error {
	ds, err := dyn.Resource(api.DataSets).Namespace(namespace).Get(ctx, dataSet, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ErrNotProcedure
	}
	if err != nil {
		return err
	}
	if _, found, _ := unstructured.NestedMap(ds.Object, "spec", "procedureRef"); !found {
		return ErrNotProcedure
	}
	return nil
}

// NewestPoint is a procedure-bound DataSet's newest sealed recovery point, from the Backups the caller may read: the
// one a restore test of "the newest point" restores.
func NewestPoint(ctx context.Context, dyn dynamic.Interface, namespace, dataSet string) (string, error) {
	list, err := dyn.Resource(api.Backups).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	if point := api.NewestPoint(list.Items, namespace, dataSet); point != "" {
		return point, nil
	}
	return "", fmt.Errorf("%s/%s has %w", namespace, dataSet, ErrNoPoint)
}

// StopRun asks the platform to stop a running Backup or procedure Restore of a namespace, with the caller's identity: it
// adds spec.stop with the person's reason, and admission records who asked. It returns the run's kind.
func StopRun(ctx context.Context, dyn dynamic.Interface, namespace, name, reason string) (string, error) {
	stop := map[string]any{}
	if reason != "" {
		stop["reason"] = reason
	}
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"stop": stop}})
	if err != nil {
		return "", err
	}
	for _, run := range []struct {
		kind     string
		resource schema.GroupVersionResource
	}{{"Backup", api.Backups}, {"Restore", pointRestores}} {
		_, err := dyn.Resource(run.resource).Namespace(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: FieldManager})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		return run.kind, nil
	}
	return "", fmt.Errorf("%s/%s: %w", namespace, name, ErrNoRun)
}

// ReasonRequired reports whether a restore of mode needs the person's reason: one beside the live data set; a restore
// test may give one.
func ReasonRequired(mode string) bool {
	return mode == api.ModeBeside
}

// StartRun starts a backup ("backup") or a restore test ("restore-test") of a procedure-bound data set
// (<namespace>/<data set>) now, with the caller's identity: a requested Backup, or a drill of its newest sealed point,
// both with the person's reason. ErrNotProcedure: the data set is none.
func (e *Env) StartRun(ctx context.Context, target, kind, reason string) (Started, error) {
	namespace, dataSet, ok := strings.Cut(target, "/")
	if !ok {
		return Started{}, fmt.Errorf("%q is no <namespace>/<data set>", target)
	}
	switch kind {
	case api.KindBackup:
		name, err := RequestBackup(ctx, e.Dyn, namespace, dataSet, reason, e.Now())
		return Started{Kind: "Backup", Name: name}, err
	case "restore-test":
		if err := ProcedureBound(ctx, e.Dyn, namespace, dataSet); err != nil {
			return Started{}, err
		}
		req := PointRequest{Namespace: namespace, DataSet: dataSet, Name: requestName(dataSet, "-t", e.Now()), Mode: api.ModeDrill, Reason: reason}
		name, err := req.Create(ctx, e.Dyn)
		return Started{Kind: "Restore", Name: name}, err
	default:
		return Started{}, fmt.Errorf("%q is neither backup nor restore-test", kind)
	}
}

// Started is the object a started run is: a Backup or Restore of the procedure API.
type Started struct {
	Kind, Name string
}
