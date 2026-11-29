package broker_test

import (
	"context"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/broker"
)

func reviewing(status authenticationv1.TokenReviewStatus) *kubefake.Clientset {
	core := kubefake.NewClientset()
	core.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		review := a.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		if len(review.Spec.Audiences) != 1 || review.Spec.Audiences[0] != "backup-broker" {
			status = authenticationv1.TokenReviewStatus{}
		}
		review.Status = status
		return true, review, nil
	})
	return core
}

func TestTheReviewerTakesTheNamespaceFromTheToken(t *testing.T) {
	core := reviewing(authenticationv1.TokenReviewStatus{
		Authenticated: true, Audiences: []string{"backup-broker"},
		User: authenticationv1.UserInfo{Username: "system:serviceaccount:web-app:backup-worker"},
	})
	ns, sa, err := broker.KubeReviewer{Core: brokerAPI.Kube(core), Audience: "backup-broker"}.Review(context.Background(), "t")
	if err != nil || ns != "web-app" || sa != "backup-worker" {
		t.Fatalf("%s %s %v", ns, sa, err)
	}
}

func TestTheReviewerRefusesWhatIsNoServiceAccountOfTheBrokersAudience(t *testing.T) {
	for name, status := range map[string]authenticationv1.TokenReviewStatus{
		"unauthenticated": {Authenticated: false},
		"another audience": {Authenticated: true, Audiences: []string{"https://kubernetes.default.svc"},
			User: authenticationv1.UserInfo{Username: "system:serviceaccount:web-app:backup-worker"}},
		"a person": {Authenticated: true, Audiences: []string{"backup-broker"}, User: authenticationv1.UserInfo{Username: "oidc:someone"}},
	} {
		if _, _, err := (broker.KubeReviewer{Core: brokerAPI.Kube(reviewing(status)), Audience: "backup-broker"}).Review(context.Background(), "t"); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}
