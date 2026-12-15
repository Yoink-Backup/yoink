package api

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Resources are the size an admin declares for one container: a procedure step's (an action of a BackupProcedure or
// ClusterBackupProcedure) or a recovery service's (a ClusterRecoveryService or RecoveryService). The container runs in
// the DataSet's namespace. A declaration requests CPU and memory, which the scheduler reserves, and limits memory; a CPU
// limit is optional, since it throttles the container even when its node has CPU to spare, and a namespace whose
// ResourceQuota bounds limits.cpu admits only a Pod whose every container declares one. No request is above its limit.
type Resources struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

var boundedResources = []core.ResourceName{core.ResourceCPU, core.ResourceMemory}

// Requirements validates the declaration and returns it as a container's resource requirements.
func (r Resources) Requirements() (core.ResourceRequirements, error) {
	requests, err := quantities("request", r.Requests)
	if err != nil {
		return core.ResourceRequirements{}, err
	}
	for _, name := range boundedResources {
		if _, ok := requests[name]; !ok {
			return core.ResourceRequirements{}, fmt.Errorf("declared resources need a %s request", name)
		}
	}
	limits, err := quantities("limit", r.Limits)
	if err != nil {
		return core.ResourceRequirements{}, err
	}
	if _, ok := limits[core.ResourceMemory]; !ok {
		return core.ResourceRequirements{}, fmt.Errorf("declared resources need a %s limit", core.ResourceMemory)
	}
	for name, limit := range limits {
		if q := requests[name]; q.Cmp(limit) > 0 {
			return core.ResourceRequirements{}, fmt.Errorf("the %s request %s exceeds its limit %s", name, q.String(), limit.String())
		}
	}
	return core.ResourceRequirements{Requests: requests, Limits: limits}, nil
}

func quantities(kind string, in map[string]string) (core.ResourceList, error) {
	out := core.ResourceList{}
	for _, key := range slices.Sorted(maps.Keys(in)) {
		name := core.ResourceName(key)
		if !slices.Contains(boundedResources, name) {
			return nil, fmt.Errorf("declared resources know only cpu and memory, not %q", key)
		}
		q, err := resource.ParseQuantity(in[key])
		if err != nil {
			return nil, fmt.Errorf("the %s %s %q is no quantity", name, kind, in[key])
		}
		if q.Sign() <= 0 {
			return nil, errors.New("declared resources must be positive")
		}
		out[name] = q
	}
	return out, nil
}
