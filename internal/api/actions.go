package api

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// extraPrefix starts the phase name of a procedure's named extra action.
const extraPrefix = "extra."

// extraName is the pattern of an extra action's name: a DNS label.
var extraName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// ExtraPhase is the phase name of a procedure's named extra action (spec.actions.extra.<name>): extra.<name>.
func ExtraPhase(name string) string { return extraPrefix + name }

// ExtraAction is the name of the extra action a phase name stands for, and whether it stands for one.
func ExtraAction(phase string) (string, bool) {
	name, ok := strings.CutPrefix(phase, extraPrefix)
	return name, ok && len(name) <= 63 && extraName.MatchString(name)
}

// TargetPhase reports whether a phase's steps work on a restored target and bind the target profile's bindings:
// restore, verify and every extra action.
func TargetPhase(phase string) bool {
	_, extra := ExtraAction(phase)
	return phase == "restore" || phase == "verify" || extra
}

// Actions are a procedure's spec.actions as each step decodes to T: each phase's steps by the phase's name, and each
// extra action's (spec.actions.extra.<name>) by ExtraPhase(name).
type Actions[T any] map[string][]T

// UnmarshalJSON decodes spec.actions, an extra action's steps under ExtraPhase(name).
func (a *Actions[T]) UnmarshalJSON(raw []byte) error {
	var phases map[string]json.RawMessage
	if err := json.Unmarshal(raw, &phases); err != nil {
		return fmt.Errorf("the procedure's actions: %w", err)
	}
	out := Actions[T]{}
	for phase, list := range phases {
		if phase != "extra" {
			var steps []T
			if err := json.Unmarshal(list, &steps); err != nil {
				return fmt.Errorf("the procedure's %s actions: %w", phase, err)
			}
			out[phase] = steps
			continue
		}
		var extra map[string][]T
		if err := json.Unmarshal(list, &extra); err != nil {
			return fmt.Errorf("the procedure's extra actions: %w", err)
		}
		for name, steps := range extra {
			if _, ok := ExtraAction(ExtraPhase(name)); !ok {
				return fmt.Errorf("the procedure's extra action %q has no DNS label for a name", name)
			}
			out[ExtraPhase(name)] = steps
		}
	}
	*a = out
	return nil
}
