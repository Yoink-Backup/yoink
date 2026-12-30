package chart

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/coordinator"
)

// With recoveryBundle, the coordinator keeps the bundle from the configuration the chart renders, which names the
// chart's own image as one the bundle keeps, and the platform's alerts cover it.
func TestTheChartGivesTheCoordinatorTheRecoveryBundle(t *testing.T) {
	objects := render(t, "recoveryBundle.enabled=true", "metrics.prometheusRules=true",
		"recoveryBundle.toolImage=registry.example/crane@sha256:"+strings.Repeat("d", 64),
		"recoveryBundle.stores={region-a/bundles-a,region-b/bundles-b}",
		"recoveryBundle.endpoints={region-a=https://s3.region-a.example.com,region-b=https://s3.region-b.example.com}",
		"recoveryBundle.credentialsSecret=bundle-key")
	deployment := named(t, objects, "Deployment", "yoink-coordinator")
	args := dig(deployment, "spec", "template", "spec", "containers", 0, "args").([]any)
	if !slices.Contains(args, any("--bundle-config=/etc/yoink/bundle/config.json")) {
		t.Fatalf("coordinator args %v", args)
	}
	raw := dig(named(t, objects, "ConfigMap", "yoink-recovery-bundle-config"), "data", "config.json").(string)
	var c coordinator.BundleConfig
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("the rendered configuration is refused: %v\n%s", err, raw)
	}
	image := dig(deployment, "spec", "template", "spec", "containers", 0, "image").(string)
	if len(c.Images) == 0 || c.Images[0] != image || c.Every.Duration.Hours() != 24 {
		t.Fatalf("configuration %s", raw)
	}
	rules := named(t, objects, "PrometheusRule", "yoink-recovery-bundle")
	if !strings.Contains(toJSON(t, rules), "YoinkRecoveryBundlePointImagesMissing") {
		t.Fatal("no alert for points whose images the bundle lacks")
	}
}

// The bundle's stores may lie on any driver: the chart hands the coordinator each region's driver, account key and lock
// days.
func TestTheChartGivesTheRecoveryBundleStoresOfEveryDriver(t *testing.T) {
	objects := render(t, "recoveryBundle.enabled=true",
		"recoveryBundle.toolImage=registry.example/crane@sha256:"+strings.Repeat("d", 64),
		"recoveryBundle.stores={region-a/bundles-a,region-b/bundles-b,region-c/bundles-c}",
		"recoveryBundle.endpoints={region-a=https://s3.region-a.example.com,region-b=https://account-b.blob.example.com,region-c=https://storage.example.com}",
		"recoveryBundle.drivers={region-b=azureBlob,region-c=gcs}", "recoveryBundle.accountKeys={region-b}", "recoveryBundle.lockDays={region-c=730}",
		"recoveryBundle.credentialsSecret=bundle-key")
	raw := dig(named(t, objects, "ConfigMap", "yoink-recovery-bundle-config"), "data", "config.json").(string)
	var c coordinator.BundleConfig
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("the rendered configuration is refused: %v\n%s", err, raw)
	}
	if !slices.Equal(c.Drivers, []string{"region-b=azureBlob", "region-c=gcs"}) || !slices.Equal(c.AccountKeys, []string{"region-b"}) ||
		!slices.Equal(c.LockDays, []string{"region-c=730"}) {
		t.Fatalf("configuration %s", raw)
	}
}

func TestTheReplacementChecksAlertOnAFailure(t *testing.T) {
	rules := named(t, render(t, "metrics.prometheusRules=true"), "PrometheusRule", "yoink-replacements")
	if !strings.Contains(toJSON(t, rules), "YoinkReplacementCheckFailed") {
		t.Fatal("no alert for a failed replacement check")
	}
}

func TestTheEnrollmentCoverageAlertsOnAnUnprotectedSubject(t *testing.T) {
	rules := toJSON(t, named(t, render(t, "metrics.prometheusRules=true"), "PrometheusRule", "yoink-enrollment"))
	for _, want := range []string{"YoinkSubjectUnprotected", `yoink_enrollment_subject{state!~\"Registered|Disabled|ObservedOnly\"}`, "YoinkEnrollmentCoverageStale"} {
		if !strings.Contains(rules, want) {
			t.Errorf("the enrollment's rules lack %s: %s", want, rules)
		}
	}
}

