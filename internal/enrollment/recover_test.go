package enrollment

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A procedure recovers its subject only with a description of what it overwrites and its recover steps; the
// description names the point's time.
func TestRecoverNeedsADescriptionAndItsSteps(t *testing.T) {
	proc := func(recover map[string]any, steps []any) *unstructured.Unstructured {
		spec := map[string]any{"actions": map[string]any{}}
		if recover != nil {
			spec["recover"] = recover
		}
		if steps != nil {
			spec["actions"].(map[string]any)["recover"] = steps
		}
		return &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	}
	step := []any{map[string]any{"exec": []any{"restore"}}}
	described := map[string]any{"description": "rolls back to $(point.time)", "stopped": []any{map[string]any{"kind": "Deployment", "name": "writer"}}}
	for _, tc := range []struct {
		name    string
		proc    *unstructured.Unstructured
		recover bool
		err     string
	}{
		{"none", proc(nil, nil), false, ""},
		{"declared", proc(described, step), true, ""},
		{"steps without the declaration", proc(nil, step), false, "without the recover"},
		{"the declaration without steps", proc(described, nil), false, "declares no steps"},
		{"without a description", proc(map[string]any{}, step), false, "says nothing"},
		{"a stopped DaemonSet", proc(map[string]any{"description": "d", "stopped": []any{map[string]any{"kind": "DaemonSet", "name": "x"}}}, step), false, "no Deployment or StatefulSet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Recover(tc.proc)
			if (got != nil) != tc.recover || (tc.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
	r, _ := Recover(proc(described, step))
	if got := r.Overwrites("20261127t120000z"); got != "rolls back to 2026-11-27T12:00:00Z" {
		t.Fatalf("the point's time: %q", got)
	}
}
