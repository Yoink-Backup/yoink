package v1alpha2_test

import (
	"os"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// validator compiles the validation rules of a generated CRD's first version, as the API server does.
func validator(t *testing.T, file string) (*cel.Validator, *schema.Structural) {
	t.Helper()
	raw, err := os.ReadFile("../../../deploy/charts/yoink/files/crds/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internal, nil); err != nil {
		t.Fatal(err)
	}
	s, err := schema.NewStructural(&internal)
	if err != nil {
		t.Fatal(err)
	}
	v := cel.NewValidator(s, true, celconfig.PerCallLimit)
	if v == nil {
		t.Fatal("no rules")
	}
	return v, s
}

func validate(t *testing.T, v *cel.Validator, s *schema.Structural, doc string) string {
	t.Helper()
	var obj map[string]any
	if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
		t.Fatal(err)
	}
	errs, _ := v.Validate(t.Context(), field.NewPath(""), s, obj, nil, celconfig.RuntimeCELCostBudget)
	if len(errs) == 0 {
		return ""
	}
	return errs.ToAggregate().Error()
}

// A RecoveryService's further containers, certificates and credential files are checked as the API server checks them:
// the rules compile, and a reference names only the service's host or a credential or certificate (the coordinator
// checks that it is declared).
func TestARecoveryServicesContainersCertificatesAndCredentialFilesAreValidated(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_recoveryservices.yaml")
	base := `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: RecoveryService
metadata: {name: api, namespace: shop}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: kube-apiserver}
  port: 6443
  dataPath: /data
  readiness: {exec: [true], timeout: 5m}
  credentials: [token]
  certificates: [tls]
`
	valid := base + `
  args: [--etcd-servers=http://127.0.0.1:2379]
  containers:
    - {name: etcd, runtimeRef: {kind: ClusterBackupRuntime, name: etcd}, args: [--data-dir=/data/etcd], writablePaths: [/tmp/etcd], env: {TOKEN: $(credentials.token)}}
  files:
    - path: /auth
      credentials: {items: {tokens.csv: "$(credentials.token),restore,restore,system:masters", tls.crt: $(credentials.tls.crt), tls.key: $(credentials.tls.key), host: $(service.host)}}
  outputs:
    server: {value: "https://$(service.host):6443"}
    api: {binding: {token: $(credentials.token), ca.crt: $(credentials.tls.crt)}}
`
	if msg := validate(t, v, s, valid); msg != "" {
		t.Fatalf("a valid service is refused: %s", msg)
	}
	for name, c := range map[string]struct{ doc, message string }{
		"another value in a file":              {base + "  files: [{path: /auth, credentials: {items: {a: $(target.server)}}}]\n", "credential file references only"},
		"an undeclared certificate key":        {base + "  outputs: {ca: {value: $(credentials.tls.pem)}}\n", "output references only"},
		"a container named service":            {base + "  containers: [{name: service, runtimeRef: {kind: ClusterBackupRuntime, name: etcd}}]\n", "not named service"},
		"a container's expanded argument":      {base + "  containers: [{name: etcd, runtimeRef: {kind: ClusterBackupRuntime, name: etcd}, args: [$(HOME)]}]\n", "literal text"},
		"a container writing the data path":    {base + "  containers: [{name: etcd, runtimeRef: {kind: ClusterBackupRuntime, name: etcd}, writablePaths: [/data]}]\n", "writable path"},
		"a container's host variable":          {base + "  containers: [{name: etcd, runtimeRef: {kind: ClusterBackupRuntime, name: etcd}, env: {A: $(service.host)}}]\n", "references only"},
		"a certificate named as a credential":  {strings.Replace(base, "certificates: [tls]", "certificates: [token]", 1), "apart from the credentials"},
		"two sources of one directory":         {base + "  files: [{path: /auth, secret: {name: s, keys: [a]}, credentials: {items: {a: x}}}]\n", "comes from one"},
		"a credential file that names no file": {base + "  files: [{path: /auth, credentials: {items: {'..': x}}}]\n", "names a file"},
	} {
		t.Run(name, func(t *testing.T) {
			if msg := validate(t, v, s, c.doc); !strings.Contains(msg, c.message) {
				t.Fatalf("got %q, want %q", msg, c.message)
			}
		})
	}
}

// Every generated CRD passes the API server's own checks of a definition, among them its rules' estimated cost.
func TestEveryGeneratedCRDIsAValidDefinition(t *testing.T) {
	dir := "../../../deploy/charts/yoink/files/crds/"
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(dir + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(&crd)
		var internal apiextensions.CustomResourceDefinition
		if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internal, nil); err != nil {
			t.Fatal(err)
		}
		if errs := validation.ValidateCustomResourceDefinition(t.Context(), &internal); len(errs) > 0 {
			t.Errorf("%s: %v", f.Name(), errs.ToAggregate())
		}
	}
}

