package coordinator

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

type bundleEnv struct {
	t        *testing.T
	kube     *fake.Clientset
	platform *dynfake.FakeDynamicClient
	now      time.Time
	reg      *metrics.Registry
	bundler  *Bundler
}

var (
	toolDigest  = "sha256:" + strings.Repeat("a", 64)
	frozenImage = "sha256:" + strings.Repeat("b", 64) + "=linux/amd64"
)

func runtimeObject(kind, namespace, name, digest string) *unstructured.Unstructured {
	return object(g, kind, namespace, name, map[string]any{"image": map[string]any{
		"digest": digest, "platform": "linux/amd64", "sources": []any{map[string]any{"registry": "registry.example/tool"}, map[string]any{"recoveryBundle": true}},
	}})
}

func newBundleEnv(t *testing.T) *bundleEnv {
	t.Helper()
	succeeded := object(g, "Backup", "shop", "orders-1", map[string]any{"dataSetRef": map[string]any{"name": "orders"}})
	succeeded.Object["status"] = map[string]any{"phase": PhaseSucceeded, "runtimeImages": []any{
		map[string]any{"digest": "sha256:" + strings.Repeat("b", 64), "platform": "linux/amd64"},
	}}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Restores: "RestoreList", Runtimes: "ClusterBackupRuntimeList", NamespacedRuntimes: "BackupRuntimeList", api.DataSets: "DataSetList",
	}, runtimeObject("ClusterBackupRuntime", "", "postgres", toolDigest), succeeded)
	e := &bundleEnv{t: t, kube: fake.NewClientset(), platform: platform, now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), reg: &metrics.Registry{}}
	e.bundler = &Bundler{
		Runner: &Runner{Cluster: "east", Kube: coordinatorAPI.Kube(e.kube), Platform: coordinatorAPI.Dynamic(e.platform), Journal: testJournal,
			PlatformImage: "registry.example/yoink@sha256:" + strings.Repeat("c", 64), Now: func() time.Time { return e.now },
			Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
		Config: BundleConfig{ToolImage: "registry.example/crane@sha256:" + strings.Repeat("d", 64), Stores: []string{"region-a/bundles-a", "region-b/bundles-b"},
			Endpoints: []string{"region-a=https://s3.region-a.example.com", "region-b=https://s3.region-b.example.com"}, CredentialsSecret: "bundle-key",
			Images: []string{"registry.example/yoink@sha256:" + strings.Repeat("c", 64)}, ImagePlatform: "linux/amd64"},
		Metrics: NewBundleMetrics(e.reg),
	}
	return e
}

func (e *bundleEnv) pass() {
	e.t.Helper()
	if err := e.bundler.Pass(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *bundleEnv) jobs() []batch.Job {
	list, err := e.kube.BatchV1().Jobs(testJournal).List(e.t.Context(), metav1.ListOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return list.Items
}

func (e *bundleEnv) state() bundlestore.State {
	s, err := e.bundler.state(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	return s.State
}

// end ends the bundle Job with a Pod whose bundle container left the summary as its termination message.
func (e *bundleEnv) end(job batch.Job, succeeded bool, summary bundlestore.Summary) {
	e.t.Helper()
	raw, _ := json.Marshal(summary)
	code := int32(0)
	condition := batch.JobFailed
	if succeeded {
		condition = batch.JobComplete
		job.Status.Succeeded = 1
	} else {
		job.Status.Failed, code = 1, 1
	}
	job.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs(testJournal).UpdateStatus(e.t.Context(), &job, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x", Namespace: testJournal, Labels: map[string]string{"batch.kubernetes.io/job-name": job.Name}},
		Status: core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "bundle", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: code, Message: string(raw)}}}}}}
	if _, err := e.kube.CoreV1().Pods(testJournal).Create(e.t.Context(), pod, metav1.CreateOptions{}); err != nil {
		e.t.Fatal(err)
	}
}

