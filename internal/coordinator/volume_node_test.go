package coordinator

import (
	"testing"

	core "k8s.io/api/core/v1"
)

// The preference for the run volume's node adds to what a Job's Pod requires already (a zone, for one), never replaces
// it: a preference must not loosen a requirement.
func TestThePreferredNodeKeepsWhatThePodRequires(t *testing.T) {
	zone := &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{{MatchExpressions: []core.NodeSelectorRequirement{
		{Key: "topology.kubernetes.io/zone", Operator: core.NodeSelectorOpIn, Values: []string{"zone-a"}},
	}}}}
	spec := core.PodSpec{Affinity: &core.Affinity{NodeAffinity: &core.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: zone}}}
	preferNode(&spec, "node-a")
	if spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != zone {
		t.Fatal("the zone requirement was replaced")
	}
	if got := preferredNode(spec.Affinity); got != "node-a" {
		t.Fatalf("preferred node %q", got)
	}
	var none core.PodSpec
	preferNode(&none, "")
	if none.Affinity != nil {
		t.Fatal("no node, no affinity")
	}
}
