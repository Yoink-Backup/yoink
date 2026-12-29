package web

import (
	"context"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// Whoever may patch Restores may stop a restore test; the stop of any other restore also needs the right to update the
// data set's store, as admission asks.
func TestOnlyARestoreTestStopsWithoutTheRightToUpdateTheStore(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("create", "selfsubjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		attrs := a.(ktesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).Spec.ResourceAttributes
		return true, &authorizationv1.SelfSubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: attrs.Verb == "patch" && attrs.Resource == "restores"}}, nil
	})
	for kind, may := range map[string]bool{statusview.RunTest: true, statusview.RunRestore: false} {
		v := &runPage{Set: &statusview.DataSet{Namespace: "shop", Name: "orders"}}
		v.Run = runView{Run: statusview.Run{Namespace: "shop", Name: "orders-1", Resource: "Restore", Kind: kind, Outcome: statusview.OutcomeRunning, Mode: api.ModeBeside}}
		v.stop(context.Background(), client, Jobs{Enabled: true, Origin: "https://console.example"}, place{}, "")
		if v.Stop == nil || v.Stop.May != may {
			t.Errorf("a stop of a %s run: %+v", kind, v.Stop)
		}
	}
}
