package statusview

import (
	"cmp"
	"context"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/archive"

	"k8s.io/client-go/dynamic"
)

// ReadStepLogs lists the StepLogs of a run (its UID) in a namespace through the archive API, oldest first, without
// their logs. The client is the person's own: a tool's log can quote the data, so the API server decides who sees it,
// which the platform's reader role grants together with the namespace's Pod logs.
func ReadStepLogs(ctx context.Context, client dynamic.Interface, namespace, runUID string) ([]archive.StepLog, error) {
	logs, err := listTyped[archive.StepLog](ctx, client.Resource(archive.StepLogs).Namespace(namespace), archive.LabelRun+"="+runUID)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(logs, func(a, b archive.StepLog) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})
	return logs, nil
}

// ReadStepLog reads one StepLog (archive.Name) with its log, which may be empty, through the archive API with the
// person's own client, as ReadStepLogs does.
func ReadStepLog(ctx context.Context, client dynamic.Interface, namespace, name string) (archive.StepLog, error) {
	return getTyped[archive.StepLog](ctx, client.Resource(archive.StepLogs).Namespace(namespace), name)
}