// A procedure's named extra actions are checked as the API server checks them: each name a DNS label, each action with
// at least one step.
func TestAProceduresExtraActionsAreValidated(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_backupprocedures.yaml")
	base := `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupProcedure
metadata: {name: p, namespace: shop}
spec:
  subjectTypes: [{apiVersion: v1, kind: ServiceAccount}]
  runtimeRef: {kind: BackupRuntime, name: r}
  targetProfileRef: t
  artifacts: {objects: {type: file, path: /point/objects.tar}}
  actions:
    capture: [{exec: [capture]}]
    restore: [{exec: [restore]}]
    verify: [{exec: [verify]}]
`
	if msg := validate(t, v, s, base+"    extra: {classify: [{exec: [classify]}], freeze-source: [{bind: target, exec: [freeze]}]}\n"); msg != "" {
		t.Fatalf("valid extra actions are refused: %s", msg)
	}
	for name, c := range map[string]struct{ doc, message string }{
		"a name that is no DNS label": {base + "    extra: {Classify: [{exec: [classify]}]}\n", "DNS label"},
	} {
		t.Run(name, func(t *testing.T) {
			if msg := validate(t, v, s, c.doc); !strings.Contains(msg, c.message) {
				t.Fatalf("got %q, want %q", msg, c.message)
			}
		})
	}
}

// A Restore into from another cluster's backups names an import and neither a target nor a point: it restores into its
// DataSet's own store. Only an into names an import.
func TestARestoreFromAnImportIsAnIntoOfItsOwnStore(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_restores.yaml")
	base := `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: Restore
metadata: {name: r, namespace: shop}
spec:
  dataSetRef: {name: orders}
  reason: the cluster takes over from region-a
  authorization: {cluster: c, dataSetGeneration: 1, dataSetUID: u, requestedBy: p, subjectUID: s}
`
	imported := "  import: {name: sw-1, dataSet: shop/orders, point: sha256:" + strings.Repeat("a", 64) + "}\n"
	if msg := validate(t, v, s, base+"  mode: into\n"+imported); msg != "" {
		t.Fatalf("an into from an import is refused: %s", msg)
	}
	for name, doc := range map[string]string{
		"an import with a target": base + "  mode: into\n  target: {apiVersion: v1, kind: X, name: y}\n" + imported,
		"a drill with an import":  base + "  mode: drill\n  recoveryPointRef: {id: p}\n" + imported,
	} {
		if msg := validate(t, v, s, doc); !strings.Contains(msg, "an import") {
			t.Fatalf("%s: got %q", name, msg)
		}
	}
}

// A DataSet's points are the platform's own (Sealed, also when a DataSet from before the field names none) or someone
// else's (External), and stay what they are: a Sealed DataSet that turned External would leave its sealed points without
// captures, and an External one that turned Sealed would be captured by a procedure that has no capture.
func TestADataSetsPointsNeverChange(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_datasets.yaml")
	doc := func(points string) map[string]any {
		raw := `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: DataSet
metadata: {name: orders, namespace: shop}
spec:
  subjectRef: {apiVersion: example.com/v1, kind: Database, name: orders}
  procedureRef: {kind: ClusterBackupProcedure, name: database}
` + points
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(raw), &obj); err != nil {
			t.Fatal(err)
		}
		return obj
	}
	for name, c := range map[string]struct {
		old, new string
		refused  bool
	}{
		"sealed stays sealed":             {"  points: Sealed\n", "  points: Sealed\n", false},
		"an unset field counts as sealed": {"", "  points: Sealed\n", false},
		"external stays external":         {"  points: External\n", "  points: External\n", false},
		"sealed turns external":           {"  points: Sealed\n", "  points: External\n", true},
		"unset turns external":            {"", "  points: External\n", true},
		"external turns sealed":           {"  points: External\n", "  points: Sealed\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			errs, _ := v.Validate(t.Context(), field.NewPath(""), s, doc(c.new), doc(c.old), celconfig.RuntimeCELCostBudget)
			if c.refused != (len(errs) > 0 && strings.Contains(errs.ToAggregate().Error(), "stay Sealed or External")) {
				t.Fatalf("refused %v, got %v", c.refused, errs)
			}
		})
	}
}

// An observed DataSet names a source instead of a subject and a procedure: its points are External, and it declares
// nothing a procedure's runs would use, since nothing of it is captured, tested or restored.
func TestAnObservedDataSetNamesASourceAndNothingOfAProcedure(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_datasets.yaml")
	const source = `
  source:
    objectPrefix:
      siteRef: region-a
      backend: {driver: s3, endpoint: "https://s3.region-a.example.com", region: region-a, bucket: events}
      prefix: "events/%Y/%m/%d/"
      expectedEvery: 30m
`
	const bound = `
  subjectRef: {apiVersion: example.com/v1, kind: Database, name: orders}
  procedureRef: {kind: ClusterBackupProcedure, name: database}
`
	for name, c := range map[string]struct{ spec, refused string }{
		"a source with External points":    {"  points: External" + source, ""},
		"a subject and a procedure":        {"  points: Sealed" + bound, ""},
		"a source beside a procedure":      {"  points: External" + bound + source, "never both"},
		"neither a source nor a procedure": {"  points: External\n", "never both"},
		"a source with Sealed points":      {"  points: Sealed" + source, "its DataSet's points are External"},
		"a source without points":          {strings.TrimPrefix(source, "\n"), "its DataSet's points are External"},
		"a source with a restore test":     {"  points: External\n  restoreTest: {interval: 24h}" + source, "its DataSet's points are External"},
		"a source with a quota":            {"  points: External\n  quota: {storedBytes: 1Gi}" + source, "its DataSet's points are External"},
		"an s3 source without a region":    {"  points: External" + strings.Replace(source, "region: region-a, ", "", 1), "name it"},
	} {
		t.Run(name, func(t *testing.T) {
			got := validate(t, v, s, "apiVersion: backup.yoink-backup.org/v1alpha2\nkind: DataSet\nmetadata: {name: orders, namespace: shop}\nspec:\n"+c.spec)
			if (c.refused == "") != (got == "") || !strings.Contains(got, c.refused) {
				t.Fatalf("want %q, got %q", c.refused, got)
			}
		})
	}
}