func TestPointImageRequirementsAreSortedAndUniqueForEachDataSet(t *testing.T) {
	e := newBundleEnv(t)
	backups := e.platform.Resource(Backups).Namespace("shop")
	backup, err := backups.Get(t.Context(), "orders-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	first := map[string]any{"digest": toolDigest, "platform": "linux/amd64"}
	last := map[string]any{"digest": strings.TrimSuffix(frozenImage, "=linux/amd64"), "platform": "linux/amd64"}
	backup.Object["status"] = map[string]any{"phase": PhaseSucceeded, "runtimeImages": []any{last, first, last}}
	if _, err := backups.Update(t.Context(), backup, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	second := object(g, "Backup", "shop", "billing-1", map[string]any{"dataSetRef": map[string]any{"name": "billing"}})
	second.Object["status"] = map[string]any{"phase": PhaseSucceeded, "runtimeImages": []any{last}}
	if _, err := backups.Create(t.Context(), second, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	byDataSet, all, err := e.bundler.pointImages(t.Context())
	want := []string{toolDigest + "=linux/amd64", frozenImage}
	if err != nil || !slices.Equal(byDataSet["shop/orders"], want) || !slices.Equal(byDataSet["shop/billing"], []string{frozenImage}) || !slices.Equal(all, want) {
		t.Fatalf("pointImages = %v, %v, %v; want %v for the data set and cluster", byDataSet, all, err, want)
	}
}

func TestTheBundleJobRunsTheProgramInTheToolImageWithTheRuntimesAndTheImagesPointsNeed(t *testing.T) {
	e := newBundleEnv(t)
	e.bundler.WorkloadPriorityClassName = "backup-work"
	e.pass()
	jobs := e.jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d bundle Jobs, want 1", len(jobs))
	}
	spec := jobs[0].Spec.Template.Spec
	if spec.PriorityClassName != "backup-work" {
		t.Fatalf("unexpected workload priority class %q", spec.PriorityClassName)
	}
	if spec.InitContainers[0].Image != e.bundler.PlatformImage || spec.Containers[0].Image != e.bundler.Config.ToolImage ||
		*spec.AutomountServiceAccountToken {
		t.Fatalf("pod %+v", spec)
	}
	args := strings.Join(spec.Containers[0].Args, " ")
	for _, want := range []string{"bundle --cluster east --runtimes /plan/runtimes.json", "--bucket region-a/bundles-a --bucket region-b/bundles-b",
		"--region-endpoint region-a=https://s3.region-a.example.com", "--image registry.example/yoink@", "--require " + frozenImage,
		"--summary /dev/termination-log"} {
		if !strings.Contains(args, want) {
			t.Fatalf("args %q lack %q", args, want)
		}
	}
	cm, err := e.kube.CoreV1().ConfigMaps(testJournal).Get(t.Context(), jobs[0].Name, metav1.GetOptions{})
	if err != nil || !strings.Contains(cm.Data["runtimes.json"], toolDigest) {
		t.Fatalf("runtimes ConfigMap %+v, %v", cm, err)
	}
	// while it runs, nothing new starts
	e.now = e.now.Add(time.Minute)
	e.pass()
	if len(e.jobs()) != 1 {
		t.Fatal("a second Job started while the first runs")
	}
}

// A bundle Job runs again every day and after every failure, so finished ones must not outlive what reads them: the
// coordinator records a run's end in its next pass, and a person reads a failed run's log soon after.
func TestAFinishedBundleJobGoesWithinAnHour(t *testing.T) {
	e := newBundleEnv(t)
	e.pass()
	jobs := e.jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d bundle Jobs, want 1", len(jobs))
	}
	ttl := jobs[0].Spec.TTLSecondsAfterFinished
	if ttl == nil {
		t.Fatal("the bundle Job has no ttlSecondsAfterFinished")
	}
	if *ttl <= 0 || *ttl > 3600 {
		t.Fatalf("ttlSecondsAfterFinished %d, want at most an hour", *ttl)
	}
}

func TestBundleStartRetriesAfterAPartialWrite(t *testing.T) {
	for _, failure := range []string{"job response", "plan write", "journal write", "journal acknowledgement"} {
		t.Run(failure, func(t *testing.T) {
			e := newBundleEnv(t)
			outage := errors.New("temporary API failure")
			failing := true
			e.kube.PrependReactor("create", "*", func(a kt.Action) (bool, kruntime.Object, error) {
				if !failing {
					return false, nil, nil
				}
				obj := a.(kt.CreateAction).GetObject()
				switch v := obj.(type) {
				case *batch.Job:
					if failure == "job response" {
						if err := e.kube.Tracker().Create(a.GetResource(), v, a.GetNamespace()); err != nil {
							t.Fatal(err)
						}
						return true, nil, outage
					}
				case *core.ConfigMap:
					if (failure == "journal write" && v.Name == bundlestore.StateName) ||
						(failure == "plan write" && v.Name != bundlestore.StateName) {
						return true, nil, outage
					}
				}
				return false, nil, nil
			})
			e.kube.PrependReactor("update", "configmaps", func(a kt.Action) (bool, kruntime.Object, error) {
				if failing && failure == "journal acknowledgement" {
					return true, nil, outage
				}
				return false, nil, nil
			})
			if err := e.bundler.Pass(t.Context()); !errors.Is(err, outage) {
				t.Fatalf("interrupted pass = %v, want the injected failure", err)
			}
			failing = false
			e.now = e.now.Add(time.Minute)
			e.pass()
			jobs := e.jobs()
			if len(jobs) != 1 || e.state().Job != jobs[0].Name {
				t.Fatalf("got %d Jobs, journal records %q; want one tracked Job", len(jobs), e.state().Job)
			}
			plan, err := e.kube.CoreV1().ConfigMaps(testJournal).Get(t.Context(), jobs[0].Name, metav1.GetOptions{})
			if err != nil || !strings.Contains(plan.Data["runtimes.json"], toolDigest) {
				t.Fatalf("missing runtime plan for %s: %v", jobs[0].Name, err)
			}
		})
	}
}

func TestInterruptedBundleRefusesAJobWithDifferentInputs(t *testing.T) {
	e := newBundleEnv(t)
	fail := true
	e.kube.PrependReactor("create", "jobs", func(kt.Action) (bool, kruntime.Object, error) {
		return fail, nil, errors.New("unavailable")
	})
	if err := e.bundler.Pass(t.Context()); err == nil {
		t.Fatal("expected a Job creation failure")
	}
	fail = false
	state := e.state()
	if _, err := e.kube.BatchV1().Jobs(testJournal).Create(t.Context(), &batch.Job{
		ObjectMeta: metav1.ObjectMeta{Name: state.Job},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.bundler.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("retried start with an unrelated Job: %v", err)
	}
	if _, err := e.kube.CoreV1().ConfigMaps(testJournal).Get(t.Context(), state.Job, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected runtime plan lookup result: %v", err)
	}
}

func TestInterruptedBundleWithChangedInputs(t *testing.T) {
	for _, planWritten := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing plan", true: "written plan"}[planWritten], func(t *testing.T) {
			e := newBundleEnv(t)
			outage := errors.New("temporary API failure")
			failing := true
			e.kube.PrependReactor("*", "configmaps", func(a kt.Action) (bool, kruntime.Object, error) {
				if !failing {
					return false, nil, nil
				}
				if c, ok := a.(kt.CreateAction); a.GetVerb() == "create" && ok {
					cm := c.GetObject().(*core.ConfigMap)
					if cm.Name != bundlestore.StateName && !planWritten {
						return true, nil, outage
					}
				}
				if a.GetVerb() == "update" && planWritten {
					return true, nil, outage
				}
				return false, nil, nil
			})
			if err := e.bundler.Pass(t.Context()); !errors.Is(err, outage) {
				t.Fatalf("interrupted pass = %v", err)
			}
			old := e.jobs()[0]
			failing = false
			e.bundler.Config.Namespace = "recovery"
			e.now = e.now.Add(time.Minute)
			e.pass()
			if planWritten {
				if s := e.state(); s.Starting || s.Job != old.Name || s.JobNamespace != testJournal {
					t.Fatalf("lost the Job with the completed plan: %+v", s)
				}
				e.end(old, true, bundlestore.NewSummary("bundles/east/run/", toolDigest, 1, nil, nil))
				e.pass()
			} else if jobs := e.jobs(); len(jobs) != 0 {
				t.Fatalf("obsolete Job without a plan remains: %s", jobs[0].Name)
			}
			jobs, err := e.kube.BatchV1().Jobs("recovery").List(t.Context(), metav1.ListOptions{})
			if err != nil || len(jobs.Items) != 1 || e.state().Job != jobs.Items[0].Name {
				t.Fatalf("new namespace Jobs = %v, error %v", jobs, err)
			}
		})
	}
}

