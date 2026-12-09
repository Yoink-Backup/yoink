package cli

import (
	"encoding/json"
	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/api/apitest"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPositional(t *testing.T) {
	cases := []struct {
		args []string
		app  string
		rest []string
	}{
		{[]string{"shop/orders", "--cluster", "steel"}, "shop/orders", []string{"--cluster", "steel"}},
		{[]string{"--cluster", "steel", "shop/orders"}, "shop/orders", []string{"--cluster", "steel"}},
		{[]string{"--cluster=steel", "shop/orders", "--reason", "why"}, "shop/orders", []string{"--cluster=steel", "--reason", "why"}},
		{[]string{"--cluster", "steel"}, "", []string{"--cluster", "steel"}},
	}
	for _, c := range cases {
		app, rest := positional(c.args)
		if app != c.app || strings.Join(rest, " ") != strings.Join(c.rest, " ") {
			t.Fatalf("%v: app %q rest %v", c.args, app, rest)
		}
	}
}

func failConnect(context.Context, string, string, string) (*Connection, error) {
	return nil, errors.New("no cluster in tests")
}

func TestUsage(t *testing.T) {
	cases := []struct {
		args []string
		code int
		out  string
	}{
		{[]string{"backup", "--cluster", "steel"}, ExitUsage, "usage: yoink backup"},
		{[]string{"status", "idp", "--cluster", "steel"}, ExitUsage, "takes no data set"},
		{[]string{"status", "--cluster", "steel", "--registered"}, ExitUsage, "flag provided but not defined: -registered"},
		{[]string{"status", "--cluster", "steel"}, ExitFailed, "no cluster in tests"},
	}
	for _, c := range cases {
		var out, errOut bytes.Buffer
		code := Main(context.Background(), c.args, &out, &errOut, failConnect)
		if code != c.code || !strings.Contains(out.String()+errOut.String(), c.out) {
			t.Fatalf("%v: code %d, output %q", c.args, code, out.String()+errOut.String())
		}
	}
}

func TestKubeconfigPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("YOINK_KUBE_DIR", "")
	t.Setenv("HOME", dir)
	if KubeconfigPath("steel") != "" {
		t.Fatal("no directory, no path")
	}
	t.Setenv("YOINK_KUBE_DIR", dir)
	if KubeconfigPath("steel") != "" {
		t.Fatal("no file, no path")
	}
	if err := os.WriteFile(filepath.Join(dir, "steel.yaml"), []byte("apiVersion: v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if KubeconfigPath("steel") != filepath.Join(dir, "steel.yaml") {
		t.Fatal(KubeconfigPath("steel"))
	}
}