// A procedure of External points lists what someone else makes: it declares a list action and how its output maps to
// points, and nothing of a capture. A procedure of Sealed points keeps declaring all of a capture, and neither turns
// into the other.
func TestAProcedureOfExternalPointsListsAndCapturesNothing(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_clusterbackupprocedures.yaml")
	const head = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata: {name: snapshots}
spec:
  subjectTypes: [{apiVersion: example.com/v1, kind: Database}]
  runtimeRef: {kind: ClusterBackupRuntime, name: provider-cli}
`
	const sealed = `  targetProfileRef: t
  artifacts: {dump: {type: file, path: /point/dump}}
  actions:
    capture: [{exec: [capture]}]
    restore: [{exec: [restore]}]
    verify: [{exec: [verify]}]
`
	const external = `  points: External
  externalPoints:
    points: {from: snapshots.json, id: id, resource: instance_id, createdAt: created_at}
    schedule: {from: instances.json, resource: id, everyHours: backup_schedule.frequency}
  actions:
    list:
      - {exec: [cli, snapshot, list, "project=$(source.project)"], stdout: {file: /work/snapshots.json}}
      - {exec: [cli, instance, list], stdout: {file: /work/instances.json}}
`
	for name, c := range map[string]struct{ spec, refused string }{
		"a procedure of Sealed points":   {sealed, ""},
		"a procedure of External points": {external, ""},
		"Sealed points without a capture": {`  targetProfileRef: t
  artifacts: {dump: {type: file, path: /point/dump}}
  actions:
    restore: [{exec: [restore]}]
    verify: [{exec: [verify]}]
`, "declares capture, restore and verify"},
		"Sealed points with a list action": {sealed + "    list: [{exec: [list], stdout: {file: /work/x.json}}]\n", "neither a list action"},
		"External points with a capture":   {external + "    capture: [{exec: [capture]}]\n", "nothing of a capture"},
		"External points without a mapping": {`  points: External
  actions:
    list: [{exec: [list], stdout: {file: /work/snapshots.json}}]
`, "nothing of a capture"},
		"a mapping of a file no step writes":          {strings.Replace(external, "from: instances.json", "from: schedules.json", 1), "files that a list step writes"},
		"a list step whose executable is a parameter": {strings.Replace(external, "exec: [cli, instance, list]", `exec: ["$(source.tool)"]`, 1), "literal executable"},
	} {
		t.Run(name, func(t *testing.T) {
			got := validate(t, v, s, head+c.spec)
			if (c.refused == "") != (got == "") || !strings.Contains(got, c.refused) {
				t.Fatalf("want %q, got %q", c.refused, got)
			}
		})
	}
	doc := func(spec string) map[string]any {
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(head+spec), &obj); err != nil {
			t.Fatal(err)
		}
		return obj
	}
	errs, _ := v.Validate(t.Context(), field.NewPath(""), s, doc(external), doc(sealed), celconfig.RuntimeCELCostBudget)
	if len(errs) == 0 || !strings.Contains(errs.ToAggregate().Error(), "stay Sealed or External") {
		t.Fatalf("a procedure's points changed: %v", errs)
	}
}

// A procedure of External points may restore, verify and release copies of its points: its steps are commands of the
// tool's own image and nothing of a sealed procedure's, a restore names the copy it makes and how to release it, and
// only a verify step binds the store's credential. It may close a kept copy's public access with steps that read the
// copy's state again, and say where its list action shows the copies.
func TestAProcedureOfExternalPointsRestoresVerifiesAndReleasesCopies(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_clusterbackupprocedures.yaml")
	const head = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata: {name: snapshots}
spec:
  subjectTypes: [{apiVersion: example.com/v1, kind: Database}]
  runtimeRef: {kind: ClusterBackupRuntime, name: provider-cli}
  points: External
`
	const mapping = `  externalPoints:
    points: {from: snapshots.json, id: id, resource: instance_id, createdAt: created_at, outputs: {size: node_type}}
    copy:
      from: copy.json
      id: id
      name: name
      state: {from: ready.json, outputs: {host: endpoints.0.ip}, public: {items: endpoints, path: load_balancer}}
      inspect: {from: inspected.json, id: id, name: name}
    verifyBinding: {grantRef: database-reader, configRef: database-env}
`
	const actions = `  actions:
    list: [{exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}]
    restore:
      - {exec: [cli, snapshot, restore, "$(point.id)", "name=$(copy.name)"], stdout: {file: /work/copy.json}}
      - {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/ready.json}}
    verify:
      - {bind: store, runtimeRef: {kind: ClusterBackupRuntime, name: database}, exec: [dump, --file, /dev/null], env: {HOST: "$(copy.outputs.host)"}}
    release:
      - {exec: [cli, instance, delete, "$(copy.id)"]}
    inspect:
      - {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/inspected.json}}
`
	const closing = `    close:
      - {exec: [cli, endpoint, delete, "$(copy.id)"]}
      - {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/ready.json}}
`
	for name, c := range map[string]struct{ spec, refused string }{
		"restore, verify and release":  {mapping + actions, ""},
		"a restore without a release":  {mapping + strings.Split(actions, "    release:")[0], "names the copy it makes"},
		"a restore without an inspect": {mapping + strings.Split(actions, "    inspect:")[0], "inspect action"},
		"a copy without an inspect":    {strings.Replace(mapping, "      inspect: {from: inspected.json, id: id, name: name}\n", "", 1) + actions, "inspect action"},
		"an inspect of another file":   {mapping + strings.Replace(actions, "/work/inspected.json", "/work/other.json", 1), "The inspect step writes the file"},
		"a restore step that writes the inspect's file": {strings.Replace(mapping, "from: inspected.json", "from: ready.json", 1) +
			strings.Replace(actions, "/work/inspected.json", "/work/ready.json", 1), "The inspect step writes the file"},
		"an inspect without a restore": {strings.Split(mapping, "    copy:")[0] + `  actions:
    list: [{exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}]
    inspect: [{exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/inspected.json}}]
`, "inspect action"},
		"a restore without a copy": {strings.Split(mapping, "    copy:")[0] + actions, "names the copy it makes"},
		"a release without a restore": {strings.Split(mapping, "    copy:")[0] + `  actions:
    list: [{exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}]
    release: [{exec: [cli, instance, delete, "$(copy.id)"]}]
`, "names the copy it makes"},
		"a verify without a restore": {`  externalPoints:
    points: {from: snapshots.json, id: id, resource: instance_id, createdAt: created_at}
  actions:
    list: [{exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}]
    verify: [{exec: [dump]}]
`, "names the copy it makes"},
		"a copy no restore step writes":  {strings.Replace(mapping, "from: copy.json", "from: other.json", 1) + actions, "files that a restore step writes"},
		"a state no restore step writes": {strings.Replace(mapping, "from: ready.json", "from: other.json", 1) + actions, "files that a restore step writes"},
		"a restore step that binds":      {mapping + strings.Replace(actions, `- {exec: [cli, instance, get`, `- {bind: store, exec: [cli, instance, get`, 1), "commands of the tool's own image"},
		"a restore step that materializes": {mapping + strings.Replace(actions, `- {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/ready.json}}`,
			`- {exec: [cli, instance, get], stdout: {file: /work/ready.json}, materialize: {artifact: a, destination: work/x}}`, 1), "commands of the tool's own image"},
		"a verify step with input": {mapping + strings.Replace(actions, "exec: [dump, --file, /dev/null]", "exec: [dump], stdin: {artifact: dump}", 1), "commands of the tool's own image"},
		// a restore step's declared failures class its tool's message (a refused grant), as a sealed procedure's do
		"a restore step with declared failures": {mapping + strings.Replace(actions, `- {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/ready.json}}`,
			`- {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/ready.json}, failures: [{class: PermissionDenied, pattern: "not managed"}]}`, 1), ""},
		"a verify step of another binding":   {mapping + strings.Replace(actions, "bind: store", "bind: target", 1), "binds the store"},
		"a close that reads the copy again":  {mapping + actions + closing, ""},
		"copies in the list action's output": {strings.Replace(mapping, "    copy:", "    copies: {from: snapshots.json, id: id, name: name, public: {items: endpoints, path: public}}\n    copy:", 1) + actions, ""},
		"a close that writes no state":       {mapping + actions + strings.Split(closing, "      - {exec: [cli, instance, get")[0], "writes the file of externalPoints.copy.state again"},
		"a close without a public condition": {strings.Replace(mapping, ", public: {items: endpoints, path: load_balancer}", "", 1) + actions + closing, "writes the file of externalPoints.copy.state again"},
		"a close without a restore": {strings.Split(mapping, "    copy:")[0] + `  actions:
    list: [{exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}]
` + closing, "names the copy it makes"},
		"run secrets": {strings.Replace(mapping, "    verifyBinding:", "    runSecrets: [password, token2]\n    verifyBinding:", 1) + actions, ""},
		"run secrets without a restore": {`  externalPoints:
    points: {from: snapshots.json, id: id, resource: instance_id, createdAt: created_at}
    runSecrets: [password]
  actions:
    list: [{exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}]
`, "Run secrets come only with a restore"},
		"a release step that names a run secret": {strings.Replace(mapping, "    verifyBinding:", "    runSecrets: [password]\n    verifyBinding:", 1) +
			strings.Replace(actions, `{exec: [cli, instance, delete, "$(copy.id)"]}`, `{exec: [cli, instance, delete, "$(copy.id)"], env: {P: "$(run.password)"}}`, 1), "no list, inspect or release step names one"},
		"copies of a file no list step writes": {strings.Replace(mapping, "    copy:", "    copies: {from: instances.json, id: id, name: name}\n    copy:", 1) + actions, "externalPoints.copies reads a file"},
		"a bound verify step without a grant":  {strings.Split(mapping, "    verifyBinding:")[0] + actions, "binds the store"},
	} {
		t.Run(name, func(t *testing.T) {
			got := validate(t, v, s, head+c.spec)
			if (c.refused == "") != (got == "") || !strings.Contains(got, c.refused) {
				t.Fatalf("want %q, got %q", c.refused, got)
			}
		})
	}
	sealed := strings.Replace(head, "  points: External\n", "", 1) + `  targetProfileRef: t
  artifacts: {dump: {type: file, path: /point/dump}}
  actions:
    capture: [{exec: [capture]}]
    restore: [{exec: [restore]}]
    verify: [{exec: [verify]}]
    release: [{exec: [release]}]
`
	if got := validate(t, v, s, sealed); !strings.Contains(got, "neither a list action") {
		t.Fatalf("a Sealed procedure with a release action: %q", got)
	}
	if got := validate(t, v, s, strings.Replace(sealed, "    release: [{exec: [release]}]", "    close: [{exec: [close]}]", 1)); !strings.Contains(got, "neither a list action") {
		t.Fatalf("a Sealed procedure with a close action: %q", got)
	}
	if got := validate(t, v, s, strings.Replace(sealed, "    release: [{exec: [release]}]", "    inspect: [{exec: [inspect], stdout: {file: /work/i.json}}]", 1)); !strings.Contains(got, "neither a list action") {
		t.Fatalf("a Sealed procedure with an inspect action: %q", got)
	}
}

