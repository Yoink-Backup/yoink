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

	apps "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/online"
)

var (
	recoverPoint = "sha256:" + strings.Repeat("5", 64)
	finalPoint   = "sha256:" + strings.Repeat("9", 64)
)

// recoverCluster is a cluster with a DataSet whose procedure recovers its store while its writer Deployment is stopped,
// a point of it, and that writer at two replicas; the Restore the command makes ends in phase with message.
type recoverCluster struct {
	dyn     *dynamicfake.FakeDynamicClient
	core    *fake.Clientset
	created *unstructured.Unstructured
}

func newRecoverCluster(t *testing.T, phase, message string) *recoverCluster {
	t.Helper()
	g := api.Group + "/v1alpha2"
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": g, "kind": "DataSet", "metadata": map[string]any{"namespace": "shop", "name": "orders"},
		"spec": map[string]any{"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "store-v1"}}}}
	proc := &unstructured.Unstructured{Object: map[string]any{"apiVersion": g, "kind": "ClusterBackupProcedure", "metadata": map[string]any{"name": "store-v1"},
		"spec": map[string]any{
			"recover": map[string]any{"description": "rolls the store back to $(point.time); writes since then are lost",
				"stopped": []any{map[string]any{"kind": "Deployment", "name": "writer"}}},
			"actions": map[string]any{"recover": []any{map[string]any{"exec": []any{"restore"}}}},
		}}}
	rp := &unstructured.Unstructured{Object: map[string]any{"apiVersion": archive.GroupVersion.String(), "kind": "RecoveryPoint", "metadata": map[string]any{"namespace": "shop", "name": "orders-1"},
		"spec": map[string]any{"dataSet": map[string]any{"name": "orders"}, "id": recoverPoint, "run": "20261127t120000z"}}}
	c := &recoverCluster{}
	c.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{archive.RecoveryPoints: "RecoveryPointList"}, ds, proc, rp)
	c.dyn.PrependReactor("create", "restores", func(a k8stesting.Action) (bool, runtime.Object, error) {
		c.created = a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		return false, nil, nil
	})
	c.dyn.PrependReactor("get", "restores", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if c.created == nil {
			return false, nil, nil
		}
		o := c.created.DeepCopy()
		status := map[string]any{"phase": phase, "conditions": []any{map[string]any{"type": "Succeeded", "message": message}}}
		if phase != api.Running {
			status["finalPoint"] = finalPoint
		}
		_ = unstructured.SetNestedMap(o.Object, status, "status")
		return true, o, nil
	})
	two := int32(2)
	c.core = fake.NewClientset(&apps.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "writer"}, Spec: apps.DeploymentSpec{Replicas: &two}, Status: apps.DeploymentStatus{Replicas: 2}})
	// the Deployment controller: its Pods follow the replicas a patch asks for
	c.core.PrependReactor("patch", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		var patch struct {
			Spec struct{ Replicas int32 } `json:"spec"`
		}
		_ = json.Unmarshal(a.(k8stesting.PatchAction).GetPatch(), &patch)
		d, err := c.core.Tracker().Get(apps.SchemeGroupVersion.WithResource("deployments"), "shop", "writer")
		if err != nil {
			return true, nil, err
		}
		dep := d.(*apps.Deployment).DeepCopy()
		dep.Spec.Replicas, dep.Status.Replicas = &patch.Spec.Replicas, patch.Spec.Replicas
		return true, dep, c.core.Tracker().Update(apps.SchemeGroupVersion.WithResource("deployments"), dep, "shop")
	})
	online.StopPoll = time.Millisecond
	return c
}

func (c *recoverCluster) connect(context.Context, string, string, string) (*Connection, error) {
	return &Connection{Dyn: c.dyn, Core: c.core}, nil
}

