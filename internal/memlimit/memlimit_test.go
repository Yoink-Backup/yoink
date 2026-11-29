package memlimit

import (
	"errors"
	"runtime/debug"
	"testing"

	"github.com/KimMachineGun/automemlimit/memlimit"
)

// The soft limit is nine tenths of the container's limit; no limit, or a system without cgroups, leaves none, and a
// provider that fails is an error.
func TestTheSoftLimitFollowsTheContainersLimit(t *testing.T) {
	before := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(before)
	got, err := apply(func() (uint64, error) { return 256 << 20, nil })
	if err != nil || got != int64(256<<20)*9/10 || debug.SetMemoryLimit(-1) != got {
		t.Fatalf("limit %d, runtime's %d, error %v", got, debug.SetMemoryLimit(-1), err)
	}
	for name, provider := range map[string]memlimit.Provider{
		"no limit":   func() (uint64, error) { return 0, memlimit.ErrNoLimit },
		"no cgroups": func() (uint64, error) { return 0, memlimit.ErrCgroupsNotSupported },
	} {
		if got, err := apply(provider); err != nil || got != 0 {
			t.Errorf("%s: limit %d, error %v", name, got, err)
		}
	}
	if _, err := apply(func() (uint64, error) { return 0, errors.New("permission denied") }); err == nil {
		t.Error("a failed read passed")
	}
}

// A GOMEMLIMIT of the environment wins over the container's limit.
func TestGOMEMLIMITWins(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "200MiB")
	if got, err := apply(func() (uint64, error) { return 256 << 20, nil }); err != nil || got == int64(256<<20)*9/10 {
		t.Fatalf("limit %d, error %v", got, err)
	}
}