// An ExternalPointPolicy may name a second credential for restores, and how old it may grow.
func TestAnExternalPointPolicyNamesItsRestoreCredential(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_externalpointpolicies.yaml")
	const head = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ExternalPointPolicy
metadata: {name: snapshots}
spec:
  procedureRef: {kind: ClusterBackupProcedure, name: snapshots}
  subjects: [{apiVersion: example.com/v1, kind: Database, resourceIDFrom: status.id}]
`
	for name, c := range map[string]struct{ spec, refused string }{
		"both credentials":               {"  credentials: {secretRef: {name: lister}, restoreSecretRef: {name: restorer}, restoreMaxAge: 2h}\n", ""},
		"one Secret for both":            {"  credentials: {secretRef: {name: lister}, restoreSecretRef: {name: lister}}\n", "Secret of its own"},
		"a max age without a credential": {"  credentials: {secretRef: {name: lister}, restoreMaxAge: 2h}\n", "belongs to restoreSecretRef"},
	} {
		t.Run(name, func(t *testing.T) {
			got := validate(t, v, s, head+c.spec)
			if (c.refused == "") != (got == "") || !strings.Contains(got, c.refused) {
				t.Fatalf("want %q, got %q", c.refused, got)
			}
		})
	}
}

// An ExternalPointPolicy's tierAnnotation, for the policy and for one subject, is a qualified annotation key.
func TestAnExternalPointPolicysTierAnnotationIsAnAnnotationKey(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_externalpointpolicies.yaml")
	const head = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ExternalPointPolicy
metadata: {name: snapshots}
spec:
  procedureRef: {kind: ClusterBackupProcedure, name: snapshots}
`
	subject := func(key string) string {
		return "  subjects: [{apiVersion: example.com/v1, kind: Database, resourceIDFrom: status.id, tierAnnotation: '" + key + "'}]\n"
	}
	plain := "  subjects: [{apiVersion: example.com/v1, kind: Database, resourceIDFrom: status.id}]\n"
	for name, c := range map[string]struct{ spec, refused string }{
		"a prefixed key":          {"  tierAnnotation: yoink-backup.org/tier\n" + plain, ""},
		"a key without a prefix":  {"  tierAnnotation: tier\n" + plain, ""},
		"a subject's own key":     {subject("stores.example.com/backup-tier"), ""},
		"two slashes":             {"  tierAnnotation: a/b/c\n" + plain, "qualified annotation key"},
		"an upper-case prefix":    {"  tierAnnotation: Example.com/tier\n" + plain, "qualified annotation key"},
		"a name of 64 characters": {"  tierAnnotation: example.com/" + strings.Repeat("a", 64) + "\n" + plain, "qualified annotation key"},
		"a subject's empty name":  {subject("example.com/"), "qualified annotation key"},
		"a space":                 {subject("example.com/back up"), "qualified annotation key"},
	} {
		t.Run(name, func(t *testing.T) {
			got := validate(t, v, s, head+c.spec)
			if (c.refused == "") != (got == "") || !strings.Contains(got, c.refused) {
				t.Fatalf("want %q, got %q", c.refused, got)
			}
		})
	}
}

