package api_test

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// A declaration's resources size its container: requests of CPU and memory and a memory limit are required, a CPU
// limit is optional (it throttles the container even on an idle node; a namespace whose ResourceQuota bounds
// limits.cpu needs one), every request is positive and never above its limit, and only CPU and memory are known.
func TestDeclaredResourcesRequestCPUAndMemoryAndLimitMemory(t *testing.T) {
	for name, c := range map[string]struct {
		declared api.Resources
		want     core.ResourceRequirements
	}{
		"both limits": {
			api.Resources{Requests: map[string]string{"cpu": "100m", "memory": "256Mi"}, Limits: map[string]string{"cpu": "1", "memory": "768Mi"}},
			core.ResourceRequirements{
				Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("100m"), core.ResourceMemory: resource.MustParse("256Mi")},
				Limits:   core.ResourceList{core.ResourceCPU: resource.MustParse("1"), core.ResourceMemory: resource.MustParse("768Mi")},
			},
		},
		"no CPU limit": {
			api.Resources{Requests: map[string]string{"cpu": "250m", "memory": "512Mi"}, Limits: map[string]string{"memory": "512Mi"}},
			core.ResourceRequirements{
				Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("250m"), core.ResourceMemory: resource.MustParse("512Mi")},
				Limits:   core.ResourceList{core.ResourceMemory: resource.MustParse("512Mi")},
			},
		},
	} {
		got, err := c.declared.Requirements()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, pair := range []struct{ got, want core.ResourceList }{{got.Requests, c.want.Requests}, {got.Limits, c.want.Limits}} {
			if len(pair.got) != len(pair.want) {
				t.Fatalf("%s: %v, want %v", name, got, c.want)
			}
			for resourceName, q := range pair.want {
				if g := pair.got[resourceName]; g.Cmp(q) != 0 {
					t.Fatalf("%s: %s %s, want %s", name, resourceName, g.String(), q.String())
				}
			}
		}
	}
	for name, bad := range map[string]api.Resources{
		"no requests":          {Limits: map[string]string{"cpu": "500m", "memory": "512Mi"}},
		"no CPU request":       {Requests: map[string]string{"memory": "256Mi"}, Limits: map[string]string{"cpu": "1", "memory": "1Gi"}},
		"no memory request":    {Requests: map[string]string{"cpu": "100m"}, Limits: map[string]string{"memory": "1Gi"}},
		"no memory limit":      {Requests: map[string]string{"cpu": "100m", "memory": "256Mi"}, Limits: map[string]string{"cpu": "1"}},
		"no limits":            {Requests: map[string]string{"cpu": "1", "memory": "1Gi"}},
		"request above limit":  {Requests: map[string]string{"cpu": "100m", "memory": "2Gi"}, Limits: map[string]string{"memory": "1Gi"}},
		"CPU request above":    {Requests: map[string]string{"cpu": "2", "memory": "256Mi"}, Limits: map[string]string{"cpu": "1", "memory": "1Gi"}},
		"no quantity":          {Requests: map[string]string{"cpu": "lots", "memory": "256Mi"}, Limits: map[string]string{"memory": "1Gi"}},
		"zero CPU request":     {Requests: map[string]string{"cpu": "0", "memory": "256Mi"}, Limits: map[string]string{"memory": "1Gi"}},
		"zero CPU limit":       {Requests: map[string]string{"cpu": "100m", "memory": "256Mi"}, Limits: map[string]string{"cpu": "0", "memory": "1Gi"}},
		"negative request":     {Requests: map[string]string{"cpu": "-1", "memory": "256Mi"}, Limits: map[string]string{"memory": "1Gi"}},
		"unknown resource":     {Requests: map[string]string{"cpu": "100m", "memory": "256Mi"}, Limits: map[string]string{"memory": "1Gi", "nvidia.com/gpu": "1"}},
		"unknown request kind": {Requests: map[string]string{"cpu": "100m", "memory": "256Mi", "ephemeral-storage": "1Gi"}, Limits: map[string]string{"memory": "1Gi"}},
	} {
		if _, err := bad.Requirements(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
