package broker_test

import (
	"context"
	"errors"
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

// A TokenReview that fails (the API server timed out or is unavailable) says nothing of the token: the reviewer reports
// it as ReviewUnavailable, which the broker answers with 503, not as a refused token.
func TestAReviewThatFailsIsUnavailableNotARefusal(t *testing.T) {
	core := kubefake.NewClientset()
	core.PrependReactor("create", "tokenreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("etcdserver: request timed out")
	})
	_, _, err := broker.KubeReviewer{Core: brokerAPI.Kube(core), Audience: "backup-broker"}.Review(context.Background(), "t")
	if !errors.As(err, &broker.ReviewUnavailable{}) {
		t.Fatalf("a failed review is %v", err)
	}
	_, _, err = broker.KubeReviewer{Core: brokerAPI.Kube(reviewing(authenticationv1.TokenReviewStatus{})), Audience: "backup-broker"}.Review(context.Background(), "t")
	if err == nil || errors.As(err, &broker.ReviewUnavailable{}) {
		t.Fatalf("a refused token is %v", err)
	}
}