func TestAnEndedRunIsRecordedAndTheNextRunsOnlyOnAChangeOrWhenDue(t *testing.T) {
	e := newBundleEnv(t)
	e.pass()
	first := e.jobs()[0]
	e.end(first, true, bundlestore.NewSummary("bundles/east/20261130T120000Z/", "sha256:"+strings.Repeat("f", 64), 2, nil, []string{frozenImage}))
	e.now = e.now.Add(time.Minute)
	e.pass()
	s := e.state()
	if !s.Succeeded || s.SucceededAt == nil || s.Summary == nil || s.Summary.Images != 2 || !slices.Equal(s.Needed["shop/orders"], []string{frozenImage}) {
		t.Fatalf("state %+v", s)
	}
	if v, _ := e.bundler.Metrics.PointMissing.Value(map[string]string{"dataset": "shop/orders"}); v != 1 {
		t.Fatalf("point images missing = %v, want 1", v)
	}
	if v, _ := e.bundler.Metrics.Succeeded.Value(nil); v != float64(e.now.Unix()) {
		t.Fatalf("success timestamp = %v", v)
	}
	if len(e.jobs()) != 1 {
		t.Fatal("a run started though nothing changed")
	}
	// a changed runtime starts a run at once
	changed := runtimeObject("ClusterBackupRuntime", "", "postgres", "sha256:"+strings.Repeat("9", 64))
	if _, err := e.platform.Resource(Runtimes).Update(t.Context(), changed, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if len(e.jobs()) != 2 {
		t.Fatalf("%d Jobs after a runtime changed, want 2", len(e.jobs()))
	}
	second := e.jobs()[1]
	if second.Name == first.Name {
		second = e.jobs()[0]
	}
	// a failed run waits RetryAfter before the next, and a day passes before a due one while nothing changes
	e.end(second, false, bundlestore.NewSummary("bundles/east/20261130T120100Z/", "sha256:"+strings.Repeat("e", 64), 2, []string{"x"}, nil))
	e.now = e.now.Add(time.Minute)
	e.pass()
	if s := e.state(); s.Succeeded || s.Message == "" || len(e.jobs()) != 2 {
		t.Fatalf("after a failure: state %+v, %d Jobs", s, len(e.jobs()))
	}
	e.now = e.now.Add(time.Hour)
	e.pass()
	if len(e.jobs()) != 3 {
		t.Fatalf("%d Jobs an hour after a failure, want 3", len(e.jobs()))
	}
}

func TestBundleSummaryIsRetriedAfterAPodListError(t *testing.T) {
	e := newBundleEnv(t)
	e.pass()
	want := bundlestore.NewSummary("bundles/east/20261130T120000Z/", toolDigest, 2, nil, nil)
	e.end(e.jobs()[0], true, want)
	unavailable := errors.New("pod list temporarily unavailable")
	fail := true
	e.kube.PrependReactor("list", "pods", func(kt.Action) (bool, kruntime.Object, error) {
		return fail, nil, unavailable
	})
	if err := e.bundler.Pass(t.Context()); !errors.Is(err, unavailable) {
		t.Errorf("pass during outage = %v, want the pod list error", err)
	}
	if s := e.state(); s.EndedAt != nil {
		t.Errorf("marked the run ended before reading its summary")
	}
	fail = false
	e.pass()
	if s := e.state(); !s.Succeeded || s.Summary == nil || s.Summary.Digest != want.Digest || len(e.jobs()) != 1 {
		t.Fatalf("state after retry = %+v, want the completed job's summary", s)
	}
}

func TestASucceededBundleRunsAgainADayLater(t *testing.T) {
	e := newBundleEnv(t)
	e.pass()
	e.end(e.jobs()[0], true, bundlestore.NewSummary("bundles/east/20261130T120000Z/", "sha256:"+strings.Repeat("f", 64), 2, nil, nil))
	e.pass()
	e.now = e.now.Add(23 * time.Hour)
	e.pass()
	if len(e.jobs()) != 1 {
		t.Fatal("a run started before a day passed")
	}
	e.now = e.now.Add(2 * time.Hour)
	e.pass()
	if len(e.jobs()) != 2 {
		t.Fatal("no run a day after the last success")
	}
}

func TestBundleStageSizeBoundsTheJobVolume(t *testing.T) {
	for _, tc := range []struct{ size, want string }{{"", "8Gi"}, {"512Mi", "512Mi"}, {"0", ""}, {"-1Gi", ""}} {
		t.Run("size="+tc.size, func(t *testing.T) {
			e := newBundleEnv(t)
			e.bundler.Config.StageSize = tc.size
			err := e.bundler.Config.Validate()
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "stageSize") {
					t.Fatalf("Validate() = %v, want a stageSize error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			e.pass()
			jobs := e.jobs()
			if len(jobs) != 1 {
				t.Fatalf("got %d bundle Jobs, want one", len(jobs))
			}
			for _, volume := range jobs[0].Spec.Template.Spec.Volumes {
				if volume.Name == "stage" && volume.EmptyDir != nil && volume.EmptyDir.SizeLimit != nil && volume.EmptyDir.SizeLimit.String() == tc.want {
					return
				}
			}
			t.Errorf("bundle Job lacks a stage volume limited to %s", tc.want)
		})
	}
}

func TestTheBundleConfigurationIsChecked(t *testing.T) {
	good := newBundleEnv(t).bundler.Config
	if err := good.Validate(); err != nil {
		t.Fatalf("a good configuration was refused: %v", err)
	}
	for name, change := range map[string]func(*BundleConfig){
		"a tool image by tag":          func(c *BundleConfig) { c.ToolImage = "registry.example/crane:debug" },
		"no store":                     func(c *BundleConfig) { c.Stores = nil },
		"a store of no endpoint":       func(c *BundleConfig) { c.Stores = append(c.Stores, "region-c/bundles-c") },
		"no secret":                    func(c *BundleConfig) { c.CredentialsSecret = "" },
		"an endpoint without a host":   func(c *BundleConfig) { c.Endpoints[0] = "region-a=https://" },
		"an endpoint with a path":      func(c *BundleConfig) { c.Endpoints[0] = "region-a=https://s3.example.com/bucket" },
		"two endpoints for one region": func(c *BundleConfig) { c.Endpoints = append(c.Endpoints, c.Endpoints[0]) },
		"an endpoint without TLS":      func(c *BundleConfig) { c.Endpoints[0] = "region-a=http://s3.region-a.example.com" },
		"an extra image by tag":        func(c *BundleConfig) { c.Images = []string{"registry.example/yoink:main"} },
		"a stage size of no amount":    func(c *BundleConfig) { c.StageSize = "lots" },
		"an unknown driver":            func(c *BundleConfig) { c.Drivers = []string{"region-b=nfs"} },
		"a gcs store without its days": func(c *BundleConfig) { c.Drivers = []string{"region-b=gcs"} },
		"days of an s3 store":          func(c *BundleConfig) { c.LockDays = []string{"region-a=30"} },
		"days of no store": func(c *BundleConfig) {
			c.Drivers, c.LockDays = []string{"region-b=gcs"}, []string{"region-b=30", "region-c=30"}
		},
		"an account key of s3": func(c *BundleConfig) { c.AccountKeys = []string{"region-a"} },
	} {
		c := good
		c.Stores, c.Endpoints, c.Images = slices.Clone(good.Stores), slices.Clone(good.Endpoints), slices.Clone(good.Images)
		change(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	path := t.TempDir() + "/bundle.json"
	raw, _ := json.Marshal(good)
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadBundleConfig(path); err != nil || c.ToolImage != good.ToolImage {
		t.Fatalf("LoadBundleConfig = %+v, %v", c, err)
	}
	for _, suffix := range []string{" {}", " !"} {
		if err := os.WriteFile(path, append(raw, suffix...), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadBundleConfig(path); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("LoadBundleConfig with suffix %q: %v", suffix, err)
		}
	}
}

// Each data set whose points froze images says on its own status whether the bundle stores hold them, so its console
// page and every reader of its conditions see a point the bundle cannot replay.
func TestADataSetSaysWhetherTheBundleHoldsTheImagesItsPointsNeed(t *testing.T) {
	e := newBundleEnv(t)
	dataSet := object(g, "DataSet", "shop", "orders", map[string]any{})
	if _, err := e.platform.Resource(api.DataSets).Namespace("shop").Create(t.Context(), dataSet, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	e.end(e.jobs()[0], false, bundlestore.NewSummary("bundles/east/20261130T120000Z/", "sha256:"+strings.Repeat("f", 64), 2, nil, []string{frozenImage}))
	e.pass()
	got, err := e.platform.Resource(api.DataSets).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	conditions, _, _ := unstructured.NestedSlice(got.Object, "status", "conditions")
	if len(conditions) != 1 {
		t.Fatalf("conditions %v", conditions)
	}
	c := conditions[0].(map[string]any)
	if c["type"] != "RecoveryBundle" || c["status"] != "False" || c["reason"] != "ImagesMissing" || !strings.Contains(c["message"].(string), frozenImage) {
		t.Fatalf("condition %v", c)
	}
}

func TestIncompleteBundleReportDoesNotClaimUnlistedImagesAreHeld(t *testing.T) {
	e := newBundleEnv(t)
	sets := e.platform.Resource(api.DataSets).Namespace("shop")
	for _, name := range []string{"orders", "billing"} {
		if _, err := sets.Create(t.Context(), object(g, "DataSet", "shop", name, map[string]any{}), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	needed := map[string][]string{"shop/orders": {frozenImage}, "shop/billing": {toolDigest + "=linux/amd64"}}
	summary := bundlestore.NewSummary("bundles/east/20261130T120000Z/", toolDigest, 2, nil, nil)
	state := &bundleJournal{State: bundlestore.State{Summary: &summary}}
	check := func(name, want string) {
		t.Helper()
		ds, err := sets.Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		conditions, _, _ := unstructured.NestedSlice(ds.Object, "status", "conditions")
		if len(conditions) != 1 || conditions[0].(map[string]any)["status"] != want {
			t.Errorf("%s conditions = %v, want %s", name, conditions, want)
		}
	}
	if err := e.bundler.record(t.Context(), state, needed); err != nil {
		t.Fatal(err)
	}
	summary.RequiredMissing, summary.RequiredMissingCount = []string{frozenImage}, 2
	if err := e.bundler.record(t.Context(), state, needed); err != nil {
		t.Fatal(err)
	}
	check("orders", "False")
	if count, ok := e.bundler.Metrics.PointMissing.Value(map[string]string{"dataset": "shop/orders"}); !ok || count != 1 {
		t.Errorf("confirmed missing count = %v, present %t", count, ok)
	}
	check("billing", "Unknown")
	if _, ok := e.bundler.Metrics.PointMissing.Value(map[string]string{"dataset": "shop/billing"}); ok {
		t.Error("reported a count for data set with unknown missing images")
	}
	summary.RequiredMissingCount = 1
	if err := e.bundler.record(t.Context(), state, needed); err != nil {
		t.Fatal(err)
	}
	check("billing", "True")
	if count, ok := e.bundler.Metrics.PointMissing.Value(map[string]string{"dataset": "shop/billing"}); !ok || count != 0 {
		t.Errorf("complete report missing count = %v, present %t", count, ok)
	}
}

func TestTheBundleJobRunsInTheNamespaceOfItsSecret(t *testing.T) {
	e := newBundleEnv(t)
	e.bundler.Config.Namespace = "backup"
	e.pass()
	list, err := e.kube.BatchV1().Jobs("backup").List(t.Context(), metav1.ListOptions{})
	if err != nil || len(list.Items) != 1 || list.Items[0].Spec.Template.Labels["app.kubernetes.io/name"] != "yoink-recovery-bundle" {
		t.Fatalf("Jobs in backup: %v, %v", list, err)
	}
	if _, err := e.kube.CoreV1().ConfigMaps("backup").Get(t.Context(), list.Items[0].Name, metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	// the state stays in the journal
	if _, err := e.kube.CoreV1().ConfigMaps(testJournal).Get(t.Context(), bundlestore.StateName, metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestBundleWaitsForATerminalCondition(t *testing.T) {
	e := newBundleEnv(t)
	e.pass()
	job := e.jobs()[0]
	job.Status.Failed = 1
	if _, err := e.kube.BatchV1().Jobs(testJournal).UpdateStatus(t.Context(), &job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if e.state().EndedAt != nil {
		t.Fatal("recorded a failed pod as the end of the job")
	}
}

func TestBundleRetriesAfterDeadlineWithoutAPod(t *testing.T) {
	e := newBundleEnv(t)
	e.pass()
	job := e.jobs()[0]
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue, Reason: "DeadlineExceeded", Message: "Job was active longer than specified deadline"}}
	if _, err := e.kube.BatchV1().Jobs(testJournal).UpdateStatus(t.Context(), &job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if s := e.state(); s.EndedAt == nil || s.Succeeded || !strings.Contains(s.Message, "DeadlineExceeded") {
		t.Fatalf("deadline failure was not recorded: %+v", s)
	}
	e.now = e.now.Add(time.Hour)
	e.pass()
	if got := len(e.jobs()); got != 2 {
		t.Fatalf("got %d jobs after the retry interval, want 2", got)
	}
}

// A bundle store may lie on any backend: the Job names each region's driver, an Azure region whose key is the account's,
// and a Google Cloud Storage region's lock days, and its key comes from the Secret as a key of two parts or an Azure
// client identity, whichever the Secret holds.
func TestTheBundleJobNamesEveryStoresDriver(t *testing.T) {
	e := newBundleEnv(t)
	e.bundler.Config.Stores = append(e.bundler.Config.Stores, "region-c/bundles-c")
	e.bundler.Config.Endpoints = append(e.bundler.Config.Endpoints, "region-c=https://storage.example.com")
	e.bundler.Config.Drivers = []string{"region-b=azureBlob", "region-c=gcs"}
	e.bundler.Config.AccountKeys = []string{"region-b"}
	e.bundler.Config.LockDays = []string{"region-c=730"}
	if err := e.bundler.Config.Validate(); err != nil {
		t.Fatal(err)
	}
	e.pass()
	jobs := e.jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d bundle Jobs, want 1", len(jobs))
	}
	c := jobs[0].Spec.Template.Spec.Containers[0]
	args := strings.Join(c.Args, " ")
	for _, want := range []string{"--bucket region-c/bundles-c", "--driver region-b=azureBlob", "--driver region-c=gcs", "--account-key region-b", "--lock-days region-c=730"} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
	keys := map[string]bool{}
	for _, env := range c.Env {
		if ref := env.ValueFrom; ref != nil && ref.SecretKeyRef != nil {
			if ref.SecretKeyRef.Name != "bundle-key" || ref.SecretKeyRef.Optional == nil || !*ref.SecretKeyRef.Optional {
				t.Errorf("%s: %+v", env.Name, ref.SecretKeyRef)
			}
			keys[env.Name] = true
		}
	}
	for _, want := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AZURE_TENANT_ID", "AZURE_CLIENT_ID", "AZURE_CLIENT_SECRET"} {
		if !keys[want] {
			t.Errorf("the Job takes no %s from its Secret", want)
		}
	}
}
