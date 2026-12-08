package chart

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/crdcheck"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// The test API server's binaries: a directory with kube-apiserver and etcd, as the envtest releases of controller-tools
// lay them out (KUBEBUILDER_ASSETS, the variable envtest reads).
const assetsVariable = "KUBEBUILDER_ASSETS"

var crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// TestARealAPIServerTakesEveryCRDAndTheChartsOwnObjects: a kube-apiserver of the supported version accepts every CRD
// the chart renders, its CEL rules within the server's cost budget, and then every object the chart renders of the
// program's API (the placement, the procedure catalog with the shipped procedures) against those CRDs' schemas and
// rules, as a dry run. A rule the server refuses ("estimated rule cost exceeds budget") or an object its schema refuses
// fails here, not in a cluster. Skipped without the binaries.
func TestARealAPIServerTakesEveryCRDAndTheChartsOwnObjects(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	objects := render(t, "-f", "../../procedures/postgres/values.yaml", "-f", "../../procedures/object-sets/values.yaml",
		"procedureCatalog.sharedRuntimes.postgres-17.image.digest=sha256:"+strings.Repeat("3", 64),
		"procedureCatalog.sharedRuntimes.postgres-17-server.image.digest=sha256:"+strings.Repeat("3", 64),
		"procedureCatalog.sharedRuntimes.object-store-server.image.digest=sha256:"+strings.Repeat("4", 64))
	client := apiServer(t, assets)
	ctx := t.Context()

	var crds, own []object
	for _, o := range objects {
		switch {
		case o["kind"] == "CustomResourceDefinition":
			crds = append(crds, o)
		case strings.HasPrefix(fmt.Sprint(o["apiVersion"]), api.Group+"/"):
			own = append(own, o)
		}
	}
	if len(crds) == 0 || len(own) == 0 {
		t.Fatalf("%d CRDs and %d objects of the program's API rendered", len(crds), len(own))
	}
	plurals := map[string]string{}
	for _, crd := range crds {
		name := dig(crd, "metadata", "name").(string)
		if _, err := client.Resource(crdResource).Create(ctx, &unstructured.Unstructured{Object: crd}, metav1.CreateOptions{}); err != nil {
			t.Errorf("the API server refuses CRD %s: %v", name, err)
			continue
		}
		plurals[dig(crd, "spec", "names", "kind").(string)] = dig(crd, "spec", "names", "plural").(string)
		established(t, client, name)
	}
	if t.Failed() {
		t.FailNow()
	}
	// the API server serves the schemas as generated, so the coordinator's check at start is quiet with them
	if r, err := crdcheck.Check(ctx, client, os.DirFS(chartDir+"/files/crds")); err != nil || len(r.Missing) != 0 || len(r.Differing) != 0 {
		t.Errorf("the coordinator's check of the served CRDs: missing %v, differing %v, %v", r.Missing, r.Differing, err)
	}
	for _, o := range own {
		kind, name := o["kind"].(string), dig(o, "metadata", "name")
		gvr := schema.FromAPIVersionAndKind(o["apiVersion"].(string), kind).GroupVersion().WithResource(plurals[kind])
		var resource dynamic.ResourceInterface = client.Resource(gvr)
		if ns, _ := dig(o, "metadata", "namespace").(string); ns != "" {
			resource = client.Resource(gvr).Namespace(ns)
		}
		if _, err := resource.Create(ctx, &unstructured.Unstructured{Object: o}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
			t.Errorf("the API server refuses %s %v: %v", kind, name, err)
		}
	}
	backendRules(t, client, plurals["BackupStore"])
	unverifiedBackends(t, client, objects, plurals["BackupStore"])
	documentedTier(t, client, plurals)
}

