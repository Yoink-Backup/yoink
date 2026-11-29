package chart

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

const chartDir = "../../deploy/charts/yoink"

// kubeVersion is the Kubernetes version the chart renders for, the envtest API server's (scripts/fetch_tools.py), since
// a helm built without its release flags assumes an old one
const kubeVersion = "1.37.0"

// object is one rendered object, as generic JSON.
type object = map[string]any

func helm(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	return path
}

// render renders the chart with its example values and sets, each a --set value or -f and a values file.
func render(t *testing.T, sets ...string) []object {
	t.Helper()
	args := []string{"template", "yoink", chartDir, "-n", "yoink", "--kube-version", kubeVersion, "-f", chartDir + "/ci/example-values.yaml"}
	for i := 0; i < len(sets); i++ {
		if sets[i] == "-f" {
			args = append(args, "-f", sets[i+1])
			i++
			continue
		}
		args = append(args, "--set", sets[i])
	}
	var stderr bytes.Buffer
	cmd := exec.Command(helm(t), args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v: %s", err, stderr.String())
	}
	var objects []object
	for _, doc := range strings.Split(string(out), "\n---") {
		var o object
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("%v in\n%s", err, doc)
		}
		if o != nil {
			objects = append(objects, o)
		}
	}
	return objects
}

func named(t *testing.T, objects []object, kind, name string) object {
	t.Helper()
	for _, o := range objects {
		if o["kind"] == kind && dig(o, "metadata", "name") == name {
			return o
		}
	}
	t.Fatalf("no %s %s", kind, name)
	return nil
}

func dig(o any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := o.(map[string]any)
			o = m[k]
		case int:
			l, _ := o.([]any)
			if k >= len(l) {
				return nil
			}
			o = l[k]
		}
	}
	return o
}

func TestTheChartRendersForEveryProvider(t *testing.T) {
	for provider, kind := range map[string]string{"admin": "AdminNetworkPolicy", "cilium": "CiliumClusterwideNetworkPolicy", "kubernetes": "NetworkPolicy", "none": ""} {
		objects := render(t, "networkPolicy.provider="+provider, "networkPolicy.namespaces={shop}")
		var kinds []string
		for _, o := range objects {
			kinds = append(kinds, o["kind"].(string))
		}
		for _, want := range []string{"Deployment", "CustomResourceDefinition", "ValidatingAdmissionPolicy"} {
			if !slices.Contains(kinds, want) {
				t.Fatalf("%s: no %s", provider, want)
			}
		}
		if kind != "" && !slices.Contains(kinds, kind) {
			t.Fatalf("%s: no %s", provider, kind)
		}
	}
}

// TestAdminTargetsReachNothingAndTakeOnlySteps: a Restore's targets take only step and materialize Pods on the recovery
// services' ports, deny every other connection in, and deny every way out.
func TestAdminTargetsReachNothingAndTakeOnlySteps(t *testing.T) {
	spec := named(t, render(t, "procedureCatalog.sharedRecoveryServices.pg.port=5432"), "AdminNetworkPolicy", "yoink-targets")["spec"]
	if got := dig(spec, "subject", "pods", "podSelector", "matchLabels", "app.kubernetes.io/name"); got != "yoink-target" {
		t.Fatalf("subject %v", got)
	}
	if dig(spec, "egress", 0, "action") != "Deny" || dig(spec, "egress", 1) != nil {
		t.Fatalf("egress %v", dig(spec, "egress"))
	}
	if dig(spec, "ingress", 0, "action") != "Allow" || dig(spec, "ingress", 1, "action") != "Deny" {
		t.Fatalf("ingress %v", dig(spec, "ingress"))
	}
	from := dig(spec, "ingress", 0, "from", 0, "pods", "podSelector", "matchExpressions", 0, "values")
	if !slices.Equal(from.([]any), []any{"yoink-step", "yoink-fetch"}) {
		t.Fatalf("ingress from %v", from)
	}
	if port := dig(spec, "ingress", 0, "ports", 0, "portNumber", "port"); port != float64(5432) {
		t.Fatalf("port %v", port)
	}
}

func TestKubernetesTargetsHaveNoWayOut(t *testing.T) {
	np := named(t, render(t, "networkPolicy.provider=kubernetes", "networkPolicy.namespaces={shop}"), "NetworkPolicy", "yoink-targets")
	if dig(np, "metadata", "namespace") != "shop" {
		t.Fatalf("namespace %v", dig(np, "metadata", "namespace"))
	}
	if egress, ok := dig(np, "spec", "egress").([]any); !ok || len(egress) != 0 {
		t.Fatalf("egress %v", dig(np, "spec", "egress"))
	}
	if !slices.Equal(dig(np, "spec", "policyTypes").([]any), []any{"Ingress", "Egress"}) {
		t.Fatalf("policyTypes %v", dig(np, "spec", "policyTypes"))
	}
}

