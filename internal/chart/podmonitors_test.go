package chart

import (
	"slices"
	"testing"
)

// Series name the namespace of what they measure in their own label "namespace". Without honorLabels Prometheus gives
// each series the scraped Pod's namespace instead and renames the series' own to exported_namespace, so that alerts name
// the platform's namespace and merge objects of the same name in two namespaces. No series carries pod, job, instance or
// container, which honorLabels would let win too.
func TestEveryPodMonitorKeepsTheSeriesOwnLabels(t *testing.T) {
	var seen []string
	for _, o := range render(t, "metrics.podMonitors=true", "broker.enabled=true", "copier.enabled=true", "reader.enabled=true") {
		if o["kind"] != "PodMonitor" {
			continue
		}
		name, _ := dig(o, "metadata", "name").(string)
		seen = append(seen, name)
		for _, endpoint := range dig(o, "spec", "podMetricsEndpoints").([]any) {
			if dig(endpoint.(map[string]any), "honorLabels") != true {
				t.Errorf("PodMonitor %s does not set honorLabels", name)
			}
		}
	}
	slices.Sort(seen)
	if want := []string{"backup-broker", "backup-reader", "yoink-coordinator"}; !slices.Equal(seen, want) {
		t.Errorf("PodMonitors %v, want %v", seen, want)
	}
}
