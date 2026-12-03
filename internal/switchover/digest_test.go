package switchover

import (
	"strings"
	"testing"
)

// A step's digest covers what decides it: a removesTarget step's goneWhen action, with that action's runtime, as an
// action step's own action. Otherwise the code that proves a target gone could change under a run unseen, since no
// step names that action as its own.
func TestAGoneCheckIsPartOfItsStepsDigest(t *testing.T) {
	confirm := strings.Replace(retirePhases,
		"{name: remove-target, type: action, actionRef: touch, with: {what: discarded}, bind: {api: targetApi}}",
		"{name: remove-target, type: confirm, message: Delete the target., removesTarget: true, goneWhen: {actionRef: lookup}}", 1)
	b := engineBundle(t, enginePlan+confirm+goneAction)
	before := stepDigests(b)
	for name, change := range map[string]func(*Bundle){
		"the action": func(b *Bundle) {
			b.Actions["lookup"].Spec.Run.Exec = append(b.Actions["lookup"].Spec.Run.Exec, "--quietly")
		},
		"its runtime": func(b *Bundle) {
			rt := b.Runtimes[b.Actions["lookup"].Spec.RuntimeRef.Name]
			rt.Spec.Image.Digest = "sha256:" + strings.Repeat("9", 64)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := engineBundle(t, enginePlan+confirm+goneAction)
			change(b)
			after := stepDigests(b)
			if after["discard.remove-target"] == before["discard.remove-target"] {
				t.Fatalf("a change of %s leaves the step's digest %s", name, after["discard.remove-target"])
			}
			// the runtime is also the other step's action's (shell), the action is the gone check's alone
			if name == "the action" && after["retire.remove-source"] != before["retire.remove-source"] {
				t.Fatalf("a change of the gone check's %s changed another step's digest", name)
			}
		})
	}
}
