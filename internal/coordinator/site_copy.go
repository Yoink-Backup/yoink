package coordinator

import (
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/failure"
)

// DefaultCopyWait is how long a restore test waits for a copy where nothing says otherwise: the copier's default budget
// for one copy (the chart's copier.copyBudgetSeconds).
const DefaultCopyWait = 150 * time.Minute

// declarations reads what the Restore's point declares in clear: from the copy at the site its schedule names, else from
// the capture site's.
func (r *Runner) declarations(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec) (PointDeclarations, error) {
	if site := spec.Schedule.Site; site != "" {
		return r.Catalogs.CopyCatalog(ctx, site, restore.GetNamespace(), spec.DataSetRef.Name, spec.RecoveryPointRef.ID)
	}
	return r.Catalogs.PointCatalog(ctx, restore.GetNamespace(), spec.DataSetRef.Name, spec.RecoveryPointRef.ID)
}

// copyUnread ends the pass of a restore test whose point could not be read at the site it names. Until CopyWait after
// its request it waits for a copy that is not there, which the copier may still bring, and for a site or a broker that
// does not answer; after that it fails, and at once when the broker refuses, as without a key of the site. It reads no
// other copy instead. Once the copy was read, a broker that does not answer is retried as in every other Restore.
func (r *Runner) copyUnread(ctx context.Context, restore *unstructured.Unstructured, status restoreStatus, site string, err error) error {
	var missing MissingPoint
	unread := failure.Classed(failure.CopyUnavailable, fmt.Errorf("the point's copy at site %s could not be read: %w", site, err))
	if status.Backup != "" || (!errors.As(err, &missing) && !transient(err)) {
		return r.restoreError(ctx, restore, status, unread)
	}
	due := restore.GetCreationTimestamp().Add(r.CopyWait)
	if !r.Now().Before(due) {
		return r.finishRestore(ctx, restore, status, unread)
	}
	if !errors.As(err, &missing) {
		return unread
	}
	status.outcome(metav1.ConditionUnknown, "Running", fmt.Sprintf("waiting until %s for the point's copy at site %s", stamp(due), site), restore.GetGeneration(), r.Now())
	return r.writeRestore(ctx, restore, status)
}