// A first slot that passed while it waited for a subject that has never been Ready alerts: such a data set has no
// point, so no alert on the age of its newest point can see it.
func TestAFirstSlotWhoseSubjectNeverTurnedReadyAlerts(t *testing.T) {
	rules := toJSON(t, named(t, render(t, "metrics.prometheusRules=true"), "PrometheusRule", "yoink-backups"))
	for _, want := range []string{"YoinkBackupSubjectNotReady", `max by (namespace, data_set) (yoink_backup_subject_not_ready{state=\"Ended\"}) == 1`} {
		if !strings.Contains(rules, want) {
			t.Errorf("the backups' rules lack %s: %s", want, rules)
		}
	}
}

func TestWithoutTheBundleTheCoordinatorKeepsNone(t *testing.T) {
	for _, o := range render(t) {
		if dig(o, "metadata", "name") == "yoink-recovery-bundle-config" || o["kind"] == "PrometheusRule" {
			t.Fatalf("rendered %v without the bundle", dig(o, "metadata", "name"))
		}
	}
}

func toJSON(t *testing.T, o any) string {
	t.Helper()
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The external points' rules alert on a listing that fails, by its policy, on a schedule its maker switched off and on
// points removed before they expire.
func TestTheExternalPointsAlertOnAFailedListingADisabledScheduleAndEarlyRemovals(t *testing.T) {
	rules := toJSON(t, named(t, render(t, "metrics.prometheusRules=true"), "PrometheusRule", "yoink-external-points"))
	for _, want := range []string{"YoinkExternalListFailed", "max by (source) (yoink_external_list_up) == 0", "YoinkExternalScheduleDisabled", "YoinkExternalTierUnknown", "max by (namespace, data_set) (yoink_external_tier_unknown) == 1",
		"yoink_external_schedule_disabled) == 1", "YoinkExternalPointsRemovedEarly", "increase(yoink_external_points_removed_early_total[1h])"} {
		if !strings.Contains(rules, want) {
			t.Errorf("the external points' rules lack %s: %s", want, rules)
		}
	}
}

// The restore tests' rules alert on a newest restore test that did not pass, on one that is older than the cadence of
// the data set's tier rule with its margin, and on a data set whose rule has produced no finished restore test, so
// restore tests that stop arriving never read as healthy.
func TestTheRestoreTestsAlertWhenOneFailsOrStopsArriving(t *testing.T) {
	rules := toJSON(t, named(t, render(t, "metrics.prometheusRules=true"), "PrometheusRule", "yoink-restore-tests"))
	for _, want := range []string{
		"YoinkRestoreTestFailed", `min by (dataset, tier, select, location) (yoink_restore_passed{type=\"drill\"}) == 0`,
		"YoinkRestoreTestMissing", `time() - max by (dataset, select, location) (yoink_restore_timestamp_seconds{type=\"drill\"})`,
		"on (dataset, select, location) group_left (tier)", "yoink_restore_test_interval_seconds + clamp_min(0.25 * yoink_restore_test_interval_seconds, 3600)",
		"YoinkRestoreTestNeverFinished", `unless on (dataset, select, location) max by (dataset, select, location) (yoink_restore_timestamp_seconds{type=\"drill\"})`,
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("the restore tests' rules lack %s: %s", want, rules)
		}
	}
}

// A copy a restore of an external point made that is reachable publicly alerts at once, and critically once it has
// been so for the grace period the values set.
func TestAPublicCopyAlertsAndCriticallyAfterTheGracePeriod(t *testing.T) {
	rules := toJSON(t, named(t, render(t, "metrics.prometheusRules=true"), "PrometheusRule", "yoink-external-points"))
	for _, want := range []string{"YoinkExternalCopyPublic", "max by (dataset) (yoink_external_copies_public) \\u003e 0", "YoinkExternalCopyPublicTooLong",
		"max by (dataset) (yoink_external_copy_public_seconds) \\u003e 600", `"severity":"critical"`, "more than 10 minutes", "externalPoints.copies", "yoink-backup.org/external-copies-gone"} {
		if !strings.Contains(rules, want) {
			t.Errorf("the external points' rules lack %s: %s", want, rules)
		}
	}
	rules = toJSON(t, named(t, render(t, "metrics.prometheusRules=true", "metrics.externalCopyPublicGraceMinutes=3"), "PrometheusRule", "yoink-external-points"))
	if !strings.Contains(rules, "yoink_external_copy_public_seconds) \\u003e 180") || !strings.Contains(rules, "more than 3 minutes") {
		t.Errorf("the grace period does not follow the values: %s", rules)
	}
}

