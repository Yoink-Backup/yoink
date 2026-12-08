package chart

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

func TestWorkloadPriorityClass(t *testing.T) {
	for _, class := range []string{"", "backup-work"} {
		t.Run("class="+class, func(t *testing.T) {
			var sets []string
			if class != "" {
				sets = append(sets, "workloadPriorityClassName="+class)
			}
			objects := render(t, sets...)
			for _, name := range []string{"backup-copier", "yoink-enrollment"} {
				job := named(t, objects, "CronJob", name)
				spec := dig(job, "spec", "jobTemplate", "spec", "template", "spec").(object)
				got, exists := spec["priorityClassName"]
				if exists != (class != "") || (exists && got != class) {
					t.Fatalf("%s: priorityClassName = %v", name, got)
				}
			}
			coord := named(t, objects, "Deployment", "yoink-coordinator")
			args := dig(coord, "spec", "template", "spec", "containers", 0, "args").([]any)
			var flags []string
			for _, arg := range args {
				if flag, ok := strings.CutPrefix(arg.(string), "--workload-priority-class-name="); ok {
					flags = append(flags, flag)
				}
			}
			if class == "" && len(flags) != 0 || class != "" && !slices.Equal(flags, []string{class}) {
				t.Fatalf("priority flags %v for class %q", flags, class)
			}
		})
	}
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

// TestAdminTargetsReachNothingAndTakeOnlySteps: a Restore's targets take only step Pods on the recovery services' ports, deny every other connection in, and deny every way out.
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
	if !slices.Equal(from.([]any), []any{"yoink-step"}) {
		t.Fatalf("ingress from %v", from)
	}
	if port := dig(spec, "ingress", 0, "ports", 0, "portNumber", "port"); port != float64(5432) {
		t.Fatalf("port %v", port)
	}
}

