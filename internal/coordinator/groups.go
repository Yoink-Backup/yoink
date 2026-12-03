package coordinator

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// stepTraits are what decides whether a procedure step may share its Pod with the step before it: the Pod's security
// context (the binding whose credentials it mounts, the account it runs as and the network its namespace's policies give
// that account), whether it runs alone (a platform step, such as a materialize), and what it consumes and produces that
// a later step's frozen document pins (an artifact's evidence, a capture output's value).
type stepTraits struct {
	Bind, Account, Network string
	Alone                  bool
	Consumes, Produces     []string
}

// stepGroupRange is a group of consecutive steps, by index: [Start, End).
type stepGroupRange struct{ Start, End int }

// groupSteps groups consecutive steps that run in one Pod, each as an init container in order. A step starts a new
// group when its security context differs from the group's, when it or the step before it runs alone, or when it
// consumes what a step of the group produces: its document is frozen before the group starts, so it cannot pin a result
// that does not exist yet. A step without a binding fits any group's binding: it runs as the same account under the
// same network policies, and only the steps that bind mount the binding's credentials; two bindings never share a Pod.
func groupSteps(steps []stepTraits) []stepGroupRange {
	var groups []stepGroupRange
	produced := map[string]bool{}
	bind := ""
	for i, s := range steps {
		if i > 0 {
			prev := steps[i-1]
			join := !s.Alone && !prev.Alone && (s.Bind == "" || bind == "" || s.Bind == bind) && s.Account == prev.Account && s.Network == prev.Network &&
				!slices.ContainsFunc(s.Consumes, func(c string) bool { return produced[c] })
			if join {
				groups[len(groups)-1].End = i + 1
				bind = cmp.Or(bind, s.Bind)
				for _, p := range s.Produces {
					produced[p] = true
				}
				continue
			}
		}
		groups = append(groups, stepGroupRange{i, i + 1})
		bind = s.Bind
		clear(produced)
		for _, p := range s.Produces {
			produced[p] = true
		}
	}
	return groups
}

// groupOf is the group that holds step i.
func groupOf(groups []stepGroupRange, i int) stepGroupRange {
	for _, g := range groups {
		if g.Start <= i && i < g.End {
			return g
		}
	}
	return stepGroupRange{i, i + 1}
}

// networkClass is what the network policies of a step's namespace give a step of the phase: a capture reaches its
// source, a prepare the live store, a restore or verify only its isolated target, and an into the store it writes into.
func networkClass(phase string) string {
	if api.TargetPhase(phase) {
		return "target"
	}
	switch phase {
	case "prepare", "into", "recover":
		return "store"
	}
	return "source"
}

var outputReference = regexp.MustCompile(`\$\(point\.outputs\.([A-Za-z][A-Za-z0-9_-]*)\)`)

// actionTraits are the traits of a phase's actions as the procedure declares them, each run as account. Only a capture
// step consumes what a step of its own run produces: its stdin is an earlier step's stdout artifact, or its command
// names an earlier step's output. Every other phase's stdin is a file of the point, whose evidence the point holds.
func actionTraits(phase string, actions []json.RawMessage, account string) ([]stepTraits, error) {
	out := make([]stepTraits, 0, len(actions))
	for i, raw := range actions {
		var a struct {
			Bind        string            `json:"bind"`
			Exec        []string          `json:"exec"`
			Env         map[string]string `json:"env"`
			Materialize json.RawMessage   `json:"materialize"`
			Stdin       *struct {
				Artifact string `json:"artifact"`
			} `json:"stdin"`
			Stdout *struct {
				Artifact string `json:"artifact"`
			} `json:"stdout"`
			Outputs map[string]json.RawMessage `json:"outputs"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("%s action %d: %w", phase, i+1, err)
		}
		// a recover step runs alone, so the coordinator checks the stopped workloads again before each one writes
		t := stepTraits{Bind: a.Bind, Account: account, Network: networkClass(phase), Alone: (len(a.Materialize) > 0 && string(a.Materialize) != "null") || phase == "recover"}
		if phase == "capture" {
			if a.Stdout != nil && a.Stdout.Artifact != "" {
				t.Produces = append(t.Produces, "artifact:"+a.Stdout.Artifact)
			}
			for _, name := range slices.Sorted(maps.Keys(a.Outputs)) {
				t.Produces = append(t.Produces, "output:"+name)
			}
			if a.Stdin != nil && a.Stdin.Artifact != "" {
				t.Consumes = append(t.Consumes, "artifact:"+a.Stdin.Artifact)
			}
			values := slices.Clone(a.Exec)
			for _, k := range slices.Sorted(maps.Keys(a.Env)) {
				values = append(values, a.Env[k])
			}
			for _, v := range values {
				for _, m := range outputReference.FindAllStringSubmatch(v, -1) {
					if c := "output:" + m[1]; !slices.Contains(t.Consumes, c) {
						t.Consumes = append(t.Consumes, c)
					}
				}
			}
		}
		out = append(out, t)
	}
	return out, nil
}