func (c *recoverCluster) writerReplicas(t *testing.T) int32 {
	t.Helper()
	d, err := c.core.AppsV1().Deployments("shop").Get(t.Context(), "writer", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return *d.Spec.Replicas
}

var recoverArgs = []string{"restore", "shop/orders", "--cluster", "lab", "--mode", "recover", "--point", recoverPoint, "--request-name", "orders-recover", "--reason", "the volume was lost"}

// A recover without --confirm only says what it would overwrite and lose, with the point's time, and which writers it
// would stop: it requests nothing and stops nothing.
func TestARecoverWithoutConfirmationOnlySaysWhatItOverwrites(t *testing.T) {
	c := newRecoverCluster(t, api.Succeeded, "")
	var out, errs bytes.Buffer
	code := Main(t.Context(), recoverArgs, &out, &errs, c.connect)
	text := out.String()
	if code != ExitUsage || !strings.Contains(text, "rolls the store back to 2026-11-27T12:00:00Z; writes since then are lost") ||
		!strings.Contains(text, "stops Deployment writer (2 replicas)") || !strings.Contains(text, "--confirm shop/orders") {
		t.Fatalf("%d %q %q", code, text, errs.String())
	}
	if c.created != nil || c.writerReplicas(t) != 2 {
		t.Fatal("an unconfirmed recover requested or stopped something")
	}
}

// A confirmed recover stops the writers as the person, requests the Restore with them recorded, waits for its end and
// starts them again once it passed.
func TestAConfirmedRecoverStopsTheWritersAndStartsThemOnceItPassed(t *testing.T) {
	c := newRecoverCluster(t, api.Succeeded, "restored point into Database orders, overwriting what it held")
	var out, errs bytes.Buffer
	if code := Main(t.Context(), append(recoverArgs, "--confirm", "shop/orders"), &out, &errs, c.connect); code != ExitOK || !strings.Contains(out.String(), "Recovered") {
		t.Fatalf("%d %q %q", code, out.String(), errs.String())
	}
	if mode, _, _ := unstructured.NestedString(c.created.Object, "spec", "mode"); mode != api.ModeRecover {
		t.Fatalf("the request: %v", c.created.Object)
	}
	if stopped := c.created.GetAnnotations()[api.Key(api.StoppedWorkloads)]; stopped != `[{"kind":"Deployment","name":"writer","replicas":2}]` {
		t.Fatalf("the Restore keeps the stopped writers: %q", stopped)
	}
	patches := 0
	for _, a := range c.core.Actions() {
		if a.Matches("patch", "deployments") {
			patches++
		}
	}
	if patches != 2 || c.writerReplicas(t) != 2 {
		t.Fatalf("stopped and started again: %d patches, %d replicas", patches, c.writerReplicas(t))
	}
}

// A recover whose recover step or verify step failed leaves the writers stopped, since the store may hold a partial
// restore, and prints how to start them anyway and how to roll back to the final point.
func TestAFailedRecoverLeavesTheWritersStoppedAndSaysHowToGoOn(t *testing.T) {
	for _, failed := range []string{"recover-1 failed: pg_restore exited 1", "verify-1 failed: the restored rows differ"} {
		t.Run(failed, func(t *testing.T) {
			c := newRecoverCluster(t, api.Failed, failed)
			var out, errs bytes.Buffer
			code := Main(t.Context(), append(recoverArgs, "--confirm", "shop/orders"), &out, &errs, c.connect)
			text := errs.String()
			if code != ExitFailed || c.writerReplicas(t) != 0 {
				t.Fatalf("a failed recover leaves the writers stopped: %d, %d replicas, %q", code, c.writerReplicas(t), text)
			}
			for _, want := range []string{failed, "Deployment writer stay stopped", "kubectl --context lab -n shop scale deployment/writer --replicas=2",
				"yoink restore shop/orders --cluster lab --mode recover --point " + finalPoint + " --request-name orders-recover-rollback", "--confirm shop/orders"} {
				if !strings.Contains(text, want) {
					t.Fatalf("missing %q in %q", want, text)
				}
			}
		})
	}
}

func TestRecoverRetryChecksWhichRestoreFinishedBeforeStartingWriters(t *testing.T) {
	for _, tc := range []struct {
		field, value string
		path         []string
	}{
		{"mode", api.ModeDrill, []string{"mode"}},
		{"data set", "other", []string{"dataSetRef", "name"}},
		{"point", finalPoint, []string{"recoveryPointRef", "id"}},
		{"final point", api.FinalPointSkip, []string{"finalPoint"}},
		{"matching", "Take", []string{"finalPoint"}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			c := newRecoverCluster(t, api.Succeeded, "finished")
			args := append(recoverArgs, "--confirm", "shop/orders")
			var out, errs bytes.Buffer
			if code := Main(t.Context(), args, &out, &errs, c.connect); code != ExitOK {
				t.Fatalf("seed restore: %d %s", code, &errs)
			}
			if err := unstructured.SetNestedField(c.created.Object, tc.value, append([]string{"spec"}, tc.path...)...); err != nil {
				t.Fatal(err)
			}
			c.core.ClearActions()
			out.Reset()
			errs.Reset()
			code := Main(t.Context(), args, &out, &errs, c.connect)
			if tc.field == "matching" {
				if code != ExitOK || !strings.Contains(out.String(), "Recovered") {
					t.Fatalf("matching restore: %d %q %q", code, &out, &errs)
				}
				return
			}
			if code != ExitFailed || !strings.Contains(errs.String(), "orders-recover") || strings.Contains(out.String(), "Recovered:") {
				t.Errorf("conflicting restore: %d %q %q", code, &out, &errs)
			}
			for _, action := range c.core.Actions() {
				if action.Matches("patch", "deployments") {
					t.Fatal("started a writer from the conflicting restore")
				}
			}
		})
	}
}