// TestOnlyStepsReachTheTargets: a Restore's targets take connections from step Pods alone in every provider; the seal
// and fetch Pods, which move points, never reach a target, since only a procedure's own steps write into one.
func TestOnlyStepsReachTheTargets(t *testing.T) {
	sets := []string{"procedureCatalog.sharedRecoveryServices.pg.port=5432", "networkPolicy.namespaces={shop}"}
	for _, provider := range []string{"admin", "cilium", "kubernetes"} {
		out := render(t, append(sets, "networkPolicy.provider="+provider)...)
		var transfer, targets map[string]any
		for _, kind := range []string{"AdminNetworkPolicy", "CiliumClusterwideNetworkPolicy", "NetworkPolicy"} {
			for _, o := range out {
				if o["kind"] != kind {
					continue
				}
				switch dig(o, "metadata", "name") {
				case "yoink-point-transfer":
					transfer = o
				case "yoink-targets":
					targets = o
				}
			}
		}
		if transfer == nil || targets == nil {
			t.Fatalf("%s: policies missing", provider)
		}
		if text := fmt.Sprint(transfer); strings.Contains(text, "yoink-target") || strings.Contains(text, "5432") {
			t.Errorf("%s: the seal and fetch Pods reach the targets: %v", provider, dig(transfer, "spec"))
		}
		if text := fmt.Sprint(targets); strings.Contains(text, "yoink-fetch") {
			t.Errorf("%s: fetch Pods reach the targets: %v", provider, dig(targets, "spec"))
		}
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
	// the age reader alone lists the DataSets, for the External data sets it observes itself, and writes nothing
	objects := render(t)
	reader := named(t, objects, "ClusterRole", "yoink-reader")
	if rules := dig(reader, "rules").([]any); len(rules) != 1 || !slices.Equal(dig(reader, "rules", 0, "resources").([]any), []any{"datasets"}) ||
		!slices.Equal(dig(reader, "rules", 0, "verbs").([]any), []any{"list"}) {
		t.Fatalf("yoink-reader rules %v", rules)
	}
	subjects, _ := dig(named(t, objects, "ClusterRoleBinding", "yoink-reader"), "subjects").([]any)
	if len(subjects) != 1 || dig(subjects[0].(map[string]any), "name") != "backup-reader" {
		t.Fatalf("yoink-reader subjects %v", subjects)
	}
}

// The coordinator may request API server tokens only of the ServiceAccounts the platform names, and of none without
// them: the role of its own lists them by name.
func TestTheCoordinatorRequestsAPIServerTokensOfTheNamedAccountsAlone(t *testing.T) {
	for _, o := range render(t) {
		if dig(o, "metadata", "name") == "yoink-coordinator-api-tokens" {
			t.Fatalf("the %s exists without named accounts", o["kind"])
		}
	}
	objects := render(t, "coordinator.apiServerTokenAccounts={cluster-state-reader}")
	role := named(t, objects, "ClusterRole", "yoink-coordinator-api-tokens")
	rules, _ := dig(role, "rules").([]any)
	if len(rules) != 1 || !slices.Equal(dig(role, "rules", 0, "resources").([]any), []any{"serviceaccounts/token"}) ||
		!slices.Equal(dig(role, "rules", 0, "verbs").([]any), []any{"create"}) ||
		!slices.Equal(dig(role, "rules", 0, "resourceNames").([]any), []any{"cluster-state-reader"}) {
		t.Fatalf("rules %v", rules)
	}
	if dig(named(t, objects, "ClusterRoleBinding", "yoink-coordinator-api-tokens"), "subjects", 0, "name") != "yoink-coordinator" {
		t.Fatal("the role is not the coordinator's")
	}
	for _, r := range dig(named(t, objects, "ClusterRole", "yoink-coordinator"), "rules").([]any) {
		if slices.Contains(dig(r, "resources").([]any), any("serviceaccounts/token")) {
			t.Fatal("the coordinator's own role grants tokens")
		}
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
// so the earlier engine's declared kinds (kind, and a source of a URL and a project) are no DataSet field, a Restore's
// kind lists no kinds to choose, and no value brings them back. A DataSet's source is where an observed data set's
// points are found, nothing a worker reads.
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
	if dig(dataSet, "properties", "kind") != nil {
		t.Errorf("the DataSet schema offers kind, which no procedure-bound DataSet may set")
	}
	if kinds, _ := dig(dataSet, "properties", "source", "properties").(map[string]any); len(kinds) != 1 || kinds["objectPrefix"] == nil {
		t.Errorf("the DataSet schema offers the sources %v, not the observed objectPrefix alone", kinds)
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
		"procedureCatalog.sharedRuntimes.postgres-17.image.digest=sha256:"+strings.Repeat("3", 64),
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
	if runtimes != 5 {
		t.Fatalf("%d runtimes, want postgres-17, python-3, postgres-17-server, object-sets and object-store-server", runtimes)
	}
}

// TestThePostgresRuntimesEmbedTheProcedureScripts: the runtimes postgres-17 and python-3 declare the procedure's SQL
// and Python files, byte for byte the ones procedures/postgres holds and tests; after a change to a file, copy it into
// procedures/postgres/values.yaml. Each runs its project's own upstream image, pinned by digest.
func TestThePostgresRuntimesEmbedTheProcedureScripts(t *testing.T) {
	objects := render(t, "-f", "../../procedures/postgres/values.yaml")
	held, err := filepath.Glob("../../procedures/postgres/*.[ps][yq]*")
	if err != nil {
		t.Fatal(err)
	}
	embedded := map[string]bool{}
	for _, o := range objects {
		name := dig(o, "metadata", "name")
		if o["kind"] != "ClusterBackupRuntime" || (name != "postgres-17" && name != "python-3") {
			continue
		}
		items, _ := dig(o, "spec", "files", "items").(map[string]any)
		if len(items) == 0 || dig(o, "spec", "files", "mountPath") != "/procedure" {
			t.Errorf("runtime %v files %v", name, dig(o, "spec", "files"))
		}
		for file, content := range items {
			want, err := os.ReadFile("../../procedures/postgres/" + file)
			if err != nil {
				t.Fatal(err)
			}
			if content != string(want) {
				t.Errorf("procedures/postgres/values.yaml embeds another %s than procedures/postgres holds", file)
			}
			embedded[file] = true
		}
		project := map[any]string{"postgres-17": "docker.io/library/postgres", "python-3": "docker.io/library/python"}[name]
		if r := dig(o, "spec", "image", "sources", 0, "registry"); r != project {
			t.Errorf("runtime %v runs %v, not its project's upstream image", name, r)
		}
	}
	for _, path := range held {
		if file := filepath.Base(path); (strings.HasSuffix(file, ".sql") || file == "bootstrap.py" || file == "compare.py") && !embedded[file] {
			t.Errorf("no runtime embeds procedures/postgres/%s", file)
		}
	}
	if len(embedded) == 0 {
		t.Fatal("no runtime postgres-17 or python-3 with files")
	}
}

// TestTheOpenTofuStatesRuntimeEmbedsItsScript: the runtime opentofu-states declares tofu_states.py as its file, byte
// for byte the one procedures/opentofu-states holds and tests, and runs the upstream Python image.
func TestTheOpenTofuStatesRuntimeEmbedsItsScript(t *testing.T) {
	objects := render(t, "-f", "../../procedures/postgres/values.yaml", "-f", "../../procedures/opentofu-states/values.yaml")
	want, err := os.ReadFile("../../procedures/opentofu-states/tofu_states.py")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objects {
		if o["kind"] == "ClusterBackupRuntime" && dig(o, "metadata", "name") == "opentofu-states" {
			if dig(o, "spec", "files", "items", "tofu_states.py") != string(want) {
				t.Error("procedures/opentofu-states/values.yaml embeds another tofu_states.py than procedures/opentofu-states holds")
			}
			if r := dig(o, "spec", "image", "sources", 0, "registry"); r != "docker.io/library/python" {
				t.Errorf("the runtime runs %v", r)
			}
			return
		}
	}
	t.Fatal("no runtime opentofu-states")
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
	objects := render(t, "image.tag=v1.2.3")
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
	if got := dig(api, "spec", "template", "spec", "containers", 0, "image"); got != want {
		t.Fatalf("archive API image %v, want %s", got, want)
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
	want := []string{"--points=site-a=yoink-points-site-a", "--points=site-b=yoink-points-site-b",
		"--objects=site-a=yoink-objects-site-a", "--objects=site-b=yoink-objects-site-b"}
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

// args is a container's arguments, or its command, as strings.
func args(t *testing.T, container any, field string) []string {
	t.Helper()
	list, _ := dig(container, field).([]any)
	out := make([]string, len(list))
	for i, a := range list {
		out[i] = fmt.Sprint(a)
	}
	return out
}

// container is the container of that name in a pod spec's containers or initContainers.
func container(t *testing.T, spec any, field, name string) any {
	t.Helper()
	list, _ := dig(spec, field).([]any)
	for _, c := range list {
		if dig(c, "name") == name {
			return c
		}
	}
	t.Fatalf("no %s %s in %v", field, name, list)
	return nil
}

// TestTheCopierOnlyCopiesPoints: platform.json holds the cluster's part of the placement and nothing else, the copier
// runs with its configuration, its keys, its budget and its object workers and holds no broker token, and the broker
// serves the coordinator alone; no drill account or restore-test CronJob of the copier renders.
func TestTheCopierOnlyCopiesPoints(t *testing.T) {
	objects := render(t)
	var platform map[string]any
	if err := json.Unmarshal([]byte(dig(named(t, objects, "ConfigMap", "backup-platform"), "data", "platform.json").(string)), &platform); err != nil {
		t.Fatal(err)
	}
	if keys := slices.Sorted(maps.Keys(platform)); !slices.Equal(keys, []string{"captureSite", "cluster", "copyBudgetSeconds", "defaultTier", "objectsClass"}) {
		t.Errorf("platform.json keys %v", keys)
	}
	copier := dig(named(t, objects, "CronJob", "backup-copier"), "spec", "jobTemplate", "spec", "template", "spec")
	want := []string{"copier", "--config=/etc/yoink/platform.json", "--key-dir=/etc/yoink/copier", "--budget=3000s", "--copy-workers=32"}
	if got := args(t, container(t, copier, "containers", "copier"), "args"); !slices.Equal(got, want) {
		t.Errorf("copier args %v", got)
	}
	if volumes, _ := dig(copier, "volumes").([]any); len(volumes) != 2 {
		t.Errorf("copier volumes %v", volumes)
	}
	broker := dig(named(t, objects, "Deployment", "backup-broker"), "spec", "template", "spec")
	for _, a := range args(t, container(t, broker, "containers", "broker"), "args") {
		if strings.HasPrefix(a, "--copier") || strings.HasPrefix(a, "--drill") {
			t.Errorf("broker arg %s", a)
		}
	}
	for _, o := range objects {
		name, _ := dig(o, "metadata", "name").(string)
		if name == "backup-drill" || strings.HasSuffix(name, "-restore-test") {
			t.Errorf("%s %s renders", o["kind"], name)
		}
	}
	subjects, _ := dig(named(t, objects, "ClusterRoleBinding", "yoink-placement-read"), "subjects").([]any)
	if len(subjects) != 2 {
		t.Errorf("yoink-placement-read subjects %v", subjects)
	}
}

// TestARuntimesFilesMountAtAnAbsoluteDirectory: the pattern of a runtime's files' mount path takes an absolute path
// whose segments may start with a dot, and refuses . and .. segments and other characters.
func TestARuntimesFilesMountAtAnAbsoluteDirectory(t *testing.T) {
	var crd object
	for _, o := range render(t) {
		if o["kind"] == "CustomResourceDefinition" && dig(o, "metadata", "name") == "clusterbackupruntimes.backup.yoink-backup.org" {
			crd = o
		}
	}
	spec := dig(crd, "spec", "versions", 0, "schema", "openAPIV3Schema", "properties", "spec", "properties")
	pattern, ok := dig(spec, "files", "properties", "mountPath", "pattern").(string)
	if !ok {
		t.Fatal("files.mountPath has no pattern")
	}
	re := regexp.MustCompile(pattern)
	for _, good := range []string{"/procedure", "/opt/.venv", "/usr/lib/postgresql/17/bin", "/a/..b"} {
		if !re.MatchString(good) {
			t.Errorf("refuses %s", good)
		}
	}
	for _, bad := range []string{"/", "opt", "/opt/..", "/opt/.", `/\x`, "/opt python", "/opt//python"} {
		if re.MatchString(bad) {
			t.Errorf("accepts %q", bad)
		}
	}
	for _, field := range []string{"tools", "path"} {
		if dig(spec, field) != nil {
			t.Errorf("a runtime still declares %s", field)
		}
	}
}

// The copier's pass ends by itself: it starts work for copier.passSeconds, below its Job's hour, with
// copier.copyWorkers copies at once; a budget as long as the Job's deadline does not render.
func TestTheCopierPassEndsBeforeItsJobsDeadline(t *testing.T) {
	cronJob := named(t, render(t, "copier.passSeconds=2400", "copier.copyWorkers=6"), "CronJob", "backup-copier")
	spec := dig(cronJob, "spec", "jobTemplate", "spec", "template", "spec")
	got := strings.Join(args(t, container(t, spec, "containers", "copier"), "args"), " ")
	for _, want := range []string{"--budget=2400s", "--copy-workers=6"} {
		if !strings.Contains(got, want) {
			t.Errorf("copier args %q lack %s", got, want)
		}
	}
	if d := fmt.Sprint(dig(cronJob, "spec", "jobTemplate", "spec", "activeDeadlineSeconds")); d != "3600" {
		t.Fatalf("the Job's deadline is %s", d)
	}
	args := []string{"template", "yoink", chartDir, "-n", "yoink", "--kube-version", kubeVersion, "-f", chartDir + "/ci/example-values.yaml", "--set", "copier.passSeconds=3600"}
	if out, err := exec.Command(helm(t), args...).CombinedOutput(); err == nil || !strings.Contains(string(out), "copier.passSeconds") {
		t.Fatalf("a pass as long as the Job rendered: %v %s", err, out)
	}
}

// TestKeysLieInADirectoryPerSite: every identity reads a site's key from the directory named after the site
// (config.Key), so the key Secrets' items lay their files out by site name, not by region; the example's sites are
// named apart from their regions.
func TestKeysLieInADirectoryPerSite(t *testing.T) {
	objects := render(t)
	copier := dig(named(t, objects, "CronJob", "backup-copier"), "spec", "jobTemplate", "spec", "template", "spec")
	broker := dig(named(t, objects, "Deployment", "backup-broker"), "spec", "template", "spec")
	api := dig(named(t, objects, "Deployment", "yoink-api"), "spec", "template", "spec")
	for name, spec := range map[string]any{"copier": copier, "broker": broker, "archive API": api} {
		volumes := fmt.Sprint(dig(spec, "volumes"))
		if !strings.Contains(volumes, "site-a/access_key") || !strings.Contains(volumes, "site-a_access_key") {
			t.Errorf("%s's key items %s lack site-a's", name, volumes)
		}
		if strings.Contains(volumes, "region-a/access_key") {
			t.Errorf("%s's key items %s lie by region", name, volumes)
		}
	}
	if got := args(t, container(t, broker, "containers", "broker"), "args"); !slices.Contains(got, "--site=site-a") {
		t.Errorf("broker args %v", got)
	}
	got := args(t, container(t, api, "containers", "api"), "args")
	for _, want := range []string{"--site=site-a=region-a", "--site=site-b=region-b", "--points=site-a=yoink-points-site-a", "--objects=site-b=yoink-objects-site-b"} {
		if !slices.Contains(got, want) {
			t.Errorf("archive API args %v lack %s", got, want)
		}
	}
}

// TestASiteMayLieOnAnotherBackend: a site of the azureBlob driver renders its stores as Azure containers with
// version-level immutability and its keys as a client identity, and the archive API reads its repositories by that
// driver; an account key only where the site says so.
func TestASiteMayLieOnAnotherBackend(t *testing.T) {
	objects := render(t, "storageCatalog.sites[1].driver=azureBlob", "storageCatalog.sites[1].endpoint=https://account-b.blob.example.com")
	st := named(t, objects, "BackupStore", "yoink-points-site-b")
	if dig(st, "spec", "backend", "driver") != "azureBlob" || dig(st, "spec", "backend", "credential") != "identity" ||
		dig(st, "spec", "backend", "region") != nil || dig(st, "spec", "backend", "addressing") != nil ||
		dig(st, "spec", "immutability", "mechanism") != "azureVersionImmutability" {
		t.Errorf("site-b's store %v", dig(st, "spec"))
	}
	if a := named(t, objects, "BackupStore", "yoink-points-site-a"); dig(a, "spec", "backend", "driver") != "s3" ||
		dig(a, "spec", "immutability", "mechanism") != "s3ObjectLock" {
		t.Errorf("site-a's store %v", dig(a, "spec"))
	}
	copier := dig(named(t, objects, "CronJob", "backup-copier"), "spec", "jobTemplate", "spec", "template", "spec")
	items := fmt.Sprint(dig(copier, "volumes"))
	for _, want := range []string{"site-b/tenant_id", "site-b/client_id", "site-b/client_secret", "site-a/access_key"} {
		if !strings.Contains(items, want) {
			t.Errorf("copier key items %s lack %s", items, want)
		}
	}
	if strings.Contains(items, "site-b/access_key") {
		t.Errorf("copier key items %s hold an access key of the identity's site", items)
	}
	api := dig(named(t, objects, "Deployment", "yoink-api"), "spec", "template", "spec")
	if got := args(t, container(t, api, "containers", "api"), "args"); !slices.Contains(got, "--driver=site-b=azureBlob") || slices.Contains(got, "--account-key=site-b") {
		t.Errorf("archive API args %v", got)
	}
	broker := dig(named(t, objects, "Deployment", "backup-broker"), "spec", "template", "spec")
	if got := args(t, container(t, broker, "containers", "broker"), "args"); !slices.Contains(got, "--driver=s3") || !slices.Contains(got, "--endpoint=https://s3.region-a.example.com") {
		t.Errorf("broker args %v", got)
	}

	objects = render(t, "storageCatalog.sites[1].driver=azureBlob", "storageCatalog.sites[1].credential=accountKey", "storageCatalog.sites[1].endpoint=https://account-b.blob.example.com")
	if st := named(t, objects, "BackupStore", "yoink-points-site-b"); dig(st, "spec", "backend", "credential") != "accountKey" {
		t.Errorf("site-b's store %v", dig(st, "spec"))
	}
	api = dig(named(t, objects, "Deployment", "yoink-api"), "spec", "template", "spec")
	if got := args(t, container(t, api, "containers", "api"), "args"); !slices.Contains(got, "--account-key=site-b") {
		t.Errorf("archive API args %v", got)
	}
	objects = render(t, "storageCatalog.sites[1].driver=gcs", "storageCatalog.sites[1].endpoint=https://storage.example.com")
	if st := named(t, objects, "BackupStore", "yoink-points-site-b"); dig(st, "spec", "backend", "driver") != "gcs" ||
		dig(st, "spec", "backend", "credential") != nil || dig(st, "spec", "immutability", "mechanism") != "gcsObjectRetention" {
		t.Errorf("a gcs site's store %v", dig(st, "spec"))
	}
	copier = dig(named(t, objects, "CronJob", "backup-copier"), "spec", "jobTemplate", "spec", "template", "spec")
	if items := fmt.Sprint(dig(copier, "volumes")); !strings.Contains(items, "site-b/access_key") {
		t.Errorf("a gcs site's HMAC key items %s", items)
	}
	out, err := exec.Command(helm(t), "template", "yoink", chartDir, "--kube-version", kubeVersion, "-f", chartDir+"/ci/example-values.yaml",
		"--set", "storageCatalog.sites[1].credential=accountKey").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "only an azureBlob site") {
		t.Errorf("an account key of an s3 site: %v %s", err, out)
	}
}

// TestTheLogBucketLiesAtTheCaptureSiteOnItsDriver: the archive API's log bucket lies at the capture site, of whatever
// driver, its key laid out under the site's name as the driver's key files.
func TestTheLogBucketLiesAtTheCaptureSiteOnItsDriver(t *testing.T) {
	objects := render(t, "storageCatalog.sites[0].driver=azureBlob", "storageCatalog.sites[0].endpoint=https://account-a.blob.example.com")
	api := dig(named(t, objects, "Deployment", "yoink-api"), "spec", "template", "spec")
	if got := args(t, container(t, api, "containers", "api"), "args"); !slices.Contains(got, "--log-site=site-a") || !slices.Contains(got, "--driver=site-a=azureBlob") {
		t.Errorf("archive API args %v", got)
	}
	volumes := fmt.Sprint(dig(api, "volumes"))
	for _, want := range []string{"site-a/tenant_id", "site-a/client_id", "site-a/client_secret"} {
		if !strings.Contains(volumes, want) {
			t.Errorf("the log key's items %s lack %s", volumes, want)
		}
	}
	objects = render(t)
	api = dig(named(t, objects, "Deployment", "yoink-api"), "spec", "template", "spec")
	if volumes := fmt.Sprint(dig(api, "volumes")); !strings.Contains(volumes, "key:access_key path:site-a/access_key") {
		t.Errorf("an s3 capture site's log key items %s", volumes)
	}
}

// The namespace for external points is one of its own, with the account the list Jobs run as, which holds no token,
// and the coordinator learns it; without it nothing of external points renders.
func TestTheNamespaceForExternalPointsRendersWithItsListAccount(t *testing.T) {
	for _, o := range render(t) {
		if dig(o, "metadata", "name") == "yoink-list" {
			t.Fatalf("yoink-list renders without a namespace for external points")
		}
	}
	objects := render(t, "externalPoints.namespace=yoink-external")
	if labels := dig(named(t, objects, "Namespace", "yoink-external"), "metadata", "labels").(map[string]any); labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Fatalf("the namespace's labels %v", labels)
	}
	account := named(t, objects, "ServiceAccount", "yoink-list")
	if dig(account, "metadata", "namespace") != "yoink-external" || dig(account, "automountServiceAccountToken") != false {
		t.Fatalf("the list account %v", account)
	}
	args, _ := dig(named(t, objects, "Deployment", "yoink-coordinator"), "spec", "template", "spec", "containers", 0, "args").([]any)
	if !slices.Contains(args, any("--external-points-namespace=yoink-external")) {
		t.Fatalf("the coordinator's args %v", args)
	}
	out, err := exec.Command(helm(t), "template", "yoink", chartDir, "--kube-version", kubeVersion, "-f", chartDir+"/ci/example-values.yaml",
		"--set", "externalPoints.namespace=yoink-journal").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "a namespace of its own") {
		t.Fatalf("the journal as the namespace for external points rendered: %v %s", err, out)
	}
}

// The kinds a DataSet's readiness refs may name are read by the coordinator alone, with get and nothing else: the
// first backup only reads whether they are Ready. An operator lists them (coordinator.readinessReads); none by default.
func TestTheCoordinatorGetsTheReadinessRefsKindsOnly(t *testing.T) {
	rules := func(objects []object) []string {
		var found []string
		for _, r := range dig(named(t, objects, "ClusterRole", "yoink-coordinator"), "rules").([]any) {
			m := r.(map[string]any)
			if fmt.Sprint(m["verbs"]) == "[get]" {
				found = append(found, fmt.Sprint(m["apiGroups"], m["resources"]))
			}
		}
		return found
	}
	before := rules(render(t))
	if slices.Contains(before, "[apps] [deployments]") {
		t.Fatalf("no readiness reads by default, got %v", before)
	}
	got := rules(render(t, "coordinator.readinessReads[0].group=apps", "coordinator.readinessReads[0].resource=deployments"))
	if len(got) != len(before)+1 || !slices.Contains(got, "[apps] [deployments]") {
		t.Fatalf("the readiness reads: %v", got)
	}
}

// TestTheChartKnowsNoKindOfStore: the chart takes no store kinds and passes none to a component; which kinds hold data
// is the procedures' and the enrollment policies' to say, the same way for every kind.
func TestTheChartKnowsNoKindOfStore(t *testing.T) {
	for _, o := range render(t) {
		raw, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		if text := strings.ToLower(string(raw)); strings.Contains(text, "store-kinds") || strings.Contains(text, "store_kinds") {
			t.Errorf("%v %v carries store kinds", o["kind"], dig(o, "metadata", "name"))
		}
	}
}
