package online

import (
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/Yoink-Backup/yoink/internal/api"
)

func platformObject(kind, name string, spec, status map[string]any, created time.Time) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": kind,
		"metadata": map[string]any{"namespace": "shop", "name": name}, "spec": spec}}
	if status != nil {
		o.Object["status"] = status
	}
	o.SetCreationTimestamp(metav1.NewTime(created))
	return o
}

func runsPlatform(objs ...kruntime.Object) *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		api.Backups: "BackupList", api.DataSets: "DataSetList", pointRestores: "RestoreList",
	}, objs...)
}

var (
	boundOrders = platformObject("DataSet", "orders", map[string]any{"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "postgres"}}, nil, time.Now())
	foundWeb    = platformObject("DataSet", "web", map[string]any{}, nil, time.Now())
)

func TestABackupOfAProcedureDataSetIsARequestedBackupWithItsReason(t *testing.T) {
	platform := runsPlatform(boundOrders, foundWeb)
	now := time.Date(2026, 11, 28, 16, 30, 5, 0, time.UTC)
	name, err := RequestBackup(t.Context(), platform, "shop", "orders", "before the schema change", now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := platform.Resource(api.Backups).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(b.Object, "spec")
	if name != "orders-r20261128t163005z" || spec["trigger"] != "request" || spec["reason"] != "before the schema change" || spec["requestedBy"] != nil {
		t.Fatalf("a requested Backup with the person's reason, its requester left to admission: %s %v", name, spec)
	}
	if _, err := RequestBackup(t.Context(), platform, "shop", "web", "", now); !errors.Is(err, ErrNotProcedure) {
		t.Fatalf("a data set of the earlier engine has no Backup: %v", err)
	}
	if _, err := RequestBackup(t.Context(), platform, "shop", "gone", "", now); !errors.Is(err, ErrNotProcedure) {
		t.Fatalf("a data set without a DataSet of the procedure API has no Backup: %v", err)
	}
}

func TestTheNewestSealedPointIsTheNewestSucceededBackups(t *testing.T) {
	sealed := func(name, id string, at time.Time, phase string) *unstructured.Unstructured {
		return platformObject("Backup", name, map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "schedule"},
			map[string]any{"phase": phase, "point": map[string]any{"id": id, "run": "r", "bytes": int64(1)}}, at)
	}
	now := time.Now()
	platform := runsPlatform(boundOrders,
		sealed("old", "sha256:"+strings.Repeat("1", 64), now.Add(-2*time.Hour), api.RunSucceeded),
		sealed("new", "sha256:"+strings.Repeat("2", 64), now.Add(-time.Hour), api.RunSucceeded),
		sealed("failed", "", now, api.RunFailed),
		platformObject("Backup", "other", map[string]any{"dataSetRef": map[string]any{"name": "other"}},
			map[string]any{"phase": api.RunSucceeded, "point": map[string]any{"id": "sha256:" + strings.Repeat("3", 64)}}, now))
	point, err := NewestPoint(t.Context(), platform, "shop", "orders")
	if err != nil || point != "sha256:"+strings.Repeat("2", 64) {
		t.Fatalf("the newest sealed point of the data set: %q %v", point, err)
	}
	if _, err := NewestPoint(t.Context(), platform, "shop", "none"); !errors.Is(err, ErrNoPoint) {
		t.Fatal("a data set without a sealed point has none to test")
	}
}

func TestAStopIsAddedToTheRunInThePersonsName(t *testing.T) {
	running := platformObject("Backup", "orders-now", map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "request"},
		map[string]any{"phase": api.RunRunning}, time.Now())
	drill := platformObject("Restore", "orders-check", map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"}},
		map[string]any{"phase": api.Running}, time.Now())
	platform := runsPlatform(running, drill)
	for name, resource := range map[string]schema.GroupVersionResource{"orders-now": api.Backups, "orders-check": pointRestores} {
		kind, err := StopRun(t.Context(), platform, "shop", name, "wrong data set")
		if err != nil {
			t.Fatal(name, err)
		}
		o, _ := platform.Resource(resource).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
		stop, _, _ := unstructured.NestedMap(o.Object, "spec", "stop")
		if stop["reason"] != "wrong data set" || stop["requestedBy"] != nil || kind != o.GetKind() {
			t.Fatalf("%s: the stop carries the reason and leaves the requester to admission: %s %v", name, kind, stop)
		}
	}
	if _, err := StopRun(t.Context(), platform, "shop", "nothing", ""); err == nil {
		t.Fatal("stopping a run that does not exist fails")
	}
}

func TestARestoreBesideNeedsAReason(t *testing.T) {
	for mode, needed := range map[string]bool{api.ModeDrill: false, api.ModeBeside: true} {
		if got := ReasonRequired(mode); got != needed {
			t.Fatalf("%s: reason required %v", mode, got)
		}
	}
}

func TestStartingARunOfAProcedureDataSetRequestsItThroughTheProcedureAPI(t *testing.T) {
	sealed := platformObject("Backup", "orders-1200", map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "schedule"},
		map[string]any{"phase": api.RunSucceeded, "point": map[string]any{"id": "sha256:" + strings.Repeat("2", 64)}}, time.Now())
	platform := runsPlatform(boundOrders, sealed)
	now := time.Date(2026, 11, 28, 16, 30, 5, 0, time.UTC)
	e := &Env{Dyn: platform, Now: func() time.Time { return now }}
	backup, err := e.StartRun(t.Context(), "shop/orders", "backup", "before the upgrade")
	if err != nil || backup != (Started{Kind: "Backup", Name: "orders-r20261128t163005z"}) {
		t.Fatalf("a requested Backup: %q %v", backup, err)
	}
	test, err := e.StartRun(t.Context(), "shop/orders", "restore-test", "")
	if err != nil {
		t.Fatal(err)
	}
	r, err := platform.Resource(pointRestores).Namespace("shop").Get(t.Context(), test.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if id, _, _ := unstructured.NestedString(r.Object, "spec", "recoveryPointRef", "id"); id != "sha256:"+strings.Repeat("2", 64) || test != (Started{Kind: "Restore", Name: "orders-t20261128t163005z"}) {
		t.Fatalf("a restore test of the newest sealed point: %s %s", test, id)
	}
}

// A data set that is not procedure-bound gets no run: there is no other engine to start one.
func TestStartingARunOfADataSetWithoutProcedureIsRefused(t *testing.T) {
	e := &Env{Dyn: runsPlatform(foundWeb), Now: time.Now}
	for _, kind := range []string{"backup", "restore-test"} {
		if _, err := e.StartRun(t.Context(), "shop/web", kind, ""); !errors.Is(err, ErrNotProcedure) {
			t.Fatalf("%s: %v", kind, err)
		}
	}
}

func TestAReasonIsCountedInCharacters(t *testing.T) {
	if ReasonTooLong(strings.Repeat("ä", 1024)) || !ReasonTooLong(strings.Repeat("ä", 1025)) {
		t.Fatal("the CRDs count a reason's characters, not its bytes")
	}
}

func TestStoppingARunThatDoesNotExistSaysSo(t *testing.T) {
	if _, err := StopRun(t.Context(), runsPlatform(), "shop", "nothing", ""); !errors.Is(err, ErrNoRun) {
		t.Fatalf("want ErrNoRun: %v", err)
	}
}

func TestSimultaneousBackupRequestsForLongDataSetNames(t *testing.T) {
	prefix := strings.Repeat(strings.Repeat("a", 59)+".", 4)
	east, west := boundOrders.DeepCopy(), boundOrders.DeepCopy()
	east.SetName(prefix + "east")
	west.SetName(prefix + "west")
	platform := runsPlatform(east, west)
	now := time.Date(2026, 11, 28, 16, 30, 5, 0, time.UTC)
	for _, ds := range []string{east.GetName(), west.GetName()} {
		name, err := RequestBackup(t.Context(), platform, "shop", ds, "", now)
		if err != nil {
			t.Fatal(err)
		}
		if problems := validation.IsDNS1123Subdomain(name); len(problems) != 0 {
			t.Fatalf("invalid Backup name %q: %v", name, problems)
		}
	}
}
