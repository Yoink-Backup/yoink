package archiveserver

import (
	"context"
	"errors"
	"fmt"

	"github.com/Yoink-Backup/yoink/internal/archive"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
)

// StepLogREST serves StepLogs from their Store: create, get, list and delete, one at a time or a namespace's collection. A
// kept log never changes, so there is no update, and the archive API has no watch. The API server's delegated
// authorization has decided each request before it arrives here.
type StepLogREST struct {
	Store archive.Store
}

func (r *StepLogREST) resource() schema.GroupResource {
	return archive.GroupVersion.WithResource(archive.StepLogResource).GroupResource()
}

// New is an empty archive.StepLog.
func (r *StepLogREST) New() runtime.Object { return &archive.StepLog{} }

// NewList is an empty list of StepLogs.
func (r *StepLogREST) NewList() runtime.Object { return &archive.StepLogList{} }

// Destroy releases nothing: the store holds no connection.
func (r *StepLogREST) Destroy() {}

// NamespaceScoped says StepLogs belong to a namespace.
func (r *StepLogREST) NamespaceScoped() bool { return true }

// GetSingularName names one archive.StepLog.
func (r *StepLogREST) GetSingularName() string { return "steplog" }

// Create keeps a new archive.StepLog in the request's namespace; a dry run checks it and keeps nothing.
func (r *StepLogREST) Create(ctx context.Context, obj runtime.Object, validate rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
	log, ok := obj.(*archive.StepLog)
	if !ok {
		return nil, apierrors.NewBadRequest("not a archive.StepLog")
	}
	ns, ok := genericapirequest.NamespaceFrom(ctx)
	if !ok || ns == "" {
		return nil, apierrors.NewBadRequest("a step log belongs to a namespace")
	}
	if log.Namespace != "" && log.Namespace != ns {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("the step log names namespace %s, the request %s", log.Namespace, ns))
	}
	log.Namespace = ns
	if problems := check(log); problems != "" {
		return nil, apierrors.NewBadRequest(problems)
	}
	if validate != nil {
		if err := validate(ctx, log); err != nil {
			return nil, err
		}
	}
	if options != nil && len(options.DryRun) > 0 {
		// a dry run keeps nothing, but answers as the create would
		if _, err := r.Store.Meta(ctx, ns, log.Name); err == nil {
			return nil, apierrors.NewAlreadyExists(r.resource(), log.Name)
		} else if !errors.Is(err, archive.ErrNotFound) {
			return nil, apierrors.NewInternalError(err)
		}
		return log, nil
	}
	if err := r.Store.Put(ctx, log); err != nil {
		if errors.Is(err, archive.ErrExists) {
			return nil, apierrors.NewAlreadyExists(r.resource(), log.Name)
		}
		return nil, apierrors.NewInternalError(err)
	}
	return log, nil
}

// check is what is wrong with a new archive.StepLog, "" when nothing is.
func check(log *archive.StepLog) string {
	uid, step, pod, err := archive.ParseName(log.Name)
	switch {
	case err != nil:
		return err.Error()
	case len(log.Log) > archive.MaxLog+1024:
		return fmt.Sprintf("a step log keeps at most %d bytes", archive.MaxLog)
	case log.Spec.Run.UID != uid || log.Spec.Step != step || log.Spec.Pod != pod:
		return "the step log's name and its spec name different runs, steps or Pods"
	case log.Spec.Run.Kind != "Backup" && log.Spec.Run.Kind != "Restore":
		return "a step log belongs to a Backup or a Restore"
	case log.Spec.Container == "":
		return "a step log names its container"
	}
	return ""
}

// Get reads one archive.StepLog with its log.
func (r *StepLogREST) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	ns, _ := genericapirequest.NamespaceFrom(ctx)
	log, err := r.Store.Get(ctx, ns, name)
	if errors.Is(err, archive.ErrNotFound) {
		return nil, apierrors.NewNotFound(r.resource(), name)
	}
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	return log, nil
}