// An ExternalPointPolicy may observe resources that no Kubernetes object stands for, each with a DataSet of its own
// name: a policy names subjects, resources or both, and no two resources name one DataSet. An External DataSet of
// such a resource binds a procedure without a subject; a Sealed one never does.
func TestAnExternalPointPolicyObservesResourcesWithoutAnObject(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_externalpointpolicies.yaml")
	const head = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ExternalPointPolicy
metadata: {name: snapshots}
spec:
  procedureRef: {kind: ClusterBackupProcedure, name: snapshots}
`
	const subjects = "  subjects: [{apiVersion: example.com/v1, kind: Database, resourceIDFrom: status.id}]\n"
	resources := func(entries ...string) string { return "  resources:\n" + strings.Join(entries, "") }
	entry := func(id, namespace, name string) string {
		return "    - {resourceID: " + id + ", dataSet: {namespace: " + namespace + ", name: " + name + "}, tier: t1}\n"
	}
	for name, c := range map[string]struct{ spec, refused string }{
		"resources alone":            {resources(entry("db-1", "ops", "orders-db"), entry("db-2", "ops", "carts-db")), ""},
		"resources beside subjects":  {subjects + resources(entry("db-1", "ops", "orders-db")), ""},
		"one DataSet twice":          {resources(entry("db-1", "ops", "orders-db"), entry("db-2", "ops", "orders-db")), "a DataSet of its own"},
		"one name in two namespaces": {resources(entry("db-1", "ops", "orders-db"), entry("db-2", "shop", "orders-db")), ""},
		"neither":                    {"", "subjects, resources or both"},
	} {
		t.Run(name, func(t *testing.T) {
			got := validate(t, v, s, head+c.spec)
			if (c.refused == "") != (got == "") || !strings.Contains(got, c.refused) {
				t.Fatalf("want %q, got %q", c.refused, got)
			}
		})
	}
	v, s = validator(t, "backup.yoink-backup.org_datasets.yaml")
	const set = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: DataSet
metadata: {name: orders-db, namespace: ops}
spec:
  procedureRef: {kind: ClusterBackupProcedure, name: snapshots}
`
	if got := validate(t, v, s, set+"  points: External\n"); got != "" {
		t.Fatalf("an External DataSet of a resource without an object: %q", got)
	}
	if got := validate(t, v, s, set); !strings.Contains(got, "Bind a subject and procedure together") {
		t.Fatalf("a Sealed DataSet with a procedure and no subject: %q", got)
	}
}

