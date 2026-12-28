package cli_test

import (
	"bytes"
	"context"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/cli"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
)

var point = "sha256:" + strings.Repeat("a", 64)

var now = time.Date(2026, 11, 25, 4, 0, 0, 0, time.UTC)

// cluster is a cluster with one recovery point of shop/orders and a plan with the preservation class long.
func cluster(t *testing.T) *dynfake.FakeDynamicClient {
	t.Helper()
	spec := placementtest.Pair()
	spec.Sites["region-b"]["keep"] = placementtest.Store{Bucket: "b-keep", Days: 3650}
	pair := spec.Plans["pair"]
	pair.Preservation = []placementtest.Preservation{{Name: "long", Site: "region-b", Class: "keep"}}
	spec.Plans["pair"] = pair
	objects := []kruntime.Object{&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": archive.GroupVersion.String(), "kind": "RecoveryPoint",
		"metadata": map[string]any{"name": "orders.20261124t040000z", "namespace": "shop"},
		"spec": map[string]any{"dataSet": map[string]any{"name": "orders"}, "id": point, "run": "20261124t040000z", "tier": "t2",
			"copies": []any{map[string]any{"size": map[string]any{"storedBytes": int64(3 << 30)}}}},
	}}}
	for _, u := range placementtest.Objects(spec) {
		objects = append(objects, &u)
	}
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		api.BackupTiers: "BackupTierList", api.BackupPlans: "BackupPlanList", api.BackupSites: "BackupSiteList",
		api.BackupStores: "BackupStoreList", api.RetentionStrategies: "RetentionStrategyList",
		api.Preservations: "PreservationList", archive.RecoveryPoints: "RecoveryPointList",
	}, objects...)
}

func preserve(t *testing.T, client *dynfake.FakeDynamicClient, args ...string) (code int, out string) {
	t.Helper()
	var buf bytes.Buffer
	connect := func(context.Context, string, string, string) (*cli.Connection, error) {
		return &cli.Connection{Core: kubefake.NewClientset(), Dyn: client, Now: func() time.Time { return now }}, nil
	}
	code = cli.Main(context.Background(), append([]string{"preserve", "shop/orders", "--cluster", "steel"}, args...), &buf, &buf, connect)
	return code, buf.String()
}

func made(t *testing.T, client *dynfake.FakeDynamicClient) []unstructured.Unstructured {
	t.Helper()
	l, err := client.Resource(api.Preservations).Namespace("shop").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l.Items
}

// A preservation cannot be undone: the command says what it costs and creates nothing until the data set is confirmed.
func TestPreserveCreatesNothingWithoutConfirm(t *testing.T) {
	client := cluster(t)
	for _, confirm := range [][]string{nil, {"--confirm", "shop/other"}} {
		code, out := preserve(t, client, append([]string{"--point", point, "--reason", "incident 7"}, confirm...)...)
		if code != cli.ExitUsage || len(made(t, client)) != 0 {
			t.Fatalf("%d %s: %v", code, out, made(t, client))
		}
		for _, want := range []string{"3.0 GiB", "3650 days", "2036-11-22", "cannot be undone", "unencrypted", "personal data", "--confirm shop/orders", "class long"} {
			if !strings.Contains(out, want) {
				t.Errorf("no %q in %s", want, out)
			}
		}
	}
}