// List reads the StepLogs of the request's namespace, or of every namespace, that the label selector matches, without
// their logs.
func (r *StepLogREST) List(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) {
	ns, _ := genericapirequest.NamespaceFrom(ctx)
	logs, err := r.Store.List(ctx, ns)
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	selector := labels.Everything()
	if options != nil && options.LabelSelector != nil {
		selector = options.LabelSelector
	}
	list := &archive.StepLogList{TypeMeta: metav1.TypeMeta{APIVersion: archive.GroupVersion.String(), Kind: "StepLogList"}}
	for _, log := range logs {
		if selector.Matches(labels.Set(log.Labels)) {
			list.Items = append(list.Items, log)
		}
	}
	return list, nil
}

// Delete removes one archive.StepLog; it goes at once. It reads only the StepLog's clear object, never its log, and a
// dry run removes nothing.
func (r *StepLogREST) Delete(ctx context.Context, name string, validate rest.ValidateObjectFunc, options *metav1.DeleteOptions) (runtime.Object, bool, error) {
	ns, _ := genericapirequest.NamespaceFrom(ctx)
	log, err := r.Store.Meta(ctx, ns, name)
	if errors.Is(err, archive.ErrNotFound) {
		return nil, false, apierrors.NewNotFound(r.resource(), name)
	}
	if err != nil {
		return nil, false, apierrors.NewInternalError(err)
	}
	if validate != nil {
		if err := validate(ctx, log); err != nil {
			return nil, false, err
		}
	}
	if options != nil && len(options.DryRun) > 0 {
		return log, true, nil
	}
	if err := r.Store.Delete(ctx, ns, name); err != nil {
		return nil, false, apierrors.NewInternalError(err)
	}
	return log, true, nil
}

// DeleteCollection removes the StepLogs of the request's namespace that the label selector matches, as the namespace
// controller does when the namespace goes.
func (r *StepLogREST) DeleteCollection(ctx context.Context, validate rest.ValidateObjectFunc, options *metav1.DeleteOptions, listOptions *metainternalversion.ListOptions) (runtime.Object, error) {
	listed, err := r.List(ctx, listOptions)
	if err != nil {
		return nil, err
	}
	list := listed.(*archive.StepLogList)
	for _, log := range list.Items {
		if _, _, err := r.Delete(genericapirequest.WithNamespace(ctx, log.Namespace), log.Name, validate, options); err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	return list, nil
}

// ConvertToTable is what kubectl get shows of StepLogs.
func (r *StepLogREST) ConvertToTable(_ context.Context, object runtime.Object, _ runtime.Object) (*metav1.Table, error) {
	table := &metav1.Table{ColumnDefinitions: []metav1.TableColumnDefinition{
		{Name: "Name", Type: "string", Format: "name"},
		{Name: "Run", Type: "string", Description: "the Backup or Restore"},
		{Name: "Step", Type: "string"},
		{Name: "Pod", Type: "string"},
		{Name: "Bytes", Type: "integer", Description: "kept of what the container wrote"},
		{Name: "Age", Type: "date"},
	}}
	var logs []archive.StepLog
	switch o := object.(type) {
	case *archive.StepLog:
		logs = []archive.StepLog{*o}
	case *archive.StepLogList:
		logs = o.Items
		table.ResourceVersion, table.Continue = o.ResourceVersion, o.Continue
	default:
		return nil, fmt.Errorf("no table of %T", object)
	}
	for i := range logs {
		l := &logs[i]
		table.Rows = append(table.Rows, metav1.TableRow{
			Cells:  []any{l.Name, l.Spec.Run.Kind + "/" + l.Spec.Run.Name, l.Spec.Step, l.Spec.Pod, l.Spec.Bytes, l.CreationTimestamp.Time},
			Object: runtime.RawExtension{Object: l},
		})
	}
	if m, err := meta.ListAccessor(object); err == nil {
		table.ResourceVersion = m.GetResourceVersion()
	}
	return table, nil
}
