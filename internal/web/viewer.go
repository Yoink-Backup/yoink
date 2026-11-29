package web

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// viewer is the signed-in person as a cluster's API server sees them: the console has no identity of its own. Known is
// false when the cluster did not say, with Why.
type viewer struct {
	Known  bool
	User   string
	Groups []string
	Why    string
}

// readViewer asks the cluster who the caller is (SelfSubjectReview, which every signed-in identity may create).
func readViewer(ctx context.Context, core kubernetes.Interface) viewer {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	review, err := core.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return viewer{Why: err.Error()}
	}
	info := review.Status.UserInfo
	groups := slices.DeleteFunc(slices.Clone(info.Groups), func(g string) bool { return g == "system:authenticated" })
	slices.Sort(groups)
	return viewer{Known: true, User: info.Username, Groups: groups}
}

// right is one thing a person may or may not do in a scope, as its cluster's access review answers it.
type right struct {
	Label   string `json:"label"`
	Allowed bool   `json:"allowed"`
}

// rightChecks are the rights "What may I do?" names, by what they let a person do. Restoring beside the live data or
// switching an app needs the right to change that store, which differs per data set: its actions say so.
var rightChecks = []struct {
	label string
	attrs authorizationv1.ResourceAttributes
}{
	{"See data sets", authorizationv1.ResourceAttributes{Verb: "list", Group: api.Group, Resource: "datasets"}},
	{"See restores and restore tests", authorizationv1.ResourceAttributes{Verb: "list", Group: api.Group, Resource: "restores"}},
	{"See backups", authorizationv1.ResourceAttributes{Verb: "list", Group: api.Group, Resource: "backups"}},
	{"Read the logs of runs", authorizationv1.ResourceAttributes{Verb: "get", Resource: "pods", Subresource: "log"}},
	{"Start a backup or a restore test", authorizationv1.ResourceAttributes{Verb: "create", Group: api.Group, Resource: "backups"}},
	{"Request a restore", authorizationv1.ResourceAttributes{Verb: "create", Group: api.Group, Resource: "restores"}},
}

// readRights asks the cluster which of rightChecks the caller has in a namespace, or in every namespace.
func readRights(ctx context.Context, core kubernetes.Interface, namespace string) []right {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rights := make([]right, len(rightChecks))
	for i, check := range rightChecks {
		attrs := check.attrs
		attrs.Namespace = namespace
		rights[i] = right{check.label, mayAccess(ctx, core, attrs)}
	}
	return rights
}

// serveRights answers "What may I do?" for the person menu as JSON: the rights in the cluster and namespace asked for.
func serveRights(core func(token string) (kubernetes.Interface, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		namespace, valid := scopeNamespace(r.URL.Query())
		if !valid {
			writeError(w, http.StatusBadRequest)
			return
		}
		client, err := core(token)
		if err != nil {
			writeError(w, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(readRights(r.Context(), client, namespace))
	}
}
