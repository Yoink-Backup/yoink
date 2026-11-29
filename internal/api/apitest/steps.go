package apitest

import (
	"encoding/json"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// MergeRestoreSteps makes a fake dynamic client apply a Restore's status as the API server does for its CRD (the fake
// otherwise replaces lists): the fields an apply names replace the object's, and status.steps, a list map by name,
// merges by name, so that the controller's apply keeps the steps the person's program applied, and the other way round.
func MergeRestoreSteps(dyn *dynamicfake.FakeDynamicClient) {
	dyn.PrependReactor("patch", "restores", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.PatchAction)
		if p.GetPatchType() != types.ApplyPatchType || p.GetSubresource() != "status" {
			return false, nil, nil
		}
		current, err := dyn.Tracker().Get(p.GetResource(), p.GetNamespace(), p.GetName())
		if err != nil {
			return true, nil, err
		}
		u := current.(*unstructured.Unstructured).DeepCopy()
		var patch map[string]any
		if err := json.Unmarshal(p.GetPatch(), &patch); err != nil {
			return true, nil, err
		}
		status, _ := u.Object["status"].(map[string]any)
		if status == nil {
			status = map[string]any{}
		}
		applied, _ := patch["status"].(map[string]any)
		for k, v := range applied {
			if k != "steps" {
				status[k] = v
				continue
			}
			steps, _ := status["steps"].([]any)
			for _, s := range v.([]any) {
				name := s.(map[string]any)["name"]
				replaced := false
				for i := range steps {
					if steps[i].(map[string]any)["name"] == name {
						steps[i], replaced = s, true
					}
				}
				if !replaced {
					steps = append(steps, s)
				}
			}
			status["steps"] = steps
		}
		u.Object["status"] = status
		return true, u, dyn.Tracker().Update(p.GetResource(), u, p.GetNamespace())
	})
}