// A policy's copyAccess names the addresses a restricted copy may admit: narrow CIDRs only, never every address.
func TestAnExternalPointPolicysAllowedAddressesAreNarrow(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_externalpointpolicies.yaml")
	const head = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ExternalPointPolicy
metadata: {name: snapshots}
spec:
  procedureRef: {kind: ClusterBackupProcedure, name: snapshots}
  subjects: [{apiVersion: example.com/v1, kind: Database, resourceIDFrom: status.id}]
  copyAccess:
    allowedAddresses: `
	for addresses, refused := range map[string]bool{
		`["192.0.2.0/24", "192.0.2.7/32", "2001:db8:1::/56", "2001:db8:1:2::1/128"]`: false,
		"[0.0.0.0/0]":       true,
		`["::/0"]`:          true,
		"[192.0.2.0/23]":    true,
		`["2001:db8::/48"]`: true,
		"[192.0.2.7]":       true,
		"[not-an-address]":  true,
	} {
		got := validate(t, v, s, head+addresses+"\n")
		if refused != strings.Contains(got, "allowed address") {
			t.Fatalf("%s: %q", addresses, got)
		}
	}
}

// A copy's state may read its access list and further outputs from files of their own, and a verify step of External
// points may write outputs of the copy into files; a Sealed procedure's verify steps write none.
func TestACopysStateReadsSeveralFiles(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_clusterbackupprocedures.yaml")
	const doc = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata: {name: snapshots}
spec:
  subjectTypes: [{apiVersion: example.com/v1, kind: Database}]
  runtimeRef: {kind: ClusterBackupRuntime, name: provider-cli}
  points: External
  externalPoints:
    points: {from: snapshots.json, id: id, resource: instance_id, createdAt: created_at}
    copy:
      from: copy.json
      id: id
      name: name
      state:
        from: ready.json
        public: {items: endpoints, path: load_balancer}
        restricted: {from: acl.json, address: ip}
        fileOutputs: {ca: {from: cert.json, path: content}}
      inspect: {from: inspected.json, id: id, name: name}
  actions:
    list: [{exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}]
    restore:
      - {exec: [cli, snapshot, restore, "name=$(copy.name)"], stdout: {file: /work/copy.json}}
      - {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/ready.json}}
    verify:
      - {exec: [dump], files: {/tmp/ca.pem: "$(copy.outputs.ca)"}}
    release: [{exec: [cli, instance, delete, "$(copy.id)"]}]
    inspect: [{exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/inspected.json}}]
`
	if got := validate(t, v, s, doc); got != "" {
		t.Fatalf("a state of several files: %q", got)
	}
	// a restore step that runs a client of the copy reads its certificate from a file as a verify step does
	restoreFile := strings.Replace(doc, `      - {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/ready.json}}
`, `      - {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/ready.json}}
      - {exec: [client, grant], files: {/tmp/ca.pem: "$(copy.outputs.ca)"}}
`, 1)
	if got := validate(t, v, s, restoreFile); got != "" {
		t.Fatalf("a restore step with files: %q", got)
	}
	sealed := `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata: {name: database}
spec:
  subjectTypes: [{apiVersion: example.com/v1, kind: Database}]
  runtimeRef: {kind: ClusterBackupRuntime, name: database}
  targetProfileRef: t
  artifacts: {dump: {type: file, path: /point/dump}}
  actions:
    capture: [{exec: [capture]}]
    restore: [{exec: [restore]}]
    verify: [{exec: [verify], files: {/tmp/x: y}}]
`
	if got := validate(t, v, s, sealed); !strings.Contains(got, "files") {
		t.Fatalf("a Sealed verify step with files: %q", got)
	}
	sealedRestore := strings.Replace(strings.Replace(sealed, ", files: {/tmp/x: y}", "", 1), "restore: [{exec: [restore]}]", "restore: [{exec: [restore], files: {/tmp/x: y}}]", 1)
	if got := validate(t, v, s, sealedRestore); !strings.Contains(got, "files") {
		t.Fatalf("a Sealed restore step with files: %q", got)
	}
}

