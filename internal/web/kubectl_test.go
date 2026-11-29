package web

import "testing"

func TestACommandNamesTheClusterByItsContext(t *testing.T) {
	if got := (place{Cluster: "east", KubeContext: "east-admin"}).kubectl("shop"); got != "kubectl --context east-admin -n shop" {
		t.Errorf("by its context: %q", got)
	}
	if got := (place{Cluster: "east"}).kubectl("shop"); got != "kubectl --context east -n shop" {
		t.Errorf("by its name: %q", got)
	}
}