// restore takes only a point restore's options: the earlier engine's restore of a point in time, its switch, resume,
// abort, release and switch-back are gone, and so are their options, which are refused before the program connects.
func TestRestoreTakesAPointRestoresOptionsOnly(t *testing.T) {
	never := func(context.Context, string, string, string) (*Connection, error) {
		t.Fatal("connected")
		return nil, nil
	}
	point := []string{"restore", "ns/a", "--cluster", "steel", "--request-name", "r", "--point", "p"}
	for _, args := range [][]string{
		{"restore", "ns/a", "--cluster", "steel"},
		{"restore", "ns/a", "--cluster", "steel", "--mode", "drill"},
		{"restore", "ns/a", "--cluster", "steel", "--mode", "switch", "--request-name", "r", "--point", "p", "--reason", "x"},
		append(point, "--mode", "beside"),
		append(point, "--mode", "drill", "--at", "2026-11-24T00:00:00Z"),
		append(point, "--mode", "drill", "--resume"),
		append(point, "--mode", "drill", "--abort"),
		append(point, "--mode", "drill", "--release", "a_r20261124t000000z"),
		append(point, "--mode", "drill", "--switch-back"),
		append(point, "--mode", "drill", "--database", "x"),
		append(point, "--mode", "drill", "--checkout", "/tmp/provisioning"),
		append(point, "--mode", "drill", "--wait", "1m"),
		append(point, "--mode", "drill", "--pause", "1h"),
		{"restore", "ns/a", "ns/b", "--cluster", "steel", "--mode", "drill", "--request-name", "r"},
		{"backup", "ns/a", "--cluster", "steel", "--switch-back"},
		{"backup", "ns/a", "--cluster", "steel", "--mode", "drill"},
		{"backup", "ns/a", "--cluster", "steel", "--release", "a_r20261124t000000z"},
	} {
		var errOut bytes.Buffer
		if code := Main(context.Background(), args, &bytes.Buffer{}, &errOut, never); code != ExitUsage {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	reached := func(context.Context, string, string, string) (*Connection, error) { return nil, errors.New("reached") }
	var errOut bytes.Buffer
	if code := Main(context.Background(), append(point, "--mode", "drill"), &bytes.Buffer{}, &errOut, reached); code != ExitFailed || !strings.Contains(errOut.String(), "reached") {
		t.Errorf("a point restore test: exit %d %s", code, errOut.String())
	}
}

func TestThePlatformCommandsRefuseExtraArgumentsAndRestoreOptions(t *testing.T) {
	never := func(context.Context, string, string, string) (*Connection, error) {
		t.Fatal("connected")
		return nil, nil
	}
	for _, args := range [][]string{
		{"backup", "ns/a", "ns/b", "--cluster", "steel"},
		{"backup", "ns/a", "--cluster", "steel", "--at", "2026-11-24T00:00:00Z"},
		{"stop", "ns/run", "--cluster", "steel", "--at", "2026-11-24T00:00:00Z"},
		{"test", "ns/a", "--cluster", "steel", "--database", "x"},
		{"status", "--cluster", "steel", "--wait", "1m"},
		{"backup", "--cluster", "steel"},
	} {
		var errOut bytes.Buffer
		if code := Main(context.Background(), args, &bytes.Buffer{}, &errOut, never); code != ExitUsage {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

func TestPreviewRejectsMalformedPolicyBeforeConnecting(t *testing.T) {
	never := func(context.Context, string, string, string) (*Connection, error) {
		t.Fatal("connected with invalid input")
		return nil, nil
	}
	base := "apiVersion: backup.yoink-backup.org/v1alpha2\nkind: BackupEnrollmentPolicy\nmetadata: {name: proposed}\n"
	for _, body := range []string{base + "spec: {sujects: []}", base + "spec: {}\n---\n" + base + "spec: {}"} {
		path := filepath.Join(t.TempDir(), "policy.yaml")
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		var errOut bytes.Buffer
		if code := Main(t.Context(), []string{"preview-enrollment", "--cluster", "steel", "--policy", path}, &bytes.Buffer{}, &errOut, never); code != ExitUsage {
			t.Fatalf("malformed proposal: exit %d, %s", code, &errOut)
		}
	}
}

func TestRegisteredStatusUsesOnlyDataSetsAndRestores(t *testing.T) {
	o := apitest.DataSet("shop", "orders", map[string]any{
		"subjectRef":   map[string]any{"apiVersion": "example.org/v1", "kind": "Widget", "name": "orders"},
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "logical"},
	})
	o.SetGeneration(2)
	err := unstructured.SetNestedMap(o.Object, map[string]any{"observedGeneration": int64(2), "state": "Registered", "tier": "t2"}, "status", "enrollment")
	if err != nil {
		t.Fatal(err)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), apitest.ListKinds, o)
	connect := func(context.Context, string, string, string) (*Connection, error) {
		return &Connection{Dyn: dyn}, nil
	}
	var out, errs bytes.Buffer
	code := Main(t.Context(), []string{"status", "--cluster", "lab"}, &out, &errs, connect)
	var view struct {
		DataSets []struct {
			Name, Tier string
			Binding    struct{ State string }
		}
	}
	if code != 0 || json.Unmarshal(out.Bytes(), &view) != nil || len(view.DataSets) != 1 || view.DataSets[0].Binding.State != "Registered" || view.DataSets[0].Tier != "t2" {
		t.Fatalf("%d %s %s", code, out.String(), errs.String())
	}
	actions := dyn.Actions()
	if len(actions) != 2 || !actions[0].Matches("list", api.DataSets.Resource) || !actions[1].Matches("list", api.Restores.Resource) {
		t.Fatalf("%v", actions)
	}
	dyn.PrependReactor("list", api.Restores.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(api.Restores.GroupResource(), "", nil)
	})
	out.Reset()
	errs.Reset()
	code = Main(t.Context(), []string{"status", "--cluster", "lab"}, &out, &errs, connect)
	if code != ExitFailed || out.Len() != 0 {
		t.Fatalf("partial inventory after denied list: %d %s %s", code, &out, &errs)
	}

}

func TestNamespaceRegisteredStatusLimitsEveryList(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), apitest.ListKinds)
	connect := func(context.Context, string, string, string) (*Connection, error) {
		return &Connection{Dyn: dyn}, nil
	}
	var out, errs bytes.Buffer
	code := Main(t.Context(), []string{"status", "--namespace", "shop", "--cluster", "lab"}, &out, &errs, connect)
	if code != 0 || !strings.Contains(out.String(), `"namespace":"shop"`) || len(dyn.Actions()) != 2 {
		t.Fatalf("exit %d: %s; %s", code, errs.String(), out.String())
	}
	for _, action := range dyn.Actions() {
		if action.GetVerb() != "list" || action.GetNamespace() != "shop" {
			t.Errorf("unexpected %v action in %q", action.GetVerb(), action.GetNamespace())
		}
	}
}