// documentedTier: the reference's example of a tier across three backends is objects the API server takes.
func documentedTier(t *testing.T, client dynamic.Interface, plurals map[string]string) {
	t.Helper()
	raw, err := os.ReadFile("../../docs/reference/store-backends.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(raw), "## A tier across three backends")
	_, block, _ := strings.Cut(section, "```yaml\n")
	block, _, _ = strings.Cut(block, "```")
	docs := strings.Split(block, "\n---\n")
	if len(docs) < 8 {
		t.Fatalf("the example holds %d objects", len(docs))
	}
	for _, doc := range docs {
		var o map[string]any
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("%v in\n%s", err, doc)
		}
		kind, _ := o["kind"].(string)
		gvr := schema.FromAPIVersionAndKind(o["apiVersion"].(string), kind).GroupVersion().WithResource(plurals[kind])
		if _, err := client.Resource(gvr).Create(t.Context(), &unstructured.Unstructured{Object: o}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
			t.Errorf("the API server refuses the documented %s %v: %v", kind, dig(o, "metadata", "name"), err)
		}
	}
}

// warnings records the API server's warnings to the tests' client.
var warnings struct {
	sync.Mutex
	texts []string
}

type warningRecorder struct{}

func (warningRecorder) HandleWarningHeader(_ int, _ string, text string) {
	warnings.Lock()
	defer warnings.Unlock()
	warnings.texts = append(warnings.texts, text)
}