// TestTheCoordinatorsAccountLabelsAreReserved: a Pod labelled with one of the accounts runs as it, and an update never
// changes or removes the label of a Pod that carried one, which would take it out of the isolation policies.
func TestTheCoordinatorsAccountLabelsAreReserved(t *testing.T) {
	p := named(t, render(t), "ValidatingAdmissionPolicy", "yoink-account-labels")
	if m, _ := dig(p, "spec", "matchConditions", 0, "expression").(string); !strings.Contains(m, "[object, oldObject].exists(") {
		t.Fatalf("match condition %q ignores the old object", m)
	}
	if e, _ := dig(p, "spec", "validations", 0, "expression").(string); e != "oldObject == null || variables.oldLabel == variables.label" {
		t.Fatalf("first validation %q", e)
	}
	if e, _ := dig(p, "spec", "validations", 1, "expression").(string); !strings.Contains(e, "object.spec.serviceAccountName == variables.label") {
		t.Fatalf("second validation %q", e)
	}
}

// TestTheRolesGrantTheDeclaredRules: the roles take their rules from the generated file of the declaration.
func TestTheRolesGrantTheDeclaredRules(t *testing.T) {
	read := named(t, render(t), "ClusterRole", "yoink-placement-read")
	if verbs := dig(read, "rules", 0, "verbs"); !slices.Equal(verbs.([]any), []any{"list"}) {
		t.Fatalf("yoink-placement-read verbs %v", verbs)
	}
}

func TestEveryImageIsPinnedByDigest(t *testing.T) {
	for _, o := range render(t) {
		spec := dig(o, "spec", "template", "spec")
		if spec == nil {
			spec = dig(o, "spec", "jobTemplate", "spec", "template", "spec")
		}
		containers, _ := dig(spec, "containers").([]any)
		for i := range containers {
			if image, _ := dig(containers, i, "image").(string); !strings.Contains(image, "@sha256:") {
				t.Fatalf("%v: image %q", dig(o, "metadata", "name"), image)
			}
		}
	}
}

func TestAMissingDigestFails(t *testing.T) {
	out, err := exec.Command(helm(t), "template", "yoink", chartDir, "--kube-version", kubeVersion, "-f", chartDir+"/ci/example-values.yaml", "--set", "image.digest=").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "image.digest") {
		t.Fatalf("rendered without a digest: %v %s", err, out)
	}
}

// TestAnEmptyIsolationListFails: an empty list of the API server's or the object storage's addresses would render a
// policy rule without destinations, which allows every destination (NetworkPolicy) or which the API server rejects
// (AdminNetworkPolicy), and the kubernetes provider without namespaces would isolate nothing; each fails the render.
func TestAnEmptyIsolationListFails(t *testing.T) {
	// a values file, since --set renders {} as a list of one empty string
	for _, c := range []struct{ provider, empty, values string }{
		{"admin", "networkPolicy.apiServer.cidrs", "networkPolicy: {apiServer: {cidrs: []}}"},
		{"admin", "networkPolicy.objectStorage.cidrs", "networkPolicy: {objectStorage: {cidrs: []}}"},
		{"kubernetes", "networkPolicy.apiServer.cidrs", "networkPolicy: {namespaces: [shop], apiServer: {cidrs: []}}"},
		{"kubernetes", "networkPolicy.objectStorage.cidrs", "networkPolicy: {namespaces: [shop], objectStorage: {cidrs: []}}"},
		{"kubernetes", "networkPolicy.namespaces", "networkPolicy: {namespaces: []}"},
	} {
		values := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(values, []byte(c.values), 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{"template", "yoink", chartDir, "--kube-version", kubeVersion, "-f", chartDir + "/ci/example-values.yaml", "-f", values,
			"--set", "networkPolicy.provider=" + c.provider}
		out, err := exec.Command(helm(t), args...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), c.empty+":") {
			t.Errorf("%s rendered with an empty %s: %v %s", c.provider, c.empty, err, out)
		}
	}
}

