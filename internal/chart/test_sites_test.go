package chart

import (
	"os/exec"
	"strings"
	"testing"
)

// testSites are values that test the restore of the copies at the example's site-b.
const testSites = `
broker: {testSites: [site-b]}
keys: {testReader: yoink-test-reader-key}
storageCatalog:
  tiers:
    standard:
      siteRestoreTests:
        - {siteRef: site-b, interval: 168h, select: [latest, random]}
networkPolicy: {provider: cilium}
`

// The broker gets a key and the buckets of each site whose copies restore tests read, beside the writer's key, which
// stays the capture site's alone; the tier's further rule names the site.
func TestTheBrokerReadsTheSitesThatRestoreTestsName(t *testing.T) {
	objects := render(t, valuesFile(t, testSites)...)
	broker := toJSON(t, named(t, objects, "Deployment", "backup-broker"))
	for _, want := range []string{
		`"--key-dir=/etc/yoink/writer"`, `"--test-key-dir=/etc/yoink/test-reader"`,
		`\"name\":\"site-b\"`, `\"backupBucket\":\"yoink-points-site-b\"`, `\"objectBucket\":\"yoink-objects-site-b\"`, `\"endpoint\":\"https://s3.region-b.example.com\"`, `\"region\":\"region-b\"`,
		`{"items":[{"key":"site-b_access_key","path":"site-b/access_key"},{"key":"site-b_secret_key","path":"site-b/secret_key"}],"optional":true,"secretName":"yoink-test-reader-key"}`,
		`{"items":[{"key":"site-a_access_key","path":"site-a/access_key"},{"key":"site-a_secret_key","path":"site-a/secret_key"}],"secretName":"yoink-writer-key"}`,
	} {
		if !strings.Contains(broker, want) {
			t.Errorf("no %s in %s", want, broker)
		}
	}
	tier := toJSON(t, named(t, objects, "BackupTier", "standard"))
	if !strings.Contains(tier, `[{"copies":"onlineOnly","every":"168h","select":["latest"]},{"copies":"onlineOnly","every":"168h","select":["latest","random"],"siteRef":"site-b"}]`) {
		t.Errorf("the tier's rules: %s", tier)
	}
	if coordinator := toJSON(t, named(t, objects, "Deployment", "yoink-coordinator")); !strings.Contains(coordinator, `"--copy-wait=9000s"`) {
		t.Errorf("the coordinator waits for a copy as long as the copier may take: %s", coordinator)
	}
	if policy := toJSON(t, named(t, objects, "CiliumClusterwideNetworkPolicy", "yoink-point-transfer")); !strings.Contains(policy, `"s3.region-b.example.com"`) {
		t.Errorf("a fetch cannot reach the site: %s", policy)
	}
}

// Without broker.testSites nothing of the platform knows a second site's key.
func TestTheBrokerReadsNoOtherSiteByDefault(t *testing.T) {
	objects := render(t, "networkPolicy.provider=cilium")
	for kind, name := range map[string]string{"Deployment": "backup-broker", "CiliumClusterwideNetworkPolicy": "yoink-point-transfer", "BackupTier": "standard"} {
		if o := toJSON(t, named(t, objects, kind, name)); strings.Contains(o, "test-reader") || strings.Contains(o, "test-site") || strings.Contains(o, "region-b") || strings.Contains(o, "siteRef") {
			t.Errorf("%s %s: %s", kind, name, o)
		}
	}
	if coordinator := toJSON(t, named(t, objects, "Deployment", "yoink-coordinator")); strings.Contains(coordinator, "copy-wait") {
		t.Errorf("%s", coordinator)
	}
}

// A rule that could never pass fails the chart, not its restore test a week later.
func TestARestoreTestOfASiteTheBrokerCannotReadFailsTheChart(t *testing.T) {
	for name, tc := range map[string]struct{ from, to, says string }{
		// the example's objects store of site-b keeps the objects a point reuses for 15 days then, the capture site's for 30
		"a random point can be gone there": {"", "", "keeps a point for 15 days only"},
		"the broker reads no such site":    {"testSites: [site-b]", "testSites: []", "name it in broker.testSites"},
		"no key":                           {"yoink-test-reader-key", `""`, "keys.testReader"},
		"no such site":                     {"testSites: [site-b]", "testSites: [site-c]", "no site site-c"},
		"the capture site as a test one":   {"testSites: [site-b]", "testSites: [site-a]", "is the capture site"},
		"no select":                        {", select: [latest, random]", "", "the select of site site-b"},
		"the plan keeps no copy there": {"  tiers:", "  plans: {two-sites: {copies: [{name: primary, siteRef: site-a, storeClass: points, from: [capture]}, {name: remote, siteRef: site-b, storeClass: records, from: [primary]}]}}\n  tiers:",
			"keeps no copy at site site-b"},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"template", "yoink", chartDir, "-n", "yoink", "--kube-version", kubeVersion, "-f", chartDir + "/ci/example-values.yaml"},
				valuesFile(t, strings.Replace(testSites, tc.from, tc.to, 1))...)
			if tc.from == "" {
				args = append(args, "--set", "storageCatalog.sites[1].stores[1].days=45")
			}
			out, err := exec.Command(helm(t), args...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.says) {
				t.Fatalf("%v, want %q: %.300s", err, tc.says, out)
			}
		})
	}
}