// unverifiedBackends: the chart's policy warns of an s3 store at a host of storageCatalog.unverifiedBackends and takes
// it all the same; a store elsewhere draws no warning.
func unverifiedBackends(t *testing.T, client dynamic.Interface, objects []object, plural string) {
	t.Helper()
	policies := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}
	bindings := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}
	for _, o := range objects {
		if dig(o, "metadata", "name") != "yoink-unverified-backends" {
			continue
		}
		gvr := policies
		if o["kind"] == "ValidatingAdmissionPolicyBinding" {
			gvr = bindings
		}
		if _, err := client.Resource(gvr).Create(t.Context(), &unstructured.Unstructured{Object: o}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("the API server refuses %s: %v", o["kind"], err)
		}
	}
	stores := client.Resource(schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: plural})
	store := func(endpoint string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.Group + "/v1alpha2", "kind": "BackupStore", "metadata": map[string]any{"name": "unverified"},
			"spec": map[string]any{
				"backend": map[string]any{"driver": "s3", "endpoint": endpoint, "region": "region-a", "provisionedBucketRef": "b"},
				"access":  map[string]any{"writerBindingRef": "w", "verifierBindingRef": "v", "restoreBindingRef": "r"},
				"immutability": map[string]any{"mechanism": "s3ObjectLock", "versioning": "Enabled", "mode": "COMPLIANCE",
					"bucketDefault": map[string]any{"days": int64(30)}, "legalHold": "OFF", "verify": "EveryObjectVersion"},
				"disposal": map[string]any{"authority": "providerLifecycle", "afterLockExpiry": true},
			},
		}}
	}
	warned := func(endpoint string) bool {
		warnings.Lock()
		warnings.texts = nil
		warnings.Unlock()
		if _, err := stores.Create(t.Context(), store(endpoint), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
			t.Fatalf("%s: refused: %v", endpoint, err)
		}
		warnings.Lock()
		defer warnings.Unlock()
		return slices.ContainsFunc(warnings.texts, func(s string) bool { return strings.Contains(s, "is not verified") })
	}
	// the API server takes a new policy into effect within seconds
	deadline := time.Now().Add(30 * time.Second)
	for !warned("https://s3.region-a.backblazeb2.com") {
		if time.Now().After(deadline) {
			t.Fatal("a store at an unverified backend drew no warning")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if warned("https://s3.region-a.example.com") {
		t.Error("a store at another backend drew the warning")
	}
}

// backendRules: a BackupStore's backend settings must fit its driver, which the CRD's rules hold at admission.
func backendRules(t *testing.T, client dynamic.Interface, plural string) {
	t.Helper()
	stores := client.Resource(schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: plural})
	store := func(backend map[string]any, mechanism string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.Group + "/v1alpha2", "kind": "BackupStore", "metadata": map[string]any{"name": "rules"},
			"spec": map[string]any{
				"backend": backend,
				"access":  map[string]any{"writerBindingRef": "w", "verifierBindingRef": "v", "restoreBindingRef": "r"},
				"immutability": map[string]any{"mechanism": mechanism, "versioning": "Enabled", "mode": "COMPLIANCE",
					"bucketDefault": map[string]any{"days": int64(30)}, "legalHold": "OFF", "verify": "EveryObjectVersion"},
				"disposal": map[string]any{"authority": "providerLifecycle", "afterLockExpiry": true},
			},
		}}
	}
	s3 := map[string]any{"driver": "s3", "endpoint": "https://s3.example.com", "region": "region-a", "provisionedBucketRef": "b"}
	azure := map[string]any{"driver": "azureBlob", "endpoint": "https://account.blob.example.com", "provisionedBucketRef": "c"}
	gcs := map[string]any{"driver": "gcs", "endpoint": "https://storage.example.com", "provisionedBucketRef": "g"}
	with := func(m map[string]any, k string, v any) map[string]any {
		out := map[string]any{}
		for key, value := range m {
			out[key] = value
		}
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
		return out
	}
	for name, c := range map[string]struct {
		backend   map[string]any
		mechanism string
		refused   string
	}{
		"s3":                        {s3, "s3ObjectLock", ""},
		"azure with an identity":    {azure, "azureVersionImmutability", ""},
		"azure with an account key": {with(azure, "credential", "accountKey"), "azureVersionImmutability", ""},
		"s3 without a region":       {with(s3, "region", nil), "s3ObjectLock", "signs for a region"},
		"s3 with an account key":    {with(s3, "credential", "accountKey"), "s3ObjectLock", "Only the azureBlob driver takes an account key"},
		"azure with addressing":     {with(azure, "addressing", "path"), "azureVersionImmutability", "Only the s3 driver has an addressing style"},
		"azure with a region":       {with(azure, "region", "region-a"), "azureVersionImmutability", "Only the s3 driver takes a region"},
		"gcs with a region":         {with(gcs, "region", "region-a"), "gcsObjectRetention", "Only the s3 driver takes a region"},
		"azure with s3's lock":      {azure, "s3ObjectLock", "must be the driver's"},
		"s3 with azure's lock":      {s3, "azureVersionImmutability", "must be the driver's"},
		"gcs":                       {gcs, "gcsObjectRetention", ""},
		"gcs with s3's lock":        {gcs, "s3ObjectLock", "must be the driver's"},
		"gcs with an account key":   {with(gcs, "credential", "accountKey"), "gcsObjectRetention", "Only the azureBlob driver takes an account key"},
	} {
		_, err := stores.Create(t.Context(), store(c.backend, c.mechanism), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		switch {
		case c.refused == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case c.refused != "" && (err == nil || !strings.Contains(err.Error(), c.refused)):
			t.Errorf("%s: %v, want a refusal naming %q", name, err, c.refused)
		}
	}
}