// TestTheCRDsAdvertiseOnlyWhatARequestCanUse: a DataSet binds a subject and a procedure and a Restore names a DataSet,
// so the earlier engine's declared kinds (kind, source) are no DataSet field, a Restore's kind lists no kinds to choose,
// and no value brings them back.
func TestTheCRDsAdvertiseOnlyWhatARequestCanUse(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	legacy := "admission: {kinds: {tofu-state: {dataSet: true, external: true}, postgres: {store: {group: example.com, resource: databases}, modes: [drill]}}}"
	if err := os.WriteFile(values, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	objects := render(t, "-f", values)
	spec := func(crd string) map[string]any {
		o := named(t, objects, "CustomResourceDefinition", crd+"."+api.Group)
		s, _ := dig(o, "spec", "versions", 0, "schema", "openAPIV3Schema", "properties", "spec").(map[string]any)
		return s
	}
	dataSet := spec("datasets")
	for _, field := range []string{"kind", "source"} {
		if dig(dataSet, "properties", field) != nil {
			t.Errorf("the DataSet schema offers %s, which no procedure-bound DataSet may set", field)
		}
	}
	if enum := dig(spec("restores"), "properties", "kind", "enum"); enum != nil {
		t.Errorf("the Restore schema offers the kinds %v, which no Restore of a DataSet may name", enum)
	}
}

// TestTheCRDsServeTheProgramsAPI: every CRD is in the program's API group, and each resource the program reads and
// writes has its CRD there, serving the program's version.
func TestTheCRDsServeTheProgramsAPI(t *testing.T) {
	crds := map[string]object{}
	for _, o := range render(t) {
		if o["kind"] != "CustomResourceDefinition" {
			continue
		}
		if group := dig(o, "spec", "group"); group != api.Group {
			t.Errorf("CRD %v is in group %v, not %s", dig(o, "metadata", "name"), group, api.Group)
		}
		crds[dig(o, "metadata", "name").(string)] = o
	}
	for _, gvr := range []schema.GroupVersionResource{api.DataSets, api.Restores, api.Backups, api.BackupTiers, api.BackupPlans,
		api.BackupSites, api.BackupStores, api.RetentionStrategies} {
		crd, ok := crds[gvr.Resource+"."+gvr.Group]
		if !ok {
			t.Errorf("no CRD %s.%s", gvr.Resource, gvr.Group)
			continue
		}
		served := false
		versions, _ := dig(crd, "spec", "versions").([]any)
		for i := range versions {
			if dig(versions, i, "name") == gvr.Version && dig(versions, i, "served") == true {
				served = true
			}
		}
		if !served {
			t.Errorf("CRD %s.%s does not serve %s", gvr.Resource, gvr.Group, gvr.Version)
		}
	}
}

// TestTheBrokerTakesThePlatformsOwnComponents: the policies that admit the seal and fetch Pods to the broker, which
// put it into ingress default deny, admit its own namespace's components too, the coordinator among them.
func TestTheBrokerTakesThePlatformsOwnComponents(t *testing.T) {
	cilium := named(t, render(t, "networkPolicy.provider=cilium"), "CiliumNetworkPolicy", "backup-broker-point-jobs")
	if from := dig(cilium, "spec", "ingress", 0, "fromEndpoints", 0); from == nil || len(from.(map[string]any)) != 0 {
		t.Fatalf("cilium: first ingress rule %v, want the namespace's own endpoints", dig(cilium, "spec", "ingress", 0))
	}
	np := named(t, render(t, "networkPolicy.provider=kubernetes", "networkPolicy.namespaces={shop}"), "NetworkPolicy", "backup-broker-point-jobs")
	if from := dig(np, "spec", "ingress", 0, "from", 0, "podSelector"); from == nil || len(from.(map[string]any)) != 0 {
		t.Fatalf("kubernetes: first ingress rule %v, want the namespace's own Pods", dig(np, "spec", "ingress", 0))
	}
}

// TestTheShippedRuntimesKeepTheirRecoveryBundle: every runtime the shipped procedures declare names the retained recovery
// bundle exactly once among its sources, as the ClusterBackupRuntime CRD requires, so an offline restore has the image.
func TestTheShippedRuntimesKeepTheirRecoveryBundle(t *testing.T) {
	objects := render(t, "-f", "../../procedures/postgres/values.yaml", "-f", "../../procedures/object-sets/values.yaml",
		"procedureCatalog.sharedRuntimes.postgres-client.image.digest=sha256:"+strings.Repeat("3", 64),
		"procedureCatalog.sharedRuntimes.postgres-17-server.image.digest=sha256:"+strings.Repeat("3", 64),
		"procedureCatalog.sharedRuntimes.object-store-server.image.digest=sha256:"+strings.Repeat("4", 64))
	runtimes := 0
	for _, o := range objects {
		if o["kind"] != "ClusterBackupRuntime" {
			continue
		}
		runtimes++
		sources, _ := dig(o, "spec", "image", "sources").([]any)
		bundles := 0
		for i := range sources {
			if dig(sources, i, "recoveryBundle") == true {
				bundles++
			}
		}
		if bundles != 1 {
			t.Errorf("runtime %v names the recovery bundle %d times: %v", dig(o, "metadata", "name"), bundles, sources)
		}
	}
	if runtimes != 3 {
		t.Fatalf("%d runtimes, want postgres-client, postgres-17-server and object-store-server", runtimes)
	}
}

// TestNoObjectRendersTwice: every object the chart renders is one of its kind, namespace and name.
func TestNoObjectRendersTwice(t *testing.T) {
	seen := map[string]bool{}
	for _, o := range render(t, "networkPolicy.provider=kubernetes", "networkPolicy.namespaces={shop}") {
		key := fmt.Sprintf("%v %v/%v", o["kind"], dig(o, "metadata", "namespace"), dig(o, "metadata", "name"))
		if seen[key] {
			t.Errorf("%s renders twice", key)
		}
		seen[key] = true
	}
}

// TestOnlyTheCoordinatorAndKubeletsRequestTheAccountsTokens: a token of a reserved account (yoink-seal's, which the
// broker lets write points) comes only from the kubelet, for a Pod's projected volume, or from the coordinator; a person
// with the right to create tokens in a namespace gets none.
func TestOnlyTheCoordinatorAndKubeletsRequestTheAccountsTokens(t *testing.T) {
	p := named(t, render(t), "ValidatingAdmissionPolicy", "yoink-account-tokens")
	if r := dig(p, "spec", "matchConstraints", "resourceRules", 0, "resources", 0); r != "serviceaccounts/token" {
		t.Fatalf("resource %v", r)
	}
	if m, _ := dig(p, "spec", "matchConditions", 0, "expression").(string); !strings.Contains(m, "request.name in ['yoink-step'") {
		t.Fatalf("match condition %q", m)
	}
	e, _ := dig(p, "spec", "validations", 0, "expression").(string)
	if !strings.Contains(e, "system:serviceaccount:yoink:yoink-coordinator") || !strings.Contains(e, "startsWith('system:node:')") {
		t.Fatalf("validation %q", e)
	}
	named(t, render(t), "ValidatingAdmissionPolicyBinding", "yoink-account-tokens")
}

// TestTheMetricsScraperReachesTheBroker: with networkPolicy.metricsNamespace, the policies that hold the broker to
// default deny admit that namespace on the broker's port, so a PodMonitor gets its metrics.
func TestTheMetricsScraperReachesTheBroker(t *testing.T) {
	np := named(t, render(t, "networkPolicy.provider=kubernetes", "networkPolicy.namespaces={shop}", "networkPolicy.metricsNamespace=monitoring"),
		"NetworkPolicy", "backup-broker-point-jobs")
	if ns := dig(np, "spec", "ingress", 1, "from", 0, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"); ns != "monitoring" {
		t.Fatalf("kubernetes: second ingress rule %v", dig(np, "spec", "ingress", 1))
	}
	cilium := named(t, render(t, "networkPolicy.provider=cilium", "networkPolicy.metricsNamespace=monitoring"), "CiliumNetworkPolicy", "backup-broker-point-jobs")
	if ns := dig(cilium, "spec", "ingress", 1, "fromEndpoints", 0, "matchLabels", "k8s:io.kubernetes.pod.namespace"); ns != "monitoring" {
		t.Fatalf("cilium: second ingress rule %v", dig(cilium, "spec", "ingress", 1))
	}
}

// TestAnImagesTagGoesBeforeItsDigest: an image's optional tag, which names the build for a person reading the
// manifests, renders as <repository>:<tag>@<digest>; the digest alone still pins what runs, the coordinator's Jobs
// included.
func TestAnImagesTagGoesBeforeItsDigest(t *testing.T) {
	objects := render(t, "image.tag=v1.2.3", "apiImage.tag=v1.2.3")
	want := "ghcr.io/yoink-backup/yoink:v1.2.3@sha256:" + strings.Repeat("1", 64)
	broker := named(t, objects, "Deployment", "backup-broker")
	if got := dig(broker, "spec", "template", "spec", "containers", 0, "image"); got != want {
		t.Fatalf("broker image %v, want %s", got, want)
	}
	coordinator := named(t, objects, "Deployment", "yoink-coordinator")
	args, _ := dig(coordinator, "spec", "template", "spec", "containers", 0, "args").([]any)
	if !slices.Contains(args, any("--image="+want)) {
		t.Fatalf("coordinator args %v, want --image=%s", args, want)
	}
	api := named(t, objects, "Deployment", "yoink-api")
	if got := dig(api, "spec", "template", "spec", "containers", 0, "image"); got != "ghcr.io/yoink-backup/yoink-api:v1.2.3@sha256:"+strings.Repeat("2", 64) {
		t.Fatalf("archive API image %v", got)
	}
	out, err := exec.Command(helm(t), "template", "yoink", chartDir, "--kube-version", kubeVersion, "-f", chartDir+"/ci/example-values.yaml", "--set", "image.tag=a:b").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "image.tag") {
		t.Fatalf("rendered a tag that is none: %v %s", err, out)
	}
}

