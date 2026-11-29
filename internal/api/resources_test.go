package api_test

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// A declaration's resources bound its container for a namespace's quota: limits of CPU and memory are both required,
// requests are optional and never above their limit, and only CPU and memory are known.
func TestDeclaredResourcesNeedBothLimitsAndRequestsWithinThem(t *testing.T) {
	good := api.Resources{
		Requests: map[string]string{"cpu": "100m", "memory": "256Mi"},
		Limits:   map[string]string{"cpu": "1", "memory": "768Mi"},
	}
	got, err := good.Requirements()
	if err != nil {
		t.Fatal(err)
	}
	want := core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("100m"), core.ResourceMemory: resource.MustParse("256Mi")},
		Limits:   core.ResourceList{core.ResourceCPU: resource.MustParse("1"), core.ResourceMemory: resource.MustParse("768Mi")},
	}
	for name, q := range want.Limits {
		if g := got.Limits[name]; g.Cmp(q) != 0 {
			t.Fatalf("limit %s: %s, want %s", name, g.String(), q.String())
		}
	}
	for name, q := range want.Requests {
		if g := got.Requests[name]; g.Cmp(q) != 0 {
			t.Fatalf("request %s: %s, want %s", name, g.String(), q.String())
		}
	}
	onlyLimits := api.Resources{Limits: map[string]string{"cpu": "500m", "memory": "512Mi"}}
	bounded, err := onlyLimits.Requirements()
	if err != nil {
		t.Fatalf("limits without requests refused: %v", err)
	}
	if r := bounded.Requests[core.ResourceMemory]; r.Cmp(resource.MustParse("512Mi")) != 0 {
		t.Fatalf("an omitted request is not its limit: %s", r.String())
	}
	for name, bad := range map[string]api.Resources{
		"no limits":            {Requests: map[string]string{"cpu": "1", "memory": "1Gi"}},
		"no CPU limit":         {Limits: map[string]string{"memory": "1Gi"}},
		"no memory limit":      {Limits: map[string]string{"cpu": "1"}},
		"request above limit":  {Requests: map[string]string{"memory": "2Gi"}, Limits: map[string]string{"cpu": "1", "memory": "1Gi"}},
		"no quantity":          {Limits: map[string]string{"cpu": "lots", "memory": "1Gi"}},
		"zero limit":           {Limits: map[string]string{"cpu": "0", "memory": "1Gi"}},
		"negative request":     {Requests: map[string]string{"cpu": "-1"}, Limits: map[string]string{"cpu": "1", "memory": "1Gi"}},
		"unknown resource":     {Limits: map[string]string{"cpu": "1", "memory": "1Gi", "nvidia.com/gpu": "1"}},
		"unknown request kind": {Requests: map[string]string{"ephemeral-storage": "1Gi"}, Limits: map[string]string{"cpu": "1", "memory": "1Gi"}},
	} {
		if _, err := bad.Requirements(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
