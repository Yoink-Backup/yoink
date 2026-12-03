package externalpoints

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"time"
)

// holdPoll is how often a hold looks for the copy's file until it names the copy.
const holdPoll = time.Second

// RunHold is a restore's hold after a step that restricts the copy: it names the copy once, as soon as the restore
// steps' files under work show it under the plan's name, so the coordinator reads it right away, and ends when the
// plan's seconds have passed since it started, whatever it read. After an earlier step failed nothing acts on the
// copy any more, and it ends at once without naming it.
func RunHold(ctx context.Context, plan HoldPlan, work string, w io.Writer, now func() time.Time, sleep func(time.Duration)) error {
	start := now()
	end := start.Add(time.Duration(plan.Seconds) * time.Second)
	if _, err := os.Stat(filepath.Join(work, failedFile)); err == nil {
		return nil
	}
	named := plan.Copy == nil
	for {
		if !named {
			m := *plan.Copy
			m.State, m.Inspect = nil, nil
			if c, err := readCopy(m, plan.CopyName, work); err == nil && c != nil {
				if err := WriteHold(w, HoldCopy{ID: c.ID, Name: c.Name}); err != nil {
					return err
				}
				named = true
			}
		}
		left := end.Sub(now())
		if left <= 0 || ctx.Err() != nil {
			return nil
		}
		if named {
			sleep(left)
			continue
		}
		sleep(min(holdPoll, left))
	}
}
