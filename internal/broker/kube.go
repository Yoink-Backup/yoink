package broker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// KubeReviewer checks a token with the API server's TokenReview, for the broker's audience only.
type KubeReviewer struct {
	Core     kubernetes.Interface
	Audience string
}

// Review returns the namespace and ServiceAccount of a valid token.
func (k KubeReviewer) Review(ctx context.Context, token string) (string, string, error) {
	review, err := k.Core.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{k.Audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", "", fmt.Errorf("token review: %w", err)
	}
	if !review.Status.Authenticated || !slices.Contains(review.Status.Audiences, k.Audience) {
		return "", "", errors.New("not authenticated for the broker's audience")
	}
	rest, ok := strings.CutPrefix(review.Status.User.Username, "system:serviceaccount:")
	namespace, account, ok2 := strings.Cut(rest, ":")
	if !ok || !ok2 || namespace == "" || account == "" {
		return "", "", errors.New("the token is no ServiceAccount's")
	}
	return namespace, account, nil
}
