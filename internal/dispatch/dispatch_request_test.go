package dispatch

import (
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestDispatchFollowsOnlyTheOriginalUnfinishedRequest(t *testing.T) {
	r := api.StoredRestore{TypeMeta: metav1.TypeMeta{APIVersion: api.Restores.GroupVersion().String(), Kind: "Restore"}}
	r.Metadata.Name, r.Metadata.Namespace, r.Metadata.UID = "recover", "app", "request-uid"
	r.Spec.Mode, r.Spec.DataSetRef.Name, r.Spec.RecoveryPointRef.ID = api.ModeBeside, "database", "sha256:"+strings.Repeat("a", 64)
	r.Spec.Authorization.Cluster, r.Spec.Authorization.DataSetUID, r.Spec.Authorization.DataSetGeneration = "pilot", "data-uid", 3
	r.Spec.Authorization.SubjectUID, r.Spec.Authorization.RequestedBy = "source", "operator"
	r.Spec.Authorization.Store = api.StoreRef{APIVersion: "platform.example/v1", Kind: "Database", Name: "database"}
	approval := Approval{Cluster: "pilot", SubjectUID: "source", RestoreRequest: &r}
	step := procedure.Step{Phase: "restore", RecoveryPointID: r.Spec.RecoveryPointRef.ID, DataSetNamespace: "app", DataSetName: "database", DataSetUID: "data-uid", DataSetGeneration: 3}
	if err := approval.checkRequestSource(step); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"phase", "namespace", "dataset", "uid", "generation", "cluster", "subject", "other point"} {
		a, s := approval, step
		switch field {
		case "other point":
			s.RecoveryPointID = "sha256:" + strings.Repeat("f", 64)
		case "phase":
			s.Phase = "capture"
		case "namespace":
			s.DataSetNamespace = "other"
		case "dataset":
			s.DataSetName = "other"
		case "uid":
			s.DataSetUID = "replacement"
		case "generation":
			s.DataSetGeneration++
		case "cluster":
			a.Cluster = "other"
		case "subject":
			a.SubjectUID = "replacement"
		}
		if a.checkRequestSource(s) == nil {
			t.Fatal("accepted different", field)
		}
	}
	for _, scenario := range []string{"same", "replaced", "point", "actor", "mode", "finished", "deleting", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			actual := r
			switch scenario {
			case "replaced":
				actual.Metadata.UID = "replacement"
			case "point":
				actual.Spec.RecoveryPointRef.ID = "sha256:" + strings.Repeat("b", 64)
			case "actor":
				actual.Spec.Authorization.RequestedBy = "other"
			case "mode":
				actual.Spec.Mode = api.ModeDrill
			}
			object, err := api.Encode(&actual)
			if err != nil {
				t.Fatal(err)
			}
			o := &unstructured.Unstructured{Object: object}
			o.SetAPIVersion(api.Restores.GroupVersion().String())
			o.SetKind("Restore")
			o.SetUID(types.UID(actual.Metadata.UID))
			if scenario == "finished" {
				o.Object["status"] = map[string]any{"phase": api.Succeeded}
			}
			if scenario == "deleting" {
				now := metav1.Now()
				o.SetDeletionTimestamp(&now)
			}
			c := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			if scenario != "missing" {
				if _, err := c.Resource(api.Restores).Namespace("app").Create(t.Context(), o, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			err = CheckStoredRequest(t.Context(), c, r)
			if (err == nil) != (scenario == "same") {
				t.Fatalf("check returned %v", err)
			}
		})
	}
}
