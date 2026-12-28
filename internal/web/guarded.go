// The actions of two calls: the first reads and returns a plan with its confirmation, the second does what the plan says
// if nothing it is bound to changed. The console enforces it for its forms and its MCP tools alike, with the caller's
// sign-in for every read and write.
package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/online"
)

// guardedTimeout bounds what one plan reads.
const guardedTimeout = 30 * time.Second

// guarded does one cluster's actions of two calls.
type guarded struct {
	cluster string
	clients func(token string) (kubernetes.Interface, dynamic.Interface, error)
	confirm *confirmer
	// expected is the cluster admission must name for a Restore, on a fleet's console.
	expected string
	// kubeContext names the cluster in the commands a person finishes by hand with; the cluster's name when empty.
	kubeContext string
	// stopTimeout is how long a recover waits for the workloads it stopped to run no Pod.
	stopTimeout time.Duration
	// resourceOf discovers the resource of a store's kind with the caller's clients.
	resourceOf func(ctx context.Context, core kubernetes.Interface, apiVersion, kind string) metav1.APIResource
	// working holds the data sets this console recovers right now.
	working sync.Map
}

// caller is the clients of one request and who the API server says the caller is.
type caller struct {
	core      kubernetes.Interface
	dyn       dynamic.Interface
	user, uid string
}

func (g *guarded) caller(ctx context.Context, token string) (caller, error) {
	core, dyn, err := g.clients(token)
	if err != nil {
		return caller{}, err
	}
	review, err := core.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return caller{}, err
	}
	if review.Status.UserInfo.Username == "" {
		return caller{}, refuse(http.StatusForbidden, "The cluster does not say who you are.")
	}
	return caller{core, dyn, review.Status.UserInfo.Username, review.Status.UserInfo.UID}, nil
}

// binding is what a confirmation of the caller for an action on a point is bound to.
func (g *guarded) binding(c caller, action, namespace, dataSet, point string) binding {
	return binding{Action: action, User: c.user, UID: c.uid, Cluster: g.cluster, Namespace: namespace, DataSet: dataSet, Point: point}
}

// require refuses a caller without a right, naming it.
func require(ctx context.Context, core kubernetes.Interface, attrs authorizationv1.ResourceAttributes) error {
	if mayAccess(ctx, core, attrs) {
		return nil
	}
	resource := attrs.Resource
	if attrs.Name != "" {
		resource += "/" + attrs.Name
	}
	return refuse(http.StatusForbidden, "You may not "+attrs.Verb+" "+resource+" in namespace "+attrs.Namespace+".")
}

// validTarget refuses names no request of the cluster could carry.
func validTarget(namespace, dataSet, point string) error {
	if len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(dataSet)) != 0 ||
		point == "" || len(point) > 256 || strings.IndexFunc(point, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }) >= 0 {
		return refuse(http.StatusBadRequest, "Name a namespace, a data set and a recovery point's ID.")
	}
	return nil
}

// validReason refuses a second call without the person's reason.
func validReason(reason string, most int) error {
	if strings.TrimSpace(reason) == "" || utf8.RuneCountInString(reason) > most {
		return refuse(http.StatusBadRequest, "The person's reason is needed, in their words.")
	}
	return nil
}

// answer is the HTTP status and the words for an error of an action.
func answer(err error) (int, string) {
	var r refusal
	var preserved online.AlreadyPreservedError
	switch {
	case errors.As(err, &r):
		return r.code, r.message
	case errors.As(err, &preserved):
		return http.StatusConflict, preserved.Said() + "."
	case apierrors.IsUnauthorized(err):
		return http.StatusUnauthorized, "Your sign-in was not accepted. Sign in again."
	case apierrors.IsForbidden(err):
		return http.StatusForbidden, err.Error()
	case apierrors.IsNotFound(err):
		return http.StatusNotFound, err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "The cluster did not answer in time."
	default:
		return http.StatusConflict, err.Error()
	}
}

// datasetIdentity is the UID and generation of a DataSet, empty for one that is gone, whose points stay.
func datasetIdentity(ctx context.Context, dyn dynamic.Interface, namespace, name string) (string, int64, error) {
	ds, err := dyn.Resource(api.DataSets).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	return string(ds.GetUID()), ds.GetGeneration(), nil
}