// A copy exposed beyond its allowed addresses alerts critically once the copy watch has seen it so for a minute: the
// alert ages the stretch's start itself, so it fires between the coordinator's passes, before the release a minute in.
func TestAnExposedCopyAlertsOnItsStretchsStart(t *testing.T) {
	rules := toJSON(t, named(t, render(t, "metrics.prometheusRules=true"), "PrometheusRule", "yoink-external-points"))
	for _, want := range []string{"YoinkExternalCopyExposed", "time() - max by (dataset) (yoink_external_copy_exposed_since_timestamp_seconds) \\u003e 60", `"severity":"critical"`} {
		if !strings.Contains(rules, want) {
			t.Errorf("the external points' rules lack %s: %s", want, rules)
		}
	}
}

// coordinator.transferCPU gives the coordinator the transfer workers' CPU limit, which it leaves at its default without
// one.
func TestTheChartGivesTheCoordinatorTheTransferCPU(t *testing.T) {
	argsOf := func(objects []object) []any {
		return dig(named(t, objects, "Deployment", "yoink-coordinator"), "spec", "template", "spec", "containers", 0, "args").([]any)
	}
	if args := argsOf(render(t)); slices.ContainsFunc(args, func(a any) bool { return strings.HasPrefix(a.(string), "--transfer-cpu") }) {
		t.Fatalf("a transfer CPU limit without the value: %v", args)
	}
	if args := argsOf(render(t, "coordinator.transferCPU=4")); !slices.Contains(args, any("--transfer-cpu=4")) {
		t.Fatalf("coordinator args %v", args)
	}
}

// coordinator.transferCPURequest gives the coordinator the transfer workers' CPU request, which it leaves at its default
// without one.
func TestTheChartGivesTheCoordinatorTheTransferCPURequest(t *testing.T) {
	argsOf := func(objects []object) []any {
		return dig(named(t, objects, "Deployment", "yoink-coordinator"), "spec", "template", "spec", "containers", 0, "args").([]any)
	}
	if args := argsOf(render(t)); slices.ContainsFunc(args, func(a any) bool { return strings.HasPrefix(a.(string), "--transfer-cpu-request") }) {
		t.Fatalf("a transfer CPU request without the value: %v", args)
	}
	if args := argsOf(render(t, "coordinator.transferCPURequest=1")); !slices.Contains(args, any("--transfer-cpu-request=1")) {
		t.Fatalf("coordinator args %v", args)
	}
}

// coordinator.transferMemory gives the coordinator the transfer workers' memory limit, which it leaves at its default
// without one, and the platform's alerts warn while a transfer worker nears its limit.
func TestTheChartGivesTheCoordinatorTheTransferMemoryAndAlertsNearIt(t *testing.T) {
	argsOf := func(objects []object) []any {
		return dig(named(t, objects, "Deployment", "yoink-coordinator"), "spec", "template", "spec", "containers", 0, "args").([]any)
	}
	if args := argsOf(render(t)); slices.ContainsFunc(args, func(a any) bool { return strings.HasPrefix(a.(string), "--transfer-memory") }) {
		t.Fatalf("a transfer memory without the value: %v", args)
	}
	objects := render(t, "coordinator.transferMemory=3Gi", "metrics.prometheusRules=true")
	if args := argsOf(objects); !slices.Contains(args, any("--transfer-memory=3Gi")) {
		t.Fatalf("coordinator args %v", args)
	}
	rules := toJSON(t, named(t, objects, "PrometheusRule", "yoink-transfers"))
	for _, want := range []string{"YoinkTransferMemoryHigh", "container_memory_working_set_bytes", "kube_pod_container_resource_limits", "0.8"} {
		if !strings.Contains(rules, want) {
			t.Fatalf("the transfer rule lacks %s: %s", want, rules)
		}
	}
}
