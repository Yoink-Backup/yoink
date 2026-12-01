package chart

import (
	"strings"
	"testing"
)

// Sizes nobody measures are an alert of their own: a quota judged on a listing of hours ago, or on none, looks fine.
func TestTheStorageRulesAlertOnSizesNobodyMeasures(t *testing.T) {
	rules := toJSON(t, named(t, render(t, "metrics.prometheusRules=true"), "PrometheusRule", "yoink-storage"))
	for _, want := range []string{
		"YoinkSizesStale", "max by (location, repository) (yoink_stored_bytes_measured_timestamp_seconds)",
		"YoinkSizesUnknown", "absent(yoink_stored_bytes_measured_timestamp_seconds)",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("the storage rules lack %s: %s", want, rules)
		}
	}
}
