package serve

import (
	"testing"

	"k8s.io/client-go/rest"
)

func TestTheInClusterClientIsNotHeldToClientGosDefaultRate(t *testing.T) {
	config := &rest.Config{}
	limitRequests(config)
	if config.QPS < 50 || config.Burst < 100 || config.UserAgent != "yoink" {
		t.Fatalf("client rate %v/%d, agent %q", config.QPS, config.Burst, config.UserAgent)
	}
}
