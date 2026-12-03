package serve

import (
	"context"
	"io"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

// externalHold holds a restore after a step that restricts the copy: it names the copy for the coordinator's own
// reading and ends after the plan's seconds, so the steps after it start only then.
func externalHold(ctx context.Context, args []string, stdout io.Writer) error {
	var plan externalpoints.HoldPlan
	if err := listPlan(args, "external-hold", &plan); err != nil {
		return err
	}
	sleep := func(d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
	return externalpoints.RunHold(ctx, plan, "/work", stdout, time.Now, sleep)
}
