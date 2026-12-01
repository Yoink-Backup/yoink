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

// The quota rules cover each state a quota can be in: nearly full, exceeded, refusing backups and projected to be
// exceeded within the configured days; and the evaluation itself standing still.
func TestTheQuotaRulesAlertOnEachState(t *testing.T) {
	rules := toJSON(t, named(t, render(t, "metrics.prometheusRules=true", "metrics.quotaBreachDays=21"), "PrometheusRule", "yoink-quota"))
	for _, want := range []string{
		"YoinkQuotaNearlyFull", "0.8 * max by (level, quota, namespace, dataset) (yoink_quota_limit_bytes)",
		"YoinkQuotaExceeded", "YoinkQuotaRefusesBackups", "(yoink_quota_refusing) \\u003e 0",
		"YoinkQuotaProjectedBreach", "predict_linear(yoink_quota_used_bytes[2d], 21 * 86400)", "within 21 days", "(yoink_quota_projected_bytes)",
		"YoinkQuotasNotEvaluated", "yoink_quota_evaluated_timestamp_seconds",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("the quota rules lack %s: %s", want, rules)
		}
	}
}

// The values' storageQuotas become BackupQuotas, Warn unless they say Refuse, and the coordinator is told where the
// age reader serves the sizes they are judged on.
func TestTheChartRendersTheStorageQuotas(t *testing.T) {
	objects := render(t, "storageQuotas[0].name=cluster", "storageQuotas[0].scope=Cluster", "storageQuotas[0].storedBytes=2Ti",
		"storageQuotas[1].name=shop", "storageQuotas[1].scope=Namespace", "storageQuotas[1].namespaces[0]=shop", "storageQuotas[1].storedBytes=50Gi",
		"storageQuotas[1].enforcement=Refuse")
	cluster, shop := toJSON(t, dig(named(t, objects, "BackupQuota", "cluster"), "spec")), toJSON(t, dig(named(t, objects, "BackupQuota", "shop"), "spec"))
	if cluster != `{"enforcement":"Warn","scope":"Cluster","storedBytes":"2Ti"}` {
		t.Error(cluster)
	}
	if shop != `{"enforcement":"Refuse","namespaces":["shop"],"scope":"Namespace","storedBytes":"50Gi"}` {
		t.Error(shop)
	}
	if coordinator := toJSON(t, named(t, objects, "Deployment", "yoink-coordinator")); !strings.Contains(coordinator, "--reader=http://backup-reader.") {
		t.Errorf("the coordinator is not told the reader's address: %s", coordinator)
	}
}
