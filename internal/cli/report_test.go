package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/api/apitest"
	"github.com/Yoink-Backup/yoink/internal/archive"
)

var reportKinds = map[schema.GroupVersionResource]string{
	api.DataSets: "DataSetList", api.Restores: "RestoreList", api.BackupTiers: "BackupTierList", api.BackupPlans: "BackupPlanList",
	api.BackupSites: "BackupSiteList", api.BackupStores: "BackupStoreList", api.RetentionStrategies: "RetentionStrategyList",
	archive.RecoveryPoints: "RecoveryPointList",
}

type response struct {
	body []byte
	err  error
}

func (r response) DoRaw(context.Context) ([]byte, error) { return r.body, r.err }
func (r response) Stream(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(r.body)), r.err
}

func reportCluster(findings response) (*dynamicfake.FakeDynamicClient, *kubefake.Clientset, Connect) {
	set := apitest.DataSet("shop", "orders", map[string]any{
		"subjectRef":   map[string]any{"apiVersion": "example.org/v1", "kind": "Widget", "name": "orders"},
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "logical"},
	})
	set.Object["status"] = map[string]any{"enrollment": map[string]any{"observedGeneration": int64(1), "state": "Refused"}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), reportKinds, set)
	core := kubefake.NewClientset()
	core.PrependProxyReactor("services", func(k8stesting.Action) (bool, rest.ResponseWrapper, error) { return true, findings, nil })
	connect := func(context.Context, string, string, string) (*Connection, error) {
		return &Connection{Core: core, Dyn: dyn, Now: func() time.Time { return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) }}, nil
	}
	return dyn, core, connect
}

func TestReportReadsOnlyAndExitsWithItsVerdict(t *testing.T) {
	dyn, core, connect := reportCluster(response{body: []byte(`{"polled":"2029-12-31T23:59:00Z","dataSets":{}}`)})
	var out, errs bytes.Buffer
	code := Report(t.Context(), []string{"--cluster", "lab"}, &out, &errs, connect, "1.2.3")
	var doc struct {
		SchemaVersion, ProgramVersion, Cluster string
		DataSets                               []struct{ Status string }
		Sources                                []struct{ Name, Error string }
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("%v: %s %s", err, &out, &errs)
	}
	if code != 3 || doc.SchemaVersion != "yoink.report/v1" || doc.ProgramVersion != "1.2.3" || doc.Cluster != "lab" || len(doc.DataSets) != 1 || doc.DataSets[0].Status != "nonCompliant" {
		t.Fatalf("exit %d: %s %s", code, &out, &errs)
	}
	for _, s := range doc.Sources {
		if s.Error != "" {
			t.Errorf("%s: %s", s.Name, s.Error)
		}
	}
	for _, a := range append(dyn.Actions(), core.Actions()...) {
		if a.GetVerb() != "list" && a.GetVerb() != "get" {
			t.Errorf("unexpected %v", a)
		}
	}
	proxy, ok := core.Actions()[0].(k8stesting.ProxyGetAction)
	if !ok || proxy.GetNamespace() != "yoink-system" || proxy.GetName() != "backup-reader" || proxy.GetPort() != "9090" || proxy.GetPath() != "/v1/findings" {
		t.Errorf("%+v", core.Actions())
	}
}

func TestReportNamesWhatItCouldNotRead(t *testing.T) {
	for name, findings := range map[string]response{
		"denied":      {err: errors.New("services/proxy is forbidden")},
		"no findings": {body: []byte("not polled yet")},
	} {
		dyn, _, connect := reportCluster(findings)
		dyn.PrependReactor("list", "backupstores", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(api.BackupStores.GroupResource(), "", nil)
		})
		var out, errs bytes.Buffer
		code := Report(t.Context(), []string{"--cluster", "lab", "--format", "markdown", "--namespace", "shop", "--reader", "platform/reader:metrics"}, &out, &errs, connect, "1.2.3")
		if code != 3 || !strings.Contains(out.String(), "- age reader findings: not read: ") || !strings.Contains(out.String(), "- backupstores: not read: ") || !strings.Contains(out.String(), "namespace shop") {
			t.Errorf("%s: exit %d: %s %s", name, code, &out, &errs)
		}
	}
}

// The archive API reads repositories to answer, so a report asks it for one namespace at a time, only where it judges a
// data set, and asks no more once it could not answer.
func TestReportListsRecoveryPointsOneNamespaceAtATime(t *testing.T) {
	for _, failing := range []string{"", "shop"} {
		dyn, _, connect := reportCluster(response{})
		for _, namespace := range []string{"web", "other"} {
			spec := map[string]any{"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "logical"}}
			if namespace == "other" {
				spec["points"] = "External"
			}
			set := apitest.DataSet(namespace, "sessions", spec)
			if _, err := dyn.Resource(api.DataSets).Namespace(namespace).Create(t.Context(), set, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		dyn.PrependReactor("list", "recoverypoints", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if a.GetNamespace() == failing {
				return true, nil, apierrors.NewServiceUnavailable("the server is unable to handle the request")
			}
			return false, nil, nil
		})
		var out, errs bytes.Buffer
		Report(t.Context(), []string{"--cluster", "lab"}, &out, &errs, connect, "1.2.3")
		var asked []string
		for _, a := range dyn.Actions() {
			if a.GetResource() == archive.RecoveryPoints {
				asked = append(asked, a.GetNamespace())
			}
		}
		want := "shop web"
		if failing != "" {
			want = "shop"
		}
		if strings.Join(asked, " ") != want {
			t.Errorf("failing %q: listed %q, not %q", failing, asked, want)
		}
		if named := strings.Contains(out.String(), "namespace shop: "); named != (failing != "") {
			t.Errorf("failing %q: %s", failing, &out)
		}
	}
}

func TestReportWithoutTheDataSetsIsNoReport(t *testing.T) {
	dyn, _, connect := reportCluster(response{})
	dyn.PrependReactor("list", "datasets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(api.DataSets.GroupResource(), "", nil)
	})
	var out, errs bytes.Buffer
	if code := Report(t.Context(), []string{"--cluster", "lab"}, &out, &errs, connect, "1.2.3"); code != ExitFailed || out.Len() != 0 {
		t.Fatalf("exit %d: %s %s", code, &out, &errs)
	}
}

func TestReportUsage(t *testing.T) {
	_, _, connect := reportCluster(response{})
	for _, args := range [][]string{
		{}, {"--cluster", "lab", "shop/orders"}, {"--cluster", "lab", "--format", "pdf"}, {"--cluster", "lab", "--reader", "backup-reader"},
		{"--cluster", "lab", "--namespace", "Not/A"}, {"--cluster", "lab", "--copy-budget", "-1h"},
	} {
		var out, errs bytes.Buffer
		if code := Report(t.Context(), args, &out, &errs, connect, "1.2.3"); code != ExitUsage || out.Len() != 0 {
			t.Errorf("%v: exit %d: %s %s", args, code, &out, &errs)
		}
	}
}
