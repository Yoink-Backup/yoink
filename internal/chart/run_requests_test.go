package chart

import (
	"testing"

	celgo "github.com/google/cel-go/cel"
)

// TestOnlyTheCoordinatorStartsScheduledAndChangeTestBackups: the policy yoink-run-requests admits a tier's slot (trigger
// schedule) and a change test (trigger change-test, spec.changeTest) from the coordinator alone and with no requester,
// and a person's request only with their own name; the rules run as the API server runs them.
func TestOnlyTheCoordinatorStartsScheduledAndChangeTestBackups(t *testing.T) {
	p := named(t, render(t), "ValidatingAdmissionPolicy", "yoink-run-requests")
	env, err := celgo.NewEnv(celgo.Variable("object", celgo.DynType), celgo.Variable("request", celgo.DynType))
	if err != nil {
		t.Fatal(err)
	}
	validations, _ := dig(p, "spec", "validations").([]any)
	var programs []celgo.Program
	for _, v := range validations {
		expression, _ := dig(v, "expression").(string)
		ast, issues := env.Compile(expression)
		if issues.Err() != nil {
			t.Fatalf("%s: %v", expression, issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		programs = append(programs, program)
	}
	const coordinator = "system:serviceaccount:yoink:yoink-coordinator"
	change := map[string]any{"digest": "sha256:aa", "stepImage": "registry.example/yoink@sha256:bb"}
	for name, c := range map[string]struct {
		user    string
		spec    map[string]any
		allowed bool
	}{
		"the coordinator's change test":        {coordinator, map[string]any{"trigger": "change-test", "changeTest": change}, true},
		"a person's change test":               {"alice", map[string]any{"trigger": "change-test", "changeTest": change}, false},
		"a person's request naming a change":   {"alice", map[string]any{"trigger": "request", "requestedBy": "alice", "changeTest": change}, false},
		"a change test naming a requester":     {coordinator, map[string]any{"trigger": "change-test", "changeTest": change, "requestedBy": coordinator}, false},
		"the coordinator's scheduled Backup":   {coordinator, map[string]any{"trigger": "schedule"}, true},
		"a person's scheduled Backup":          {"alice", map[string]any{"trigger": "schedule"}, false},
		"a person's request":                   {"alice", map[string]any{"trigger": "request", "requestedBy": "alice"}, true},
		"a person's request in another's name": {"alice", map[string]any{"trigger": "request", "requestedBy": "bob"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			vars := map[string]any{
				"object":  map[string]any{"spec": c.spec},
				"request": map[string]any{"userInfo": map[string]any{"username": c.user}},
			}
			allowed := true
			for i, program := range programs {
				out, _, err := program.Eval(vars)
				if err != nil {
					t.Fatalf("validation %d: %v", i, err)
				}
				if out.Value() != true {
					allowed = false
				}
			}
			if allowed != c.allowed {
				t.Fatalf("allowed %v, want %v", allowed, c.allowed)
			}
		})
	}
}
