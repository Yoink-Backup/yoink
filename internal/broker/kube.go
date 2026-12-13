package broker

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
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
		return "", "", ReviewUnavailable{fmt.Errorf("token review: %w", err)}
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

// KubeDownloads asks the cluster about downloads with a SubjectAccessReview and records them as Events on their
// DataSets.
type KubeDownloads struct {
	Core kubernetes.Interface
	// Dyn reads a DataSet's UID, by which kubectl describe and the console find its Events.
	Dyn dynamic.Interface
	// Instance names the broker's replica in the Events it writes.
	Instance string
}

// MayDownload asks whether the person may get the point's subresource download in its namespace.
func (k KubeDownloads) MayDownload(ctx context.Context, user DownloadUser, namespace, point string) (bool, string, error) {
	extra := map[string]authorizationv1.ExtraValue{}
	for key, values := range user.Extra {
		extra[key] = values
	}
	review, err := k.Core.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: user.Name, UID: user.UID, Groups: user.Groups, Extra: extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: namespace, Verb: "get", Group: archive.Group,
				Resource: archive.RecoveryPointResource, Subresource: archive.DownloadSubresource, Name: point},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, "", fmt.Errorf("subject access review: %w", err)
	}
	if review.Status.EvaluationError != "" && !review.Status.Allowed {
		return false, review.Status.EvaluationError, nil
	}
	return review.Status.Allowed && !review.Status.Denied, review.Status.Reason, nil
}

// RecordDownload writes the download's Event on its DataSet: who downloaded which file of which point, how much.
func (k KubeDownloads) RecordDownload(ctx context.Context, r DownloadRecord) error {
	ref := corev1.ObjectReference{APIVersion: api.DataSets.GroupVersion().String(), Kind: "DataSet", Namespace: r.Namespace, Name: r.DataSet}
	if k.Dyn != nil {
		if live, err := k.Dyn.Resource(api.DataSets).Namespace(r.Namespace).Get(ctx, r.DataSet, metav1.GetOptions{}); err == nil {
			ref.UID = live.GetUID()
		}
	}
	what := "all files"
	if r.Path != "" {
		what = r.Path
	}
	reason, kind := "PointDownloaded", corev1.EventTypeNormal
	message := fmt.Sprintf("%s downloaded %s of point %s of %s/%s in cluster %s: %d bytes from offset %d", r.User, what, r.Run,
		r.Namespace, r.DataSet, r.Cluster, r.Bytes, r.Offset)
	if r.Err != nil {
		reason, kind = "PointDownloadFailed", corev1.EventTypeWarning
		message += ", then failed: " + r.Err.Error()
	}
	when := metav1.NewTime(r.Time)
	_, err := k.Core.CoreV1().Events(r.Namespace).Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: eventName(r), Namespace: r.Namespace},
		InvolvedObject: ref, Reason: reason, Type: kind, Message: fit(message, 1024),
		Source:         corev1.EventSource{Component: "yoink-broker"},
		FirstTimestamp: when, LastTimestamp: when, Count: 1,
		Action: "Download", ReportingController: "yoink-broker", ReportingInstance: k.Instance,
	}, metav1.CreateOptions{})
	return err
}

// eventName names a download's Event as the API server's recorders name theirs, after its object and time, with a
// random part, so two downloads at once each have one.
func eventName(r DownloadRecord) string {
	random := make([]byte, 4)
	_, _ = rand.Read(random)
	return fmt.Sprintf("%s.%x.%x", r.DataSet[:min(len(r.DataSet), 200)], r.Time.UnixNano(), random)
}

// fit cuts a message to at most n bytes.
func fit(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n-3], "") + "..."
}