// A restore or close step of External points may run once per item of a list; such a step writes no file. (That only
// such a step names $(each.<as>.<path>) the coordinator checks: a rule over every argument costs too much here.)
func TestAStepOfExternalPointsMayRunForEachItemOfAList(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_clusterbackupprocedures.yaml")
	const head = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata: {name: snapshots}
spec:
  subjectTypes: [{apiVersion: example.com/v1, kind: Database}]
  runtimeRef: {kind: ClusterBackupRuntime, name: provider-cli}
  points: External
  externalPoints:
    points: {from: snapshots.json, id: id, resource: instance_id, createdAt: created_at}
    copy: {from: copy.json, id: id, name: name, inspect: {from: inspected.json, id: id, name: name}}
  actions:
    list: [{exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}]
    release: [{exec: [cli, instance, delete, "$(copy.id)"]}]
    inspect: [{exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/inspected.json}}]
    restore:
      - {exec: [cli, snapshot, restore, "name=$(copy.name)"], stdout: {file: /work/copy.json}}
      - {exec: [cli, database, list, "$(copy.id)"], stdout: {file: /work/dbs.json}}
`
	for name, c := range map[string]struct{ step, refused string }{
		"for each item": {`      - forEach: {from: dbs.json, as: db, where: {path: name, notEquals: rdb}}
        exec: [cli, privilege, set, "$(copy.id)", "database-name=$(each.db.name)"]
`, ""},
		// several conditions, each of where's form, every one of which an item meets; a boolean field reads as its JSON text
		"for each item meeting every condition": {`      - forEach: {from: dbs.json, as: db, where: {path: managed, equals: "true"}, whereAll: [{path: name, notEquals: rdb}, {path: name, prefix: app}]}
        exec: [cli, privilege, set, "$(copy.id)", "database-name=$(each.db.name)"]
`, ""},
		"a condition without a value": {`      - forEach: {from: dbs.json, as: db, whereAll: [{path: name}]}
        exec: [cli, privilege, set, "$(copy.id)", "database-name=$(each.db.name)"]
`, "Name the value"},
		"for each item, writing a file": {`      - forEach: {from: dbs.json, as: db}
        exec: [cli, privilege, set, "database-name=$(each.db.name)"]
        stdout: {file: /work/out.json}
`, "writes no file"},
	} {
		t.Run(name, func(t *testing.T) {
			got := validate(t, v, s, head+c.step)
			if (c.refused == "") != (got == "") || !strings.Contains(got, c.refused) {
				t.Fatalf("want %q, got %q", c.refused, got)
			}
		})
	}
}

// The access action comes with externalPoints.copies.access and only with it: it reads the copy by $(copy.id), writes
// the files the mapping reads and names no run secret or point; a restore step that restricts the copy needs it.
func TestAProceduresAccessActionReadsOneCopy(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_clusterbackupprocedures.yaml")
	const spec = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata: {name: snapshots}
spec:
  subjectTypes: [{apiVersion: example.com/v1, kind: Database}]
  runtimeRef: {kind: ClusterBackupRuntime, name: provider-cli}
  points: External
  externalPoints:
    points: {from: snapshots.json, id: id, resource: instance_id, createdAt: created_at}
    copy:
      from: copy.json
      id: id
      name: name
      state: {from: ready.json, public: {items: endpoints, path: private_network, absent: true}, restricted: {from: copy-acl.json, address: ip}}
      inspect: {from: inspected.json, id: id, name: name}
    copies:
      from: instances.json
      id: id
      name: name
      access: {from: instance.json, id: id, name: name, public: {items: endpoints, path: private_network, absent: true}, restricted: {from: acl.json, address: ip}}
  actions:
    list:
      - {exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}
      - {exec: [cli, instance, list], stdout: {file: /work/instances.json}}
    restore:
      - {exec: [cli, snapshot, restore, "$(point.id)", "name=$(copy.name)"], stdout: {file: /work/copy.json}}
      - {exec: [cli, instance, wait, "$(copy.id)"], stdout: {file: /work/ready.json}}
      - {exec: [cli, acl, set, "$(copy.id)"]}
      - {exec: [cli, acl, list, "$(copy.id)"], stdout: {file: /work/copy-acl.json}, restricts: true}
    release: [{exec: [cli, instance, delete, "$(copy.id)"]}]
    inspect: [{exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/inspected.json}}]
    access:
      - {exec: [cli, instance, get, "$(copy.id)", "region=$(source.region)"], stdout: {file: /work/instance.json}}
      - {exec: [cli, acl, list, "$(copy.id)"], stdout: {file: /work/acl.json}}
`
	const access = `    access:
      - {exec: [cli, instance, get, "$(copy.id)", "region=$(source.region)"], stdout: {file: /work/instance.json}}
      - {exec: [cli, acl, list, "$(copy.id)"], stdout: {file: /work/acl.json}}
`
	const mapping = `      access: {from: instance.json, id: id, name: name, public: {items: endpoints, path: private_network, absent: true}, restricted: {from: acl.json, address: ip}}
`
	for name, c := range map[string]struct{ doc, refused string }{
		"an access action that reads the copy": {spec, ""},
		"an access action without its mapping": {strings.Replace(spec, mapping, "", 1), "comes with externalPoints.copies.access"},
		"a mapping without the access action":  {strings.Replace(strings.Replace(spec, access, "", 1), ", restricts: true", "", 1), "comes with externalPoints.copies.access"},
		"an access that names no copy":         {strings.Replace(spec, `get, "$(copy.id)", "region`, `get, "region`, 1), "comes with externalPoints.copies.access"},
		"an access of another file":            {strings.Replace(spec, "/work/instance.json", "/work/other.json", 1), "comes with externalPoints.copies.access"},
		"an access list no step writes":        {strings.Replace(spec, "/work/acl.json", "/work/other.json", 1), "comes with externalPoints.copies.access"},
		"an access that reads a run secret":    {strings.Replace(spec, `"region=$(source.region)"`, `"$(run.password)"`, 1), "comes with externalPoints.copies.access"},
		"an access that reads the point":       {strings.Replace(spec, `"region=$(source.region)"`, `"$(point.id)"`, 1), "comes with externalPoints.copies.access"},
		"a restricting step without access":    {strings.Replace(strings.Replace(spec, access, "", 1), mapping, "", 1), "needs the access action"},
	} {
		t.Run(name, func(t *testing.T) {
			got := validate(t, v, s, c.doc)
			if c.refused == "" && got != "" {
				t.Fatalf("refused: %s", got)
			}
			if c.refused != "" && !strings.Contains(got, c.refused) {
				t.Fatalf("got %q, want %q", got, c.refused)
			}
		})
	}
}