// TestTheArchiveAPINamesEveryPointsStoreBeforeTheObjectsStores: the archive API takes the points store of every site,
// then the objects store of every site, each list in the sites' order.
func TestTheArchiveAPINamesEveryPointsStoreBeforeTheObjectsStores(t *testing.T) {
	api := named(t, render(t), "Deployment", "yoink-api")
	args, _ := dig(api, "spec", "template", "spec", "containers", 0, "args").([]any)
	var stores []string
	for _, a := range args {
		if s := a.(string); strings.HasPrefix(s, "--points=") || strings.HasPrefix(s, "--objects=") {
			stores = append(stores, s)
		}
	}
	want := []string{"--points=region-a=yoink-points-site-a", "--points=region-b=yoink-points-site-b",
		"--objects=region-a=yoink-objects-site-a", "--objects=region-b=yoink-objects-site-b"}
	if !slices.Equal(stores, want) {
		t.Fatalf("stores %v, want %v", stores, want)
	}
}

// TestCiliumStepsReachTheAPIServerOnItsPortOnly: the cilium provider's step and prepare Pods reach the API server
// entity only on networkPolicy.apiServer.port, as the other providers' do.
func TestCiliumStepsReachTheAPIServerOnItsPortOnly(t *testing.T) {
	step := named(t, render(t, "networkPolicy.provider=cilium", "networkPolicy.apiServer.port=7443"), "CiliumClusterwideNetworkPolicy", "yoink-step")
	if e := dig(step, "spec", "egress", 0, "toEntities", 0); e != "kube-apiserver" {
		t.Fatalf("first egress rule %v", dig(step, "spec", "egress", 0))
	}
	if p := dig(step, "spec", "egress", 0, "toPorts", 0, "ports", 0); fmt.Sprint(p) != "map[port:7443 protocol:TCP]" {
		t.Fatalf("API server port %v", p)
	}
}

