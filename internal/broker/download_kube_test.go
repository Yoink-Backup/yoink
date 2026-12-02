package broker_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/broker"
)

// The cluster's answer to a SubjectAccessReview: alice may get recoverypoints/download in web-app only.
func accessReviews(asked *[]authorizationv1.SubjectAccessReviewSpec) *kubefake.Clientset {
	core := kubefake.NewClientset()
	core.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		*asked = append(*asked, review.Spec)
		attrs := review.Spec.ResourceAttributes
		review.Status.Allowed = review.Spec.User == "alice" && attrs != nil && attrs.Namespace == "web-app" && attrs.Verb == "get" &&
			attrs.Group == archive.Group && attrs.Resource == archive.RecoveryPointResource && attrs.Subresource == archive.DownloadSubresource
		if !review.Status.Allowed {
			review.Status.Reason = "no RBAC rule allows it"
		}
		return true, review, nil
	})
	return core
}

// The broker asks the cluster about the person the archive API names, with their groups and extra attributes, for
// the point's subresource download in the point's namespace: allowed, refused, and refused in another namespace.
func TestTheBrokerAsksTheClusterWhetherThePersonMayDownload(t *testing.T) {
	var asked []authorizationv1.SubjectAccessReviewSpec
	k := broker.KubeDownloads{Core: brokerAPI.Kube(accessReviews(&asked))}
	alice := broker.DownloadUser{Name: "alice", UID: "u-1", Groups: []string{"operators"}, Extra: map[string][]string{"scopes": {"a"}}}
	if ok, _, err := k.MayDownload(context.Background(), alice, "web-app", "orders.20261202t210139z"); err != nil || !ok {
		t.Fatalf("alice in web-app: %v %v", ok, err)
	}
	got := asked[0]
	if got.UID != "u-1" || len(got.Groups) != 1 || got.Groups[0] != "operators" || got.Extra["scopes"][0] != "a" ||
		got.ResourceAttributes.Name != "orders.20261202t210139z" {
		t.Fatalf("the review asked: %+v", got)
	}
	if ok, reason, _ := k.MayDownload(context.Background(), broker.DownloadUser{Name: "bob"}, "web-app", "orders.20261202t210139z"); ok || reason == "" {
		t.Fatal("bob may download")
	}
	if ok, _, _ := k.MayDownload(context.Background(), alice, "shop", "orders.20261202t210139z"); ok {
		t.Fatal("alice may download in another namespace")
	}
}

// A download's record is an Event on the DataSet, which kubectl describe and the console find by its UID, naming who
// downloaded what of which point; a download that failed is a warning.
func TestADownloadIsRecordedAsAnEventOnItsDataSet(t *testing.T) {
	core := kubefake.NewClientset()
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/" + api.Version, "kind": "DataSet",
		"metadata": map[string]any{"name": "orders", "namespace": "web-app", "uid": "uid-orders"}}}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{api.DataSets: "DataSetList"}, ds)
	k := broker.KubeDownloads{Core: brokerAPI.Kube(core), Dyn: brokerAPI.Dynamic(dyn), Instance: "backup-broker-0"}
	when := time.Date(2026, 12, 2, 21, 30, 0, 0, time.UTC)
	for _, r := range []broker.DownloadRecord{
		{User: "alice", Cluster: "steel", Namespace: "web-app", DataSet: "orders", Run: "20261202t210139z", Path: "/point/database.dump", Offset: 0, Bytes: 2048, Time: when},
		{User: "alice", Cluster: "steel", Namespace: "web-app", DataSet: "orders", Run: "20261202t210139z", Bytes: 512, Time: when, Err: errors.New("a stored chunk is not as indexed")},
	} {
		if err := k.RecordDownload(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	events, _ := core.CoreV1().Events("web-app").List(context.Background(), metav1.ListOptions{})
	if len(events.Items) != 2 {
		t.Fatalf("%d Events", len(events.Items))
	}
	byReason := map[string]corev1.Event{}
	for _, e := range events.Items {
		byReason[e.Reason] = e
	}
	served, failed := byReason["PointDownloaded"], byReason["PointDownloadFailed"]
	if served.InvolvedObject.Kind != "DataSet" || served.InvolvedObject.Name != "orders" || served.InvolvedObject.UID != "uid-orders" ||
		served.Type != corev1.EventTypeNormal || served.ReportingController != "yoink-broker" || served.ReportingInstance != "backup-broker-0" ||
		!served.LastTimestamp.Time.Equal(when) {
		t.Fatalf("the download's Event: %+v", served)
	}
	for _, want := range []string{"alice", "steel", "web-app/orders", "20261202t210139z", "/point/database.dump", "2048 bytes"} {
		if !strings.Contains(served.Message, want) {
			t.Fatalf("the Event's message lacks %q: %s", want, served.Message)
		}
	}
	if failed.Type != corev1.EventTypeWarning || !strings.Contains(failed.Message, "all files") || !strings.Contains(failed.Message, "not as indexed") {
		t.Fatalf("the failed download's Event: %+v", failed)
	}
}
