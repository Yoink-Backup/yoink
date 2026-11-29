package coordinator

import (
	"strings"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
)

// stepContainer is the container a test's "step" names in a Job of one step: that step's own container. Any other name
// stays as it is.
func stepContainer(job *batch.Job, container string) string {
	if container != "step" || job == nil {
		return container
	}
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if len(c.Args) > 0 && c.Args[0] == "procedure-step" {
			return c.Name
		}
	}
	return container
}

// stepPlan is the document of the one step a plan ConfigMap holds.
func stepPlan(cm *core.ConfigMap) string {
	var doc string
	for k, v := range cm.Data {
		if strings.HasSuffix(k, ".json") && !strings.Contains(k, ".file.") {
			doc = v
		}
	}
	return doc
}