// TestSealAndFetchReachTheDNSAddresses: networkPolicy.dns.cidrs, the DNS servers' addresses outside its Pods (such as
// the DNS Service's range or a node-local cache), are reachable on port 53 from seal and fetch Pods in every provider.
func TestSealAndFetchReachTheDNSAddresses(t *testing.T) {
	sets := []string{"networkPolicy.dns.cidrs={192.0.2.10/32}", "networkPolicy.namespaces={shop}"}
	cilium := named(t, render(t, append(sets, "networkPolicy.provider=cilium")...), "CiliumClusterwideNetworkPolicy", "yoink-point-transfer")
	rules, _ := dig(cilium, "spec", "egress").([]any)
	last := rules[len(rules)-1]
	if c := dig(last, "toCIDR", 0); c != "192.0.2.10/32" || dig(last, "toPorts", 0, "rules", "dns") == nil {
		t.Fatalf("cilium: last egress rule %v", last)
	}
	admin := named(t, render(t, append(sets, "networkPolicy.provider=admin")...), "AdminNetworkPolicy", "yoink-point-transfer")
	found := false
	for _, r := range dig(admin, "spec", "egress").([]any) {
		if dig(r, "name") == "dns" {
			found = fmt.Sprint(dig(r, "to", 1, "networks")) == "[192.0.2.10/32]"
		}
	}
	if !found {
		t.Fatalf("admin: egress %v", dig(admin, "spec", "egress"))
	}
	np := named(t, render(t, append(sets, "networkPolicy.provider=kubernetes")...), "NetworkPolicy", "yoink-point-transfer")
	if c := dig(np, "spec", "egress", 2, "to", 1, "ipBlock", "cidr"); c != "192.0.2.10/32" {
		t.Fatalf("kubernetes: DNS rule %v", dig(np, "spec", "egress", 2))
	}
}