func TestPointRestoreCreatesOneNamedGenericRequest(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	connect := func(context.Context, string, string, string) (*Connection, error) {
		return &Connection{Dyn: dyn}, nil
	}
	args := []string{"restore", "shop/orders.db", "--cluster", "lab", "--mode", "beside", "--point", "sealed-42", "--request-name", "inspect-order", "--reason", "a deleted row"}
	var out, errs bytes.Buffer
	if code := Main(t.Context(), args, &out, &errs, connect); code != ExitOK || !strings.Contains(out.String(), "shop/inspect-order") {
		t.Fatalf("%d %s %s", code, out.String(), errs.String())
	}
	actions := dyn.Actions()
	if len(actions) != 1 || actions[0].GetResource().Version != "v1alpha2" || !actions[0].Matches("create", "restores") {
		t.Fatalf("%v", actions)
	}
	obj := actions[0].(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
	for field, want := range map[string]string{"dataSetRef.name": "orders.db", "recoveryPointRef.id": "sealed-42", "mode": "beside"} {
		value, _, err := unstructured.NestedString(obj.Object, append([]string{"spec"}, strings.Split(field, ".")...)...)
		if err != nil || value != want {
			t.Fatalf("%s: %s %v", field, value, err)
		}
	}
	if code := Main(t.Context(), args, &out, &errs, connect); code != ExitFailed {
		t.Fatalf("retry must report existing request, exit %d", code)
	}
}

func TestADrillWithoutAPointNamesTheNewestPointItTests(t *testing.T) {
	newest := "sha256:" + strings.Repeat("2", 64)
	backup := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Backup",
		"metadata": map[string]any{"namespace": "shop", "name": "orders-1200"},
		"spec":     map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "schedule"},
		"status":   map[string]any{"phase": api.RunSucceeded, "point": map[string]any{"id": newest}}}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{api.Backups: "BackupList"}, backup)
	connect := func(context.Context, string, string, string) (*Connection, error) {
		return &Connection{Dyn: dyn}, nil
	}
	args := []string{"restore", "shop/orders", "--cluster", "lab", "--mode", "drill", "--request-name", "check"}
	var out, errs bytes.Buffer
	if code := Main(t.Context(), args, &out, &errs, connect); code != ExitOK || !strings.Contains(out.String(), "at recovery point "+newest) {
		t.Fatalf("%d %q %s", code, out.String(), errs.String())
	}
}

