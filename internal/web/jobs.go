package web

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/online"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

const (
	requestPointDrill  = "request-point-drill"
	requestPointBeside = "request-point-beside"
	stopRun            = "stop-run"
)

func pointMode(kind string) string {
	switch kind {
	case requestPointDrill:
		return api.ModeDrill
	case requestPointBeside:
		return api.ModeBeside
	default:
		return ""
	}
}

type jobRequest struct {
	sourceUID        string
	sourceGeneration int64
	Point            string `json:"point,omitempty"`
	RequestName      string `json:"requestName,omitempty"`
	Namespace        string `json:"namespace"`
	DataSet          string `json:"dataSet"`
	Kind             string `json:"kind"`
	// Reason is why the person asks, in their words; Run is the Backup or Restore a stop names.
	Reason string `json:"reason,omitempty"`
	Run    string `json:"run,omitempty"`
}

type jobStarter func(context.Context, string, jobRequest) (string, int)

func jobHandler(start jobStarter, origin string, here place, page *template.Template, who func(context.Context, string) viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		origins := r.Header.Values("Origin")
		if (origin == "" && len(origins) != 0) || (origin != "" && (len(origins) != 1 || origins[0] != origin)) {
			writeError(w, http.StatusForbidden)
			return
		}
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		var req jobRequest
		// room for a reason of the most characters the CRDs allow, percent-encoded, beside the other fields
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		switch {
		case origin == "" && err == nil && mediaType == "application/json":
			d := json.NewDecoder(r.Body)
			d.DisallowUnknownFields()
			if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF {
				writeError(w, http.StatusBadRequest)
				return
			}
		case origin != "" && err == nil && mediaType == "application/x-www-form-urlencoded":
			if err := r.ParseForm(); err != nil || len(r.PostForm["namespace"]) != 1 ||
				len(r.PostForm["dataSet"]) != 1 || len(r.PostForm["kind"]) != 1 {
				writeError(w, http.StatusBadRequest)
				return
			}
			req = jobRequest{Namespace: r.PostForm.Get("namespace"), DataSet: r.PostForm.Get("dataSet"), Kind: r.PostForm.Get("kind")}
			// every action takes the person's reason; the counts below are of the other fields
			if reasons, given := r.PostForm["reason"]; given {
				if len(reasons) != 1 {
					writeError(w, http.StatusBadRequest)
					return
				}
				req.Reason = reasons[0]
				r.PostForm.Del("reason")
			}
			if req.Kind == stopRun {
				if len(r.PostForm) != 4 || len(r.PostForm["run"]) != 1 {
					writeError(w, http.StatusBadRequest)
					return
				}
				req.Run = r.PostForm.Get("run")
			} else if pointMode(req.Kind) != "" {
				req.sourceUID = r.PostForm.Get("sourceUID")
				req.sourceGeneration, err = strconv.ParseInt(r.PostForm.Get("sourceGeneration"), 10, 64)
				if len(r.PostForm) != 7 || len(r.PostForm["point"]) != 1 || len(r.PostForm["requestName"]) != 1 ||
					len(r.PostForm["sourceUID"]) != 1 || req.sourceUID == "" || len(r.PostForm["sourceGeneration"]) != 1 || err != nil || req.sourceGeneration < 1 {
					writeError(w, http.StatusBadRequest)
					return
				}
				req.Point = r.PostForm.Get("point")
				req.RequestName = r.PostForm.Get("requestName")
			} else if len(r.PostForm) != 3 {
				writeError(w, http.StatusBadRequest)
				return
			}
		default:
			writeError(w, http.StatusUnsupportedMediaType)
			return
		}
		// the page a form returns to: its view in the scope it was sent from
		scope := ""
		if origin != "" && r.URL.RawQuery != "" {
			query, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil || len(query) != 1 || len(query["namespace"]) != 1 ||
				!statusview.ValidNamespace(req.Namespace) || query.Get("namespace") != req.Namespace {
				writeError(w, http.StatusBadRequest)
				return
			}
			scope = req.Namespace
		}
		returnTo := func(view, fragment string) string { return here.listHref(view, here.Cluster, scope, nil, fragment) }
		name, code := start(r.Context(), token, req)
		if origin != "" && pointMode(req.Kind) != "" && code == http.StatusConflict {
			links := struct {
				Frame                    frame
				Source, Restore, DataSet string
			}{Source: returnTo("datasets", "dataset-"+req.Namespace+"/"+req.DataSet), DataSet: req.Namespace + "/" + req.DataSet,
				Frame: here.frameOf("runs", here.Cluster, req.Namespace, nil, who(r.Context(), token))}
			if name != "" {
				links.Restore = here.runHref(here.Cluster, req.Namespace, name)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(code)
			_ = page.ExecuteTemplate(w, "point-conflict", links)
			return
		}
		if code != http.StatusCreated && code != http.StatusAccepted {
			writeError(w, code)
			return
		}
		if origin != "" {
			switch {
			case req.Kind == stopRun:
				http.Redirect(w, r, here.runHref(here.Cluster, req.Namespace, name), http.StatusSeeOther)
			case pointMode(req.Kind) != "":
				http.Redirect(w, r, here.runHref(here.Cluster, req.Namespace, name), http.StatusSeeOther)
			default:
				// a backup or restore test now: its run's page
				http.Redirect(w, r, here.runHref(here.Cluster, req.Namespace, name), http.StatusSeeOther)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		result := map[string]any{"namespace": req.Namespace, "name": name}
		if pointMode(req.Kind) != "" {
			result["requestedPoint"] = req.Point
		}
		_ = json.NewEncoder(w).Encode(result)
	}
}

func manualJobs(cluster, kubectl string, cfg *rest.Config, callerClient func(string) *http.Client, fleet bool) jobStarter {
	var expectedCluster string
	if fleet {
		expectedCluster = cluster
	}
	return func(ctx context.Context, token string, req jobRequest) (string, int) {
		// a restore beside the live data needs the person's reason: a bad request without one, before anything is asked
		// of the cluster
		if online.ReasonTooLong(req.Reason) || (needsReason(req.Kind) && strings.TrimSpace(req.Reason) == "") {
			return "", http.StatusBadRequest
		}
		if req.Kind == stopRun {
			return stop(ctx, cfg, callerClient(token), req)
		}
		if req.Run != "" {
			return "", http.StatusBadRequest
		}
		if mode := pointMode(req.Kind); mode != "" {
			return submitPoint(ctx, cfg, callerClient(token), req, mode, expectedCluster)
		}
		if req.Point != "" || req.RequestName != "" {
			return "", http.StatusBadRequest
		}
		if len(validation.IsDNS1123Label(req.Namespace)) != 0 || len(validation.IsDNS1123Label(req.DataSet)) != 0 ||
			(req.Kind != api.KindBackup && req.Kind != api.KindTest) {
			return "", http.StatusBadRequest
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		dyn, err := dynamic.NewForConfigAndClient(cfg, callerClient(token))
		if err != nil {
			return "", http.StatusInternalServerError
		}
		env := online.Env{Dyn: dyn, Now: time.Now}
		kind := req.Kind
		if kind == api.KindTest {
			kind = "restore-test"
		}
		started, err := env.StartRun(ctx, req.Namespace+"/"+req.DataSet, kind, req.Reason)
		name := started.Name
		switch {
		case err == nil:
			return name, http.StatusCreated
		case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
			return "", http.StatusForbidden
		case errors.Is(err, online.ErrNotProcedure):
			return "", http.StatusNotFound
		default:
			return "", http.StatusConflict
		}
	}
}

// stop asks the platform to stop a running Backup or procedure Restore with the caller's identity (online.StopRun).
func stop(ctx context.Context, cfg *rest.Config, client *http.Client, req jobRequest) (string, int) {
	if len(validation.IsDNS1123Label(req.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(req.Run)) != 0 || req.DataSet != "" ||
		req.Point != "" || req.RequestName != "" {
		return "", http.StatusBadRequest
	}
	dyn, err := dynamic.NewForConfigAndClient(cfg, client)
	if err != nil {
		return "", http.StatusInternalServerError
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err = online.StopRun(ctx, dyn, req.Namespace, req.Run, req.Reason)
	switch {
	case err == nil:
		return req.Run, http.StatusAccepted
	case errors.Is(err, online.ErrNoRun):
		return "", http.StatusNotFound
	case apierrors.IsForbidden(err):
		return "", http.StatusForbidden
	case apierrors.IsUnauthorized(err):
		return "", http.StatusUnauthorized
	case apierrors.IsInvalid(err):
		return "", http.StatusUnprocessableEntity
	default:
		return "", http.StatusConflict
	}
}

func submitPoint(ctx context.Context, cfg *rest.Config, client *http.Client, req jobRequest, mode, expectedCluster string) (string, int) {
	point := online.PointRequest{ExpectedCluster: expectedCluster, Namespace: req.Namespace, DataSet: req.DataSet, Name: req.RequestName, Mode: mode, Point: req.Point, Reason: req.Reason, DataSetUID: req.sourceUID, DataSetGeneration: req.sourceGeneration}
	if point.Validate() != nil {
		return "", http.StatusBadRequest
	}
	dyn, err := dynamic.NewForConfigAndClient(cfg, client)
	if err != nil {
		return "", http.StatusInternalServerError
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	name, err := point.Create(ctx, dyn)
	switch {
	case err == nil:
		return name, http.StatusCreated
	case apierrors.IsForbidden(err):
		return "", http.StatusForbidden
	case apierrors.IsUnauthorized(err):
		return "", http.StatusUnauthorized
	case apierrors.IsAlreadyExists(err):
		return req.RequestName, http.StatusConflict
	case apierrors.IsConflict(err), errors.Is(err, online.ErrNoPoint):
		return "", http.StatusConflict
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return "", http.StatusBadRequest
	case apierrors.IsNotFound(err):
		return "", http.StatusNotFound
	default:
		return "", http.StatusServiceUnavailable
	}
}

// browserControls are the actions the caller may start on a data set: a point restore.
type browserControls struct {
	PointRestore bool
}

func jobControls(ctx context.Context, cfg *rest.Config, client *http.Client, sets []statusview.DataSet) map[string]browserControls {
	core, err := kubernetes.NewForConfigAndClient(cfg, client)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	allowed := map[string]browserControls{}
	resources := map[string][]metav1.APIResource{}
	createRestore := map[string]bool{}
	for _, set := range sets {
		allowed[set.Namespace+"/"+set.Name] = browserControls{PointRestore: mayRequestPoint(ctx, core, set, resources, createRestore)}
	}
	return allowed
}

func mayRequestPoint(ctx context.Context, core kubernetes.Interface, set statusview.DataSet, resources map[string][]metav1.APIResource, createRestore map[string]bool) bool {
	if set.Binding.State != "Registered" {
		return false
	}
	restore := discoverKind(ctx, core, resources, api.Group+"/v1alpha2", "Restore")
	if restore.Name != "restores" || !restore.Namespaced {
		return false
	}
	if _, ok := createRestore[set.Namespace]; !ok {
		createRestore[set.Namespace] = mayAccess(ctx, core, authorizationv1.ResourceAttributes{Namespace: set.Namespace, Verb: "create", Group: api.Group, Version: "v1alpha2", Resource: "restores"})
	}
	if !createRestore[set.Namespace] {
		return false
	}
	subject := set.Binding.Subject
	resource := discoverKind(ctx, core, resources, subject.APIVersion, subject.Kind)
	if resource.Name == "" || subject.Name == "" {
		return false
	}
	gv, _ := schema.ParseGroupVersion(subject.APIVersion)
	attrs := authorizationv1.ResourceAttributes{Verb: "update", Group: gv.Group, Version: gv.Version, Resource: resource.Name, Name: subject.Name}
	if resource.Namespaced {
		attrs.Namespace = set.Namespace
	}
	return mayAccess(ctx, core, attrs)
}

// discoverKind caches only this caller's discovery within one rendering of the board.
func discoverKind(ctx context.Context, core kubernetes.Interface, cache map[string][]metav1.APIResource, version, kind string) metav1.APIResource {
	gv, err := schema.ParseGroupVersion(version)
	if err != nil || len(validation.IsDNS1123Label(gv.Version)) != 0 || (gv.Group != "" && len(validation.IsDNS1123Subdomain(gv.Group)) != 0) {
		return metav1.APIResource{}
	}
	resources, ok := cache[version]
	if !ok {
		path := "/apis/" + version
		if gv.Group == "" {
			path = "/api/" + gv.Version
		}
		var list metav1.APIResourceList
		if err := core.Discovery().RESTClient().Get().AbsPath(path).Do(ctx).Into(&list); err == nil && list.GroupVersion == version {
			resources = list.APIResources
		}
		cache[version] = resources
	}
	for _, r := range resources {
		if r.Kind == kind && !strings.Contains(r.Name, "/") {
			return r
		}
	}
	return metav1.APIResource{}
}

func mayAccess(ctx context.Context, core kubernetes.Interface, attrs authorizationv1.ResourceAttributes) bool {
	review, err := core.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs},
	}, metav1.CreateOptions{})
	return err == nil && review.Status.Allowed && !review.Status.Denied && review.Status.EvaluationError == ""
}
