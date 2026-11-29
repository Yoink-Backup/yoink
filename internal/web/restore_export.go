package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func restoreExport(cluster string, cfg *rest.Config, callerClient func(string) *http.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		namespace, name, uid := q.Get("namespace"), q.Get("name"), q.Get("uid")
		if err != nil || len(q) != 3 || len(q["namespace"]) != 1 || len(q["name"]) != 1 || len(q["uid"]) != 1 || len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 || uid == "" || len(uid) > 128 {
			writeError(w, http.StatusBadRequest)
			return
		}
		client, err := dynamic.NewForConfigAndClient(cfg, callerClient(token))
		if err != nil {
			writeError(w, http.StatusInternalServerError)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		o, err := client.Resource(api.Restores).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsUnauthorized(err):
			writeError(w, http.StatusUnauthorized)
			return
		case apierrors.IsForbidden(err):
			writeError(w, http.StatusForbidden)
			return
		case apierrors.IsNotFound(err):
			writeError(w, http.StatusNotFound)
			return
		case err != nil:
			writeError(w, http.StatusBadGateway)
			return
		}
		export, err := api.ExportRestore(o)
		if err != nil || export.Metadata.UID != uid || export.Metadata.Namespace != namespace || export.Metadata.Name != name || export.Spec.Authorization.Cluster != cluster {
			writeError(w, http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.restore.json"`)
		_ = json.NewEncoder(w).Encode(export)
	}
}