func TestRecoverDoesNotRestartWritersWhenTheCreateResponseIsLost(t *testing.T) {
	c := newRecoverCluster(t, api.Failed, "the recover stopped partway through")
	c.dyn.PrependReactor("create", "restores", func(a k8stesting.Action) (bool, runtime.Object, error) {
		// The API server stored the request, but the client lost the response.
		c.created = a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		return true, nil, io.ErrUnexpectedEOF
	})
	var out, errs bytes.Buffer
	code := Main(t.Context(), append(recoverArgs, "--confirm", "shop/orders"), &out, &errs, c.connect)
	if code != ExitFailed || c.created == nil || c.writerReplicas(t) != 0 {
		t.Fatalf("after losing the response: exit %d, writer replicas %d, %q", code, c.writerReplicas(t), errs.String())
	}
	if !strings.Contains(errs.String(), "orders-recover") {
		t.Fatalf("missing the request name for recovery: %s", &errs)
	}
}

func TestRecoverRestartsWritersOnlyOnAnExplicitCreateRejection(t *testing.T) {
	for _, tc := range []struct {
		name         string
		createErr    error
		wantReplicas int32
	}{
		{"rejected", apierrors.NewForbidden(api.Restores.GroupResource(), "orders-recover", errors.New("denied")), 2},
		{"unknown", io.ErrUnexpectedEOF, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRecoverCluster(t, api.Running, "")
			c.dyn.PrependReactor("create", "restores", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, tc.createErr
			})
			var out, errs bytes.Buffer
			code := Main(t.Context(), append(recoverArgs, "--confirm", "shop/orders"), &out, &errs, c.connect)
			if code != ExitFailed || c.writerReplicas(t) != tc.wantReplicas {
				t.Fatalf("exit %d, writer replicas %d, %q", code, c.writerReplicas(t), errs.String())
			}
			if tc.wantReplicas == 0 && (!strings.Contains(errs.String(), "--request-name") || !strings.Contains(errs.String(), "--replicas=2")) {
				t.Fatalf("missing instructions for an unknown outcome: %s", &errs)
			}
		})
	}
}