// The restore holds after the step with restricts while the coordinator reads the copy, and the steps count the copy
// exposed until a step's own file shows its access list within the allowed addresses: so restricts sits on exactly the
// step that writes the file copy.state.restricted reads (its from, else the state's own). On the step that changes the
// list, before the one that reads it back, the hold came before the evidence and the steps counted it as exposure.
func TestARestrictingStepIsTheOneWhoseOutputShowsTheRestriction(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_clusterbackupprocedures.yaml")
	const spec = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata: {name: snapshots}
spec:
  subjectTypes: [{apiVersion: example.com/v1, kind: Database}]
  runtimeRef: {kind: ClusterBackupRuntime, name: provider-cli}
  points: External
  externalPoints:
    points: {from: snapshots.json, id: id, resource: instance_id, createdAt: created_at}
    copy:
      from: copy.json
      id: id
      name: name
      state: {from: ready.json, public: {items: endpoints, path: private_network, absent: true}, restricted: {from: acl.json, address: ip}}
      inspect: {from: inspected.json, id: id, name: name}
    copies:
      from: instances.json
      id: id
      name: name
      access: {from: instance.json, id: id, name: name, restricted: {from: access-acl.json, address: ip}}
  actions:
    list:
      - {exec: [cli, snapshot, list], stdout: {file: /work/snapshots.json}}
      - {exec: [cli, instance, list], stdout: {file: /work/instances.json}}
    restore:
      - {exec: [cli, snapshot, restore, "$(point.id)", "name=$(copy.name)"], stdout: {file: /work/copy.json}}
      - {exec: [cli, instance, wait, "$(copy.id)"], stdout: {file: /work/ready.json}}
      - {exec: [cli, acl, set, "$(copy.allowedAddresses)", "$(copy.id)", --wait]}
      - {exec: [cli, acl, list, "$(copy.id)"], stdout: {file: /work/acl.json}, restricts: true}
      - {exec: [cli, user, create, "$(copy.id)"]}
    release: [{exec: [cli, instance, delete, "$(copy.id)"]}]
    inspect: [{exec: [cli, instance, wait, "$(copy.id)"], stdout: {file: /work/inspected.json}}]
    access:
      - {exec: [cli, instance, get, "$(copy.id)"], stdout: {file: /work/instance.json}}
      - {exec: [cli, acl, list, "$(copy.id)"], stdout: {file: /work/access-acl.json}}
`
	const set = `      - {exec: [cli, acl, set, "$(copy.allowedAddresses)", "$(copy.id)", --wait]}`
	const read = `      - {exec: [cli, acl, list, "$(copy.id)"], stdout: {file: /work/acl.json}, restricts: true}`
	for name, c := range map[string]struct{ doc, refused string }{
		"restricts on the step that reads the access list back": {spec, ""},
		// the shape of a procedure that restricted on the step changing the list, before the one that reads it back
		"restricts on the step that changes the list": {strings.Replace(strings.Replace(spec, set, set[:len(set)-1]+", restricts: true}", 1), ", restricts: true}\n      - {exec: [cli, user", "}\n      - {exec: [cli, user", 1), "whose output first shows the copy restricted"},
		"restricts on a later step": {strings.Replace(strings.Replace(spec, read, strings.Replace(read, ", restricts: true", "", 1), 1),
			`[cli, user, create, "$(copy.id)"]}`, `[cli, user, create, "$(copy.id)"], restricts: true}`, 1), "whose output first shows the copy restricted"},
		"the state's own file when the list has no file of its own": {strings.Replace(strings.Replace(spec, "restricted: {from: acl.json, address: ip}}\n      inspect", "restricted: {items: acl, address: ip}}\n      inspect", 1),
			"stdout: {file: /work/acl.json}, restricts: true}", "stdout: {file: /work/ready.json}, restricts: true}", 1), ""},
		"restricts without a restriction the steps can show": {strings.Replace(spec, ", restricted: {from: acl.json, address: ip}}\n      inspect", "}\n      inspect", 1), "whose output first shows the copy restricted"},
	} {
		t.Run(name, func(t *testing.T) {
			got := validate(t, v, s, c.doc)
			if c.refused == "" && got != "" {
				t.Fatalf("refused: %s", got)
			}
			if c.refused != "" && !strings.Contains(got, c.refused) {
				t.Fatalf("got %q, want %q", got, c.refused)
			}
		})
	}
}