func TestPreserveAsksOnceUnlessAnotherIsWanted(t *testing.T) {
	client := cluster(t)
	args := []string{"--point", point, "--reason", "incident 7", "--confirm", "shop/orders"}
	if code, out := preserve(t, client, args...); code != cli.ExitOK {
		t.Fatalf("%d %s", code, out)
	}
	got := made(t, client)
	if len(got) != 1 {
		t.Fatalf("%v", got)
	}
	spec, _, _ := unstructured.NestedMap(got[0].Object, "spec")
	if spec["point"] != point || spec["class"] != "long" || spec["reason"] != "incident 7" || spec["requestedBy"] != nil {
		t.Fatalf("%v", spec)
	}
	for _, phase := range []string{"", api.PreservationCopying, api.PreservationPreserved} {
		if err := unstructured.SetNestedField(got[0].Object, phase, "status", "phase"); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Resource(api.Preservations).Namespace("shop").Update(context.Background(), &got[0], metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if code, out := preserve(t, client, args...); code != cli.ExitFailed || !strings.Contains(out, "--another") || len(made(t, client)) != 1 {
			t.Fatalf("%q: %d %s", phase, code, out)
		}
	}
	if code, out := preserve(t, client, append(args, "--another")...); code != cli.ExitOK || len(made(t, client)) != 2 {
		t.Fatalf("%d %s", code, out)
	}
}

func TestPreserveNeedsAReasonAPointAndADeclaredClass(t *testing.T) {
	client := cluster(t)
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no reason":     {[]string{"--point", point}, "--reason"},
		"a long reason": {[]string{"--point", point, "--reason", strings.Repeat("x", 257)}, "256"},
		"no point":      {[]string{"--reason", "r"}, "--point"},
		"unknown point": {[]string{"--point", "sha256:" + strings.Repeat("b", 64), "--reason", "r"}, "no recovery point"},
		"unknown class": {[]string{"--point", point, "--reason", "r", "--class", "other"}, "long"},
	} {
		if code, out := preserve(t, client, append(c.args, "--confirm", "shop/orders")...); code == cli.ExitOK || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	if len(made(t, client)) != 0 {
		t.Fatalf("%v", made(t, client))
	}
}

// preserverRights are the rights ClusterRole yoink-point-preserver grants, as the chart renders it.
func preserverRights(t *testing.T) map[string]bool {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	const chart = "../../deploy/charts/yoink"
	out, err := exec.Command(helm, "template", "yoink", chart, "--kube-version", "1.37.0", "-f", chart+"/ci/example-values.yaml",
		"--show-only", "templates/preservations.yaml",
		"--set", "storageCatalog.plans.two-sites.preservation[0].name=long",
		"--set", "storageCatalog.plans.two-sites.preservation[0].siteRef=site-b",
		"--set", "storageCatalog.plans.two-sites.preservation[0].storeClass=records").Output()
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	rights := map[string]bool{}
	for _, doc := range strings.Split(string(out), "\n---") {
		var role struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Rules []struct {
				APIGroups []string `json:"apiGroups"`
				Resources []string `json:"resources"`
				Verbs     []string `json:"verbs"`
			} `json:"rules"`
		}
		if err := yaml.Unmarshal([]byte(doc), &role); err != nil {
			t.Fatal(err)
		}
		if role.Kind != "ClusterRole" || role.Metadata.Name != "yoink-point-preserver" {
			continue
		}
		for _, rule := range role.Rules {
			for _, group := range rule.APIGroups {
				for _, resource := range rule.Resources {
					for _, verb := range rule.Verbs {
						rights[verb+" "+resource+"."+group] = true
					}
				}
			}
		}
	}
	return rights
}

// The chart's preserver role grants what the command asks the API server for, so that it prints the class and the end
// date, and beyond that only what a person reads with kubectl (docs/how-to/preserve-a-point.md).
func TestThePreserverRoleGrantsWhatPreserveReads(t *testing.T) {
	rights := preserverRights(t)
	client := cluster(t)
	code, out := preserve(t, client, "--point", point, "--reason", "incident 7", "--confirm", "shop/orders")
	if code != cli.ExitOK || !strings.Contains(out, "until about") {
		t.Fatalf("%d %s", code, out)
	}
	want := map[string]bool{}
	for _, a := range client.Actions() {
		want[a.GetVerb()+" "+a.GetResource().Resource+"."+a.GetResource().Group] = true
	}
	for _, kubectl := range []string{
		"get preservations", "list preservations", "watch preservations", "get datasets", "list datasets",
	} {
		want[kubectl+"."+api.Group] = true
	}
	for _, kubectl := range []string{"get recoverypoints", "list recoverypoints"} {
		want[kubectl+"."+archive.GroupVersion.Group] = true
	}
	if !maps.Equal(rights, want) {
		t.Errorf("the role grants %q, want %q", slices.Sorted(maps.Keys(rights)), slices.Sorted(maps.Keys(want)))
	}
}