// established waits until the API server serves a CRD.
func established(t *testing.T, client dynamic.Interface, name string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		crd, err := client.Resource(crdResource).Get(t.Context(), name, metav1.GetOptions{})
		if err == nil {
			conditions, _, _ := unstructured.NestedSlice(crd.Object, "status", "conditions")
			for _, c := range conditions {
				if m, _ := c.(map[string]any); m["type"] == "Established" && m["status"] == "True" {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("CRD %s is not established", name)
}

// apiServer starts etcd and kube-apiserver from assets for the test, with one static token of system:masters, and
// returns a client of it; both stop when the test ends.
func apiServer(t *testing.T, assets string) dynamic.Interface {
	t.Helper()
	client, err := dynamic.NewForConfig(apiServerConfig(t, assets))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// apiServerConfig starts the test API server and returns an administrator's client configuration of it.
func apiServerConfig(t *testing.T, assets string) *rest.Config {
	t.Helper()
	return startAPIServer(t, assets, freePort)
}

// portAttempts is how often startAPIServer picks new ports when a server finds one of its ports taken.
const portAttempts = 5

// startAPIServer starts etcd and kube-apiserver on ports the function picks. A port picked free can be taken before its
// server binds it, by another test's server or by an outgoing connection, whose local ports come from the same range:
// when a server exits on a port in use, it starts both again on new ports.
func startAPIServer(t *testing.T, assets string, port func(*testing.T) int) *rest.Config {
	t.Helper()
	for attempt := 1; ; attempt++ {
		config, servers, err := tryAPIServer(t, assets, port)
		if err == nil {
			return config
		}
		for _, s := range servers {
			s.stop()
		}
		if !errors.Is(err, errPortInUse) || attempt == portAttempts {
			t.Fatalf("the API server did not start (attempt %d): %v", attempt, err)
		}
		t.Logf("attempt %d: %v; again on new ports", attempt, err)
	}
}

// errPortInUse is a server's exit because a port it was to listen on was in use.
var errPortInUse = errors.New("a port was in use")

// tryAPIServer starts etcd and kube-apiserver once and waits until the API server is ready.
func tryAPIServer(t *testing.T, assets string, port func(*testing.T) int) (*rest.Config, []*server, error) {
	t.Helper()
	dir := t.TempDir()
	etcdClient, etcdPeer, secure := port(t), port(t), port(t)
	etcd := start(t, filepath.Join(assets, "etcd"), "--data-dir", filepath.Join(dir, "etcd"),
		"--listen-client-urls", fmt.Sprintf("http://127.0.0.1:%d", etcdClient),
		"--advertise-client-urls", fmt.Sprintf("http://127.0.0.1:%d", etcdClient),
		"--listen-peer-urls", fmt.Sprintf("http://127.0.0.1:%d", etcdPeer),
		"--initial-advertise-peer-urls", fmt.Sprintf("http://127.0.0.1:%d", etcdPeer),
		"--initial-cluster", fmt.Sprintf("default=http://127.0.0.1:%d", etcdPeer))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "sa.key")
	write(t, keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	const token = "chart-test"
	tokens := filepath.Join(dir, "tokens.csv")
	write(t, tokens, []byte(token+",admin,admin,system:masters\n"))
	apiServer := start(t, filepath.Join(assets, "kube-apiserver"),
		"--etcd-servers", fmt.Sprintf("http://127.0.0.1:%d", etcdClient),
		"--bind-address", "127.0.0.1", "--advertise-address", "127.0.0.1", "--secure-port", fmt.Sprint(secure),
		"--cert-dir", filepath.Join(dir, "certs"), "--token-auth-file", tokens, "--authorization-mode", "RBAC",
		"--service-account-issuer", "https://kubernetes.default.svc", "--service-account-key-file", keyFile,
		"--service-account-signing-key-file", keyFile, "--service-cluster-ip-range", "192.0.2.0/24",
		"--disable-admission-plugins", "ServiceAccount", "--endpoint-reconciler-type", "none")
	config := &rest.Config{Host: fmt.Sprintf("https://127.0.0.1:%d", secure), BearerToken: token,
		TLSClientConfig: rest.TLSClientConfig{Insecure: true}, WarningHandler: warningRecorder{}}
	servers := []*server{etcd, apiServer}
	return config, servers, ready(t, config.Host, token, servers...)
}

// server is a process start runs.
type server struct {
	name   string
	log    string
	exited chan struct{} // closed when the process ended
	stop   func()        // ends the process and waits for it; the test's end calls it too
}

// start runs a server for the test's duration; its output goes to the test's log only when the test fails.
func start(t *testing.T, binary string, args ...string) *server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, binary, args...)
	log, err := os.Create(filepath.Join(t.TempDir(), filepath.Base(binary)+".log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatalf("%s: %v", binary, err)
	}
	s := &server{name: filepath.Base(binary), log: log.Name(), exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(s.exited) }()
	s.stop = func() { cancel(); <-s.exited }
	t.Cleanup(func() {
		s.stop()
		if t.Failed() {
			out, _ := os.ReadFile(s.log)
			t.Logf("%s:\n%s", s.name, tail(string(out), 4000))
		}
	})
	return s
}

// ready waits until the API server answers /readyz; errPortInUse when one of the servers exited on a port in use.
func ready(t *testing.T, host, token string, servers ...*server) error {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // the test's own server, on loopback
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range servers {
			select {
			case <-s.exited:
				out, _ := os.ReadFile(s.log)
				if strings.Contains(string(out), "address already in use") {
					return fmt.Errorf("%s exited: %w", s.name, errPortInUse)
				}
				return fmt.Errorf("%s exited:\n%s", s.name, tail(string(out), 4000))
			default:
			}
		}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, host+"/readyz", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("the API server did not become ready within a minute")
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// TestARestoreBesideOrIntoNeedsAReasonAndARequester: the Restore CRD itself refuses a new restore beside the live data
// or into another store without the person's reason (blank counts as none) or without the requester admission records,
// whoever creates it and whether or not admission runs; a drill needs no reason. Skipped without the binaries.
func TestARestoreBesideOrIntoNeedsAReasonAndARequester(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	crd := named(t, render(t), "CustomResourceDefinition", "restores."+api.Group)
	client := apiServer(t, assets)
	ctx := t.Context()
	if _, err := client.Resource(crdResource).Create(ctx, &unstructured.Unstructured{Object: crd}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the API server refuses the Restore CRD: %v", err)
	}
	established(t, client, "restores."+api.Group)
	authorization := func(requestedBy string) map[string]any {
		return map[string]any{"cluster": "region-a", "dataSetGeneration": int64(1), "dataSetUID": "uid-1",
			"requestedBy": requestedBy, "subjectUID": "uid-2"}
	}
	restore := func(mode, reason string, auth map[string]any) map[string]any {
		spec := map[string]any{"dataSetRef": map[string]any{"name": "db"}, "mode": mode}
		if mode == "into" {
			spec["target"] = map[string]any{"apiVersion": "example.com/v1", "kind": "Database", "name": "other"}
		} else {
			spec["recoveryPointRef"] = map[string]any{"id": "p1"}
		}
		if reason != "" {
			spec["reason"] = reason
		}
		if auth != nil {
			spec["authorization"] = auth
		}
		return map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore",
			"metadata": map[string]any{"name": "r", "namespace": "default"}, "spec": spec}
	}
	restores := client.Resource(schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "restores"}).Namespace("default")
	for _, c := range []struct {
		name   string
		object map[string]any
		ok     bool
	}{
		{"a drill without a reason", restore("drill", "", authorization("alice")), true},
		{"a restore beside with a reason", restore("beside", "the table was dropped", authorization("alice")), true},
		{"an into with a reason", restore("into", "move to the new store", authorization("alice")), true},
		{"a restore beside without a reason", restore("beside", "", authorization("alice")), false},
		{"a restore beside with a blank reason", restore("beside", "  \t", authorization("alice")), false},
		{"an into without a reason", restore("into", "", authorization("alice")), false},
		{"a restore beside without a requester", restore("beside", "the table was dropped", nil), false},
		{"an into with an empty requester", restore("into", "move to the new store", authorization("")), false},
	} {
		_, err := restores.Create(ctx, &unstructured.Unstructured{Object: c.object}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if c.ok && err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}

// TestASeededDirectoryIsOneOfTheStepsWritableDirectories: a procedure step's seedFromImage names only directories of
// its own writablePaths, which the BackupProcedure CRD itself holds. Skipped without the binaries.
func TestASeededDirectoryIsOneOfTheStepsWritableDirectories(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	crd := named(t, render(t), "CustomResourceDefinition", "backupprocedures."+api.Group)
	client := apiServer(t, assets)
	ctx := t.Context()
	if _, err := client.Resource(crdResource).Create(ctx, &unstructured.Unstructured{Object: crd}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the API server refuses the BackupProcedure CRD: %v", err)
	}
	established(t, client, "backupprocedures."+api.Group)
	procedure := func(writable, seeded []any) map[string]any {
		step := map[string]any{"exec": []any{"dump"}, "writablePaths": writable}
		if seeded != nil {
			step["seedFromImage"] = seeded
		}
		check := []any{map[string]any{"exec": []any{"check"}}}
		return map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "BackupProcedure",
			"metadata": map[string]any{"name": "p", "namespace": "default"},
			"spec": map[string]any{
				"subjectTypes": []any{map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}},
				"runtimeRef":   map[string]any{"kind": "BackupRuntime", "name": "tools"}, "targetProfileRef": "target",
				"artifacts": map[string]any{"dump": map[string]any{"type": "file", "path": "/point/dump"}},
				"actions":   map[string]any{"capture": []any{step}, "restore": check, "verify": check},
			}}
	}
	procedures := client.Resource(schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "backupprocedures"}).Namespace("default")
	for _, c := range []struct {
		name   string
		object map[string]any
		ok     bool
	}{
		{"a seeded writable directory", procedure([]any{"/srv/config", "/home/app"}, []any{"/srv/config"}), true},
		{"no seed", procedure([]any{"/srv/config"}, nil), true},
		{"a seed that is no writable directory", procedure([]any{"/home/app"}, []any{"/srv/config"}), false},
	} {
		_, err := procedures.Create(ctx, &unstructured.Unstructured{Object: c.object}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if c.ok && err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}

// TestAProcedureThatRestoresBesideDeclaresTheIntoStepsThatWriteIntoItsNewStore: a procedure's beside names fields below
// the subject's spec alone and comes with the into steps and into bindings that write into the new store, which the
// BackupProcedure CRD itself holds. Skipped without the binaries.
func TestAProcedureThatRestoresBesideDeclaresTheIntoStepsThatWriteIntoItsNewStore(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	crd := named(t, render(t), "CustomResourceDefinition", "backupprocedures."+api.Group)
	client := apiServer(t, assets)
	ctx := t.Context()
	if _, err := client.Resource(crdResource).Create(ctx, &unstructured.Unstructured{Object: crd}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the API server refuses the BackupProcedure CRD: %v", err)
	}
	established(t, client, "backupprocedures."+api.Group)
	procedure := func(beside any, into bool) map[string]any {
		check := []any{map[string]any{"exec": []any{"check"}}}
		actions := map[string]any{"capture": []any{map[string]any{"exec": []any{"dump"}}}, "restore": check, "verify": check}
		spec := map[string]any{
			"subjectTypes": []any{map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}},
			"runtimeRef":   map[string]any{"kind": "BackupRuntime", "name": "tools"}, "targetProfileRef": "target",
			"artifacts": map[string]any{"dump": map[string]any{"type": "file", "path": "/point/dump"}},
			"actions":   actions, "beside": beside,
		}
		if into {
			actions["into"] = []any{map[string]any{"bind": "writer", "exec": []any{"load"}}}
			spec["intoBindings"] = map[string]any{"writer": map[string]any{"from": "target", "grantRef": "owner", "configRef": "env"}}
		}
		return map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "BackupProcedure", "metadata": map[string]any{"name": "p", "namespace": "default"}, "spec": spec}
	}
	store := func(copy ...any) map[string]any { return map[string]any{"store": map[string]any{"copy": copy}} }
	procedures := client.Resource(schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "backupprocedures"}).Namespace("default")
	for _, c := range []struct {
		name   string
		object map[string]any
		ok     bool
	}{
		{"a new store copying spec fields", procedure(store("spec.instanceRef", "spec.size"), true), true},
		{"a new store copying nothing", procedure(map[string]any{"store": map[string]any{}}, true), true},
		{"without into steps", procedure(store("spec.size"), false), false},
		{"copying a field outside spec", procedure(store("metadata.labels"), true), false},
		{"copying the whole spec", procedure(store("spec"), true), false},
		{"the earlier word", procedure("allowed", true), false},
	} {
		_, err := procedures.Create(ctx, &unstructured.Unstructured{Object: c.object}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if c.ok && err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}

// TestAMaterializeStepSamplesOrWritesTheChosenKeys: a materialize step writes a sample or the keys an earlier step
// chose, never both, reads that choice from /work, and names how often a restore test reads back each copy as a
// duration, which the BackupProcedure CRD itself holds. Skipped without the binaries.
func TestAMaterializeStepSamplesOrWritesTheChosenKeys(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	crd := named(t, render(t), "CustomResourceDefinition", "backupprocedures."+api.Group)
	client := apiServer(t, assets)
	ctx := t.Context()
	if _, err := client.Resource(crdResource).Create(ctx, &unstructured.Unstructured{Object: crd}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the API server refuses the BackupProcedure CRD: %v", err)
	}
	established(t, client, "backupprocedures."+api.Group)
	procedure := func(materialize map[string]any) map[string]any {
		m := map[string]any{"artifact": "blobs", "destination": "target.bucket", "preserveObjectKeys": true}
		for k, v := range materialize {
			m[k] = v
		}
		return map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "BackupProcedure",
			"metadata": map[string]any{"name": "p", "namespace": "default"},
			"spec": map[string]any{
				"subjectTypes": []any{map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}},
				"inputTypes":   map[string]any{"bucket": map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}},
				"runtimeRef":   map[string]any{"kind": "BackupRuntime", "name": "tools"}, "targetProfileRef": "target",
				"artifacts": map[string]any{"blobs": map[string]any{"type": "versionedObjectSet", "inventory": "/point/objects.json", "source": "bucket"}},
				"actions": map[string]any{
					"capture": []any{map[string]any{"exec": []any{"list"}}},
					"restore": []any{map[string]any{"exec": []any{"choose"}}, map[string]any{"materialize": m}},
					"verify":  []any{map[string]any{"exec": []any{"check"}}},
				},
			}}
	}
	procedures := client.Resource(schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "backupprocedures"}).Namespace("default")
	for _, c := range []struct {
		name   string
		object map[string]any
		ok     bool
	}{
		{"chosen keys", procedure(map[string]any{"keysFrom": "/work/chosen.json", "verifyWithin": "720h"}), true},
		{"a sample", procedure(map[string]any{"sample": map[string]any{"maxObjects": int64(10)}}), true},
		{"a sample and chosen keys", procedure(map[string]any{"keysFrom": "/work/chosen.json", "sample": map[string]any{"maxObjects": int64(10)}}), false},
		{"chosen keys outside /work", procedure(map[string]any{"keysFrom": "/point/objects.json"}), false},
		{"verifyWithin that is no duration", procedure(map[string]any{"verifyWithin": "a month"}), false},
	} {
		_, err := procedures.Create(ctx, &unstructured.Unstructured{Object: c.object}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if c.ok && err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}

// A port the test picked free can be taken before the server binds it: by another test's server or by any process's
// outgoing connection, whose local ports come from the same range. The server starts anyway. (main's pipeline once
// failed with kube-apiserver's "bind: address already in use".)
func TestTheAPIServerStartsWhenAnotherTakesItsPortFirst(t *testing.T) {
	assets := os.Getenv(assetsVariable)
	if assets == "" {
		t.Skip(assetsVariable + " names no directory with kube-apiserver and etcd")
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	picks := 0
	port := func(t *testing.T) int {
		picks++
		if picks == 3 { // the API server's
			return taken.Addr().(*net.TCPAddr).Port
		}
		return freePort(t)
	}
	config := startAPIServer(t, assets, port)
	if want := fmt.Sprintf("https://127.0.0.1:%d", taken.Addr().(*net.TCPAddr).Port); config.Host == want {
		t.Fatalf("the API server serves on the taken port %s", want)
	}
}