// Without a kubeconfig of the cluster's own, the program picks the context the environment's pattern names, else the
// context named like the cluster.
func TestDefaultContext(t *testing.T) {
	t.Setenv("YOINK_KUBE_CONTEXT", "")
	if got := DefaultContext("east"); got != "east" {
		t.Errorf("without a pattern: %q", got)
	}
	t.Setenv("YOINK_KUBE_CONTEXT", "corp-{cluster}-admin")
	if got := DefaultContext("east"); got != "corp-east-admin" {
		t.Errorf("by the pattern: %q", got)
	}
}

// kubeconfigFor writes a kubeconfig whose context ctx reaches server.
func kubeconfigFor(t *testing.T, server, ctx string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "east.yaml")
	config := "apiVersion: v1\nkind: Config\nclusters: [{name: east, cluster: {server: " + server + "}}]\n" +
		"users: [{name: person, user: {token: t}}]\ncontexts: [{name: " + ctx + ", context: {cluster: east, user: person}}]\ncurrent-context: " + ctx + "\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A connection signs in once and keeps the clients and the kubectl command that reach the cluster the way it did; a
// sign-in the cluster refuses is an error before any command asks it anything.
func TestAConnectionSignsInAndReachesTheClusterTheWayKubectlWould(t *testing.T) {
	var signedIn atomic.Bool
	signedIn.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/authentication.k8s.io/v1/selfsubjectreviews" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if !signedIn.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Unauthorized","code":401}`))
			return
		}
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectReview","apiVersion":"authentication.k8s.io/v1","status":{"userInfo":{"username":"oidc:person"}}}`))
	}))
	defer server.Close()
	t.Setenv("YOINK_KUBE_DIR", "")
	path := kubeconfigFor(t, server.URL, "east-admin")
	c, err := Cluster(t.Context(), "east", path, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Core == nil || c.Dyn == nil || c.Meta == nil || c.Now == nil || c.connectionFlags != " --kubeconfig "+path+" --context east-admin" {
		t.Fatalf("%+v", c)
	}
	signedIn.Store(false)
	if _, err := Cluster(t.Context(), "east", path, ""); err == nil || !strings.Contains(err.Error(), "sign in to cluster east") {
		t.Fatalf("a refused sign-in: %v", err)
	}
}

func TestAFailedRecoverPrintsCommandsForTheSelectedConnection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectReview","apiVersion":"authentication.k8s.io/v1","status":{"userInfo":{"username":"operator"}}}`))
	}))
	defer server.Close()
	// The printed rollback must reach the same cluster even when the kubeconfig's path and context contain spaces.
	const recoveryContext = "east recovery"
	recoveryPath := filepath.Join(t.TempDir(), "operator's config.yaml")
	if err := os.Rename(kubeconfigFor(t, server.URL, recoveryContext), recoveryPath); err != nil {
		t.Fatal(err)
	}
	failed := newRecoverCluster(t, api.Failed, "restore failed")
	connect := func(ctx context.Context, cluster, path, selected string) (*Connection, error) {
		env, err := Cluster(ctx, cluster, path, selected)
		if err == nil {
			env.Core, env.Dyn = failed.core, failed.dyn
		}
		return env, err
	}
	var out, errs bytes.Buffer
	args := append(recoverArgs, "--confirm", "shop/orders", "--kubeconfig", recoveryPath, "--context", recoveryContext)
	if code := Main(t.Context(), args, &out, &errs, connect); code != ExitFailed {
		t.Fatalf("exit %d: %s", code, &errs)
	}
	flags := " --kubeconfig '" + strings.ReplaceAll(recoveryPath, "'", `'\''`) + "' --context 'east recovery'"
	for _, prefix := range []string{"kubectl ", "yoink restore "} {
		var found bool
		for line := range strings.SplitSeq(errs.String(), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), prefix) && strings.Contains(line, flags) {
				found = true
			}
		}
		if !found {
			t.Errorf("%scommand lost the selected connection: %s", prefix, &errs)
		}
	}
}
