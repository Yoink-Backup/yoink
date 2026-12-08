// Package memlimit sets the Go runtime's soft memory limit to nine tenths of the container's memory limit
// (github.com/KimMachineGun/automemlimit, which reads cgroup v2 and v1 and leaves a set GOMEMLIMIT alone), so the garbage
// collector works harder before the container's limit kills the program instead of letting the heap grow to twice what
// it holds. Outside a container, such as on an operator's workstation, nothing changes.
package memlimit

import (
	"errors"
	"math"

	"github.com/KimMachineGun/automemlimit/memlimit"
)

// Ratio is the share of the container's limit the heap may use; the rest is what the runtime does not count.
const Ratio = 0.9

// Apply sets the soft limit from the container's limit and returns it, 0 when there is none to follow (no cgroup
// limit, a system without cgroups, or GOMEMLIMIT set).
func Apply() (int64, error) {
	return apply(memlimit.FromCgroup)
}

func apply(provider memlimit.Provider) (int64, error) {
	limit, err := memlimit.Set(memlimit.WithRatio(Ratio), memlimit.WithProvider(func() (uint64, error) {
		limit, err := provider()
		if errors.Is(err, memlimit.ErrCgroupsNotSupported) {
			return 0, memlimit.ErrNoLimit
		}
		return limit, err
	}))
	if err != nil || limit == math.MaxInt64 {
		return 0, err
	}
	return limit, nil
}
