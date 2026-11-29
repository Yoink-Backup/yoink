package worker_test

import (
	"time"
)

// clock is a settable time for the platform, its object storage and the job: a later run is a later clock.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }
