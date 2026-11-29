package coordinator

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestGroupStepsJoinsTheSameSecurityContext(t *testing.T) {
	steps := []stepTraits{
		{Bind: "db", Account: StepServiceAccount},
		{Bind: "db", Account: StepServiceAccount},
		{Bind: "db", Account: StepServiceAccount},
	}
	if got, want := groupSteps(steps), []stepGroupRange{{0, 3}}; !slices.Equal(got, want) {
		t.Fatalf("groups = %v, want %v", got, want)
	}
}

func TestGroupStepsSplitsAtEachBoundary(t *testing.T) {
	for name, tc := range map[string]struct {
		steps []stepTraits
		want  []stepGroupRange
	}{
		"another binding": {
			steps: []stepTraits{{Bind: "db"}, {Bind: "db"}, {Bind: "admin"}, {Bind: "admin"}},
			want:  []stepGroupRange{{0, 2}, {2, 4}},
		},
		"another binding after a step without one": {
			steps: []stepTraits{{Bind: "db"}, {}, {Bind: "admin"}, {}},
			want:  []stepGroupRange{{0, 2}, {2, 4}},
		},
		"another account": {
			steps: []stepTraits{{Account: StepServiceAccount}, {Account: PrepareAccount}},
			want:  []stepGroupRange{{0, 1}, {1, 2}},
		},
		"another network class": {
			steps: []stepTraits{{Network: "target"}, {Network: "store"}},
			want:  []stepGroupRange{{0, 1}, {1, 2}},
		},
		"a step that runs alone": {
			steps: []stepTraits{{}, {Alone: true}, {}, {}},
			want:  []stepGroupRange{{0, 1}, {1, 2}, {2, 4}},
		},
		"a step consuming what its group produced": {
			steps: []stepTraits{{Produces: []string{"artifact:dump"}}, {}, {Consumes: []string{"artifact:dump"}}, {}},
			want:  []stepGroupRange{{0, 2}, {2, 4}},
		},
		"a step consuming what an earlier group produced": {
			steps: []stepTraits{{Bind: "y", Produces: []string{"output:lsn"}}, {Bind: "x"}, {Bind: "x", Consumes: []string{"output:lsn"}}},
			want:  []stepGroupRange{{0, 1}, {1, 3}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := groupSteps(tc.steps); !slices.Equal(got, tc.want) {
				t.Fatalf("groups = %v, want %v", got, tc.want)
			}
		})
	}
}

// A step without a binding receives no credential, so it joins the steps around it whatever they bind: it runs as
// the same account under the same network policies, and only the steps that bind mount the binding.
func TestGroupStepsJoinsStepsWithoutABinding(t *testing.T) {
	steps := []stepTraits{{}, {Bind: "db"}, {}, {}, {Bind: "db"}, {}}
	if got, want := groupSteps(steps), []stepGroupRange{{0, 6}}; !slices.Equal(got, want) {
		t.Fatalf("groups = %v, want %v", got, want)
	}
}

func TestGroupStepsOfNoStepsIsNone(t *testing.T) {
	if got := groupSteps(nil); len(got) != 0 {
		t.Fatalf("groups = %v", got)
	}
}

func TestGroupOfFindsTheStepsGroup(t *testing.T) {
	groups := []stepGroupRange{{0, 2}, {2, 5}}
	for i, want := range []stepGroupRange{{0, 2}, {0, 2}, {2, 5}, {2, 5}, {2, 5}} {
		if got := groupOf(groups, i); got != want {
			t.Fatalf("groupOf(%d) = %v, want %v", i, got, want)
		}
	}
}

func TestCaptureTraitsSeeWhatAStepConsumesAndProduces(t *testing.T) {
	raw := []byte(`[
		{"bind": "db", "exec": ["dump"], "stdout": {"artifact": "dump"}, "outputs": {"lsn": {"type": "string", "file": "/work/lsn"}}},
		{"bind": "db", "exec": ["check", "--lsn=$(point.outputs.lsn)"]},
		{"bind": "db", "exec": ["count"], "stdin": {"artifact": "dump"}},
		{"bind": "db", "exec": ["env"], "env": {"LSN": "at $(point.outputs.lsn)"}}
	]`)
	var actions []json.RawMessage
	if err := json.Unmarshal(raw, &actions); err != nil {
		t.Fatal(err)
	}
	traits, err := actionTraits("capture", actions, StepServiceAccount)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(traits[0].Produces, []string{"artifact:dump", "output:lsn"}) || len(traits[0].Consumes) != 0 {
		t.Fatalf("first step = %+v", traits[0])
	}
	if !slices.Equal(traits[1].Consumes, []string{"output:lsn"}) || !slices.Equal(traits[2].Consumes, []string{"artifact:dump"}) ||
		!slices.Equal(traits[3].Consumes, []string{"output:lsn"}) {
		t.Fatalf("traits = %+v", traits)
	}
	if got := groupSteps(traits); !slices.Equal(got, []stepGroupRange{{0, 1}, {1, 4}}) {
		t.Fatalf("groups = %v", got)
	}
}

func TestRestoreTraitsNeverConsumeTheirGroup(t *testing.T) {
	// a restore step's stdin is the point's file, whose evidence the point holds: no step of its run produces it
	var actions []json.RawMessage
	if err := json.Unmarshal([]byte(`[{"bind": "t", "exec": ["load"], "stdin": {"artifact": "dump"}}, {"bind": "t", "exec": ["analyze"]}, {"materialize": {"objectSet": "files"}}, {"bind": "t", "exec": ["x"]}]`), &actions); err != nil {
		t.Fatal(err)
	}
	traits, err := actionTraits("restore", actions, StepServiceAccount)
	if err != nil {
		t.Fatal(err)
	}
	if got := groupSteps(traits); !slices.Equal(got, []stepGroupRange{{0, 2}, {2, 3}, {3, 4}}) {
		t.Fatalf("groups = %v", got)
	}
}
