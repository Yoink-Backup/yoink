// Package restoreadmission checks procedure-based Restore requests against the caller's actual Kubernetes permissions.
package restoreadmission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
)

// Handler serves the admission routes for isolated, point-pinned Restores. A person may restore what they may update, and
// test a restore of what they may create Restores for: a restore test never touches the live data and keeps nothing.
// The scheduler (the coordinator's ServiceAccount, empty for none) requests the tiers' restore tests under its own
// authority: restore tests only, which restore into a private target and never touch the live data. imports resolves
// the ClusterBackupImports a Restore into from another cluster's backups names; nil refuses every such Restore.
func Handler(resolve func(context.Context, string, string) (enrollment.RestoreSource, error), targets TargetResolver, imports ImportResolver, reviews authorizationclient.SubjectAccessReviewInterface, requireBinding bool, scheduler string) http.Handler {
	reviewRequest := func(mutate bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var review admissionv1.AdmissionReview
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil || json.Unmarshal(raw, &review) != nil || review.APIVersion != "admission.k8s.io/v1" || review.Kind != "AdmissionReview" || review.Request == nil || review.Request.UID == "" {
				http.Error(w, "invalid AdmissionReview", http.StatusBadRequest)
				return
			}
			req := review.Request
			response := &admissionv1.AdmissionResponse{UID: req.UID, Result: &metav1.Status{Code: http.StatusForbidden, Message: "Restore requires a current, unambiguous DataSet and permission to update its subject."}}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			if obj, ok := requestedRestore(req); ok && (!mutate || req.Operation == admissionv1.Create) {
				source, err := resolve(ctx, req.Namespace, obj.spec.DataSetRef.Name)
				// a point restores into its store only: a client offers the restore once the store exists again
				var missing enrollment.MissingStoreError
				if errors.As(err, &missing) {
					response.Result.Message = missing.Error()
				}
				// the points of an External DataSet restore only when its policy and procedure say how, and only as a
				// copy at their maker
				var observed enrollment.NotRestorableError
				if errors.As(err, &observed) {
					response.Result.Message = observed.Error()
				}
				if err == nil && source.External && obj.spec.Mode != api.ModeDrill && obj.spec.Mode != api.ModeBeside {
					err = errExternalMode
					response.Result.Message = err.Error()
				}
				// the scheduler, and only it, records a tier rule when it requests a restore test; an update keeps the
				// spec, so whoever may update Restores may change a scheduled restore test's metadata
				// the same for a replacement check (replacements.go of the coordinator): a restore test that records the
				// procedure or runtime whose replacement it proves, and never besides a tier rule
				// and the same for a change test (change_tests.go of the coordinator): a restore test that records the
				// digest it proves and the platform image its steps run with, which nobody else may name
				byScheduler := scheduler != "" && req.UserInfo.Username == scheduler
				ruled, checked, changed := obj.spec.Schedule != (tierRule{}), obj.spec.ReplacementCheck != (replacementCheck{}), obj.spec.ChangeTest != (changeTest{})
				records := 0
				for _, set := range []bool{ruled, checked, changed} {
					if set {
						records++
					}
				}
				// a change test recovers over the store only of a DataSet that opted in to it
				fixtureRecover := obj.spec.Mode == api.ModeRecover && changed && source.ChangeTestRecover
				scheduled := byScheduler && (obj.spec.Mode == api.ModeDrill || fixtureRecover) && records == 1
				recorded := req.Operation != admissionv1.Create || byScheduler == (records > 0)
				if err == nil && recorded &&
					(scheduled || (!byScheduler && (obj.spec.Mode == api.ModeDrill || mayRestore(ctx, reviews, req, source.ResourceAttributes)))) && explained(obj.spec, req.Operation) {
					target, refused := intoTarget(ctx, obj.spec, req, source, targets, reviews)
					if obj.spec.Import != (importRef{}) {
						target, refused = importTarget(ctx, obj.spec, req, source, imports, reviews)
					}
					if refused == nil {
						refused = refusedBeside(ctx, obj.spec, req, source, reviews)
					}
					if refused == nil {
						refused = refusedRecover(obj.spec, req, source)
					}
					if refused != nil {
						if !errors.Is(refused, errNoTarget) {
							response.Result.Message = refused.Error()
						}
					} else if bindRequest(req, source, target, obj.spec, requireBinding, mutate, response) {
						response.Allowed = true
						response.Result = nil
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: response})
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /validate-restore", reviewRequest(false))
	if requireBinding {
		mux.HandleFunc("POST /bind-restore", reviewRequest(true))
	}
	return mux
}

// A previous, unbound request may still receive metadata updates. Its immutable spec can never acquire a binding later.
// A bound request names its data set's identity, the store its DataSet protects: the coordinator restores a point of
// that identity only, whichever registration of it took the point.
func bindRequest(req *admissionv1.AdmissionRequest, source enrollment.RestoreSource, target enrollment.TargetStore, spec procedureSpec, required, mutate bool, response *admissionv1.AdmissionResponse) bool {
	dataSet, actual := spec.DataSetRef.Name, spec.Authorization
	empty := actual == (api.RestoreAuthorization{})
	if !required || (req.Operation == admissionv1.Update && empty) {
		return empty
	}
	id := source.Identity
	if source.Cluster == "" || source.DataSetUID == "" || source.DataSetGeneration < 1 || source.SubjectUID == "" ||
		id.Cluster != source.Cluster || id.Namespace != req.Namespace || id.APIVersion == "" || id.Kind == "" || id.Name == "" {
		return false
	}
	expected := api.RestoreAuthorization{
		Cluster: source.Cluster, Store: api.StoreRef{APIVersion: id.APIVersion, Kind: id.Kind, Name: id.Name},
		DataSetUID: string(source.DataSetUID), DataSetGeneration: source.DataSetGeneration, SubjectUID: string(source.SubjectUID),
		RequestedBy: req.UserInfo.Username, RequesterUID: req.UserInfo.UID,
	}
	if spec.Mode == api.ModeInto {
		expected.Target, expected.TargetUID = spec.Target, string(target.UID)
		if spec.Import != (importRef{}) {
			// an import restores into the DataSet's own store
			expected.Target = api.StoreRef{APIVersion: id.APIVersion, Kind: id.Kind, Name: id.Name}
		}
	}
	if req.Operation == admissionv1.Update {
		// The authenticated updater may differ from the original requester. requestedRestore enforces immutability.
		if actual.RequestedBy == "" {
			return false
		}
		expected.RequestedBy, expected.RequesterUID = actual.RequestedBy, actual.RequesterUID
		if spec.Mode == api.ModeInto {
			if actual.TargetUID == "" {
				return false
			}
			expected.TargetUID = actual.TargetUID
		}
	}
	if actual == expected {
		return true
	}
	if !mutate || !empty {
		return false
	}
	// the Restore becomes its DataSet's child, so Argo CD shows it under the DataSet and deleting the DataSet removes it
	yes := true
	owner := []metav1.OwnerReference{{APIVersion: api.Group + "/" + api.Version, Kind: "DataSet", Name: dataSet, UID: source.DataSetUID, Controller: &yes}}
	patch, err := json.Marshal([]map[string]any{
		{"op": "add", "path": "/spec/authorization", "value": expected},
		{"op": "add", "path": "/metadata/ownerReferences", "value": owner},
	})
	if err != nil {
		return false
	}
	kind := admissionv1.PatchTypeJSONPatch
	response.PatchType = &kind
	response.Patch = patch
	return true
}

// mayRestore asks Kubernetes whether the requester may update the store: the right every Restore but a restore test
// needs. A restore test needs only the right to create Restores, which Kubernetes checked before the webhook.
func mayRestore(ctx context.Context, reviews authorizationclient.SubjectAccessReviewInterface, req *admissionv1.AdmissionRequest, attrs authorizationv1.ResourceAttributes) bool {
	user := req.UserInfo
	spec := authorizationv1.SubjectAccessReviewSpec{User: user.Username, UID: user.UID, Groups: user.Groups, ResourceAttributes: &attrs, Extra: map[string]authorizationv1.ExtraValue{}}
	for k, v := range user.Extra {
		spec.Extra[k] = authorizationv1.ExtraValue(v)
	}
	decision, err := reviews.Create(ctx, &authorizationv1.SubjectAccessReview{Spec: spec}, metav1.CreateOptions{})
	return err == nil && decision.Status.Allowed && !decision.Status.Denied && decision.Status.EvaluationError == ""
}

func requestedRestore(r *admissionv1.AdmissionRequest) (boundRequest, bool) {
	version := r.Resource.Version
	switch r.Operation {
	case admissionv1.Create:
		if version != "v1alpha2" {
			return boundRequest{}, false
		}
	case admissionv1.Update:
		if version != api.Version {
			return boundRequest{}, false
		}
	default:
		return boundRequest{}, false
	}
	if r.Kind != (metav1.GroupVersionKind{Group: api.Group, Version: version, Kind: "Restore"}) ||
		r.Resource != (metav1.GroupVersionResource{Group: api.Group, Version: version, Resource: "restores"}) || r.SubResource != "" ||
		r.UserInfo.Username == "" || r.UserInfo.Username == "system:anonymous" || len(validation.IsDNS1123Label(r.Namespace)) != 0 {
		return boundRequest{}, false
	}
	current, ok := decodeRequest(r.Object.Raw, r)
	if !ok {
		return boundRequest{}, false
	}
	if r.Operation == admissionv1.Update {
		old, ok := decodeRequest(r.OldObject.Raw, r)
		// an update keeps the request, but for one stop added to it
		if ok && old.spec.Stop == (runStop{}) {
			old.spec.Stop = current.spec.Stop
		}
		if !ok || current != old || current.uid == "" || r.Name == "" {
			return boundRequest{}, false
		}
	}
	return current, true
}

type procedureSpec struct {
	Authorization    api.RestoreAuthorization
	DataSetRef       struct{ Name string }
	RecoveryPointRef struct{ ID string }
	Target           api.StoreRef
	Mode             string
	Reason           string
	Schedule         tierRule
	ReplacementCheck replacementCheck
	ChangeTest       changeTest
	Stop             runStop
	Import           importRef
	FinalPoint       string
}

// importRef is a Restore's import (api.RestoreImport): the ClusterBackupImport, the other cluster's data set it lists
// and that data set's point.
type importRef struct {
	Name, DataSet, Point string
}

// replacementCheck is the procedure or runtime generation a replacement check's restore test proves (api's
// RestoreReplacementCheck): only the scheduler writes one.
type replacementCheck struct {
	Kind, Namespace, Name, Replaced, Which string
	Generation                             int64
}

// changeTest is the content digest a change test's restore test proves and the platform image its steps run with (api's
// RestoreChangeTest): only the scheduler writes one, since the image runs the platform's program.
type changeTest struct {
	Digest, StepImage string
}

// runStop is a person's stop of a running procedure Restore (api.RunStop): added once, by an update, which the API
// server's policies stamp and check (charts/backup yoink-run-stops); the reviewer checks the
// right to restore, which a restore test's stop does not need.
type runStop struct {
	RequestedBy string
	Reason      string
}

// tierRule is the tier rule a scheduled restore test records (api.RunSchedule): only the scheduler writes one, and its
// every restore test carries one, so who started a restore test is a fact.
type tierRule struct {
	Slot   string
	Tier   string
	Rule   int
	Every  string
	Select string
	Site   string
	Covers coveredTests
}

// coveredTests are the other selections a restore test stands for (api.RunSchedule's Covers), as JSON: a procedureSpec
// stays comparable, and an update cannot change them unseen.
type coveredTests string

func (c *coveredTests) UnmarshalJSON(raw []byte) error {
	var tests []api.CoveredTest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tests); err != nil || len(tests) == 0 {
		*c = ""
		return err
	}
	canonical, err := json.Marshal(tests)
	*c = coveredTests(canonical)
	return err
}

// maxReason is the longest reason a person gives, as the CRD declares it.
const maxReason = 1024

// explained reports whether a new request gives the reason its mode needs: a restore beside the live data needs one, a
// restore test may give one. A retained request's reason was checked when it was made.
func explained(spec procedureSpec, op admissionv1.Operation) bool {
	if len(spec.Reason) > maxReason {
		return false
	}
	return op != admissionv1.Create || (spec.Mode != api.ModeBeside && spec.Mode != api.ModeInto && spec.Mode != api.ModeRecover) || strings.TrimSpace(spec.Reason) != ""
}

// refusedRecover refuses a new recover of a kind whose procedure does not declare recover: a recover overwrites the
// data set's own subject, which only a procedure that says how, and what it loses, may do. The requester's right to
// update the subject was checked with the DataSet. A retained request was checked when it was made.
func refusedRecover(spec procedureSpec, req *admissionv1.AdmissionRequest, source enrollment.RestoreSource) error {
	if req.Operation != admissionv1.Create || spec.Mode != api.ModeRecover {
		return nil
	}
	if !source.RecoverAllowed {
		return enrollment.RecoverRefusedError{Procedure: source.Procedure}
	}
	return nil
}

// refusedBeside refuses a new restore beside the live data of a kind whose procedure does not declare beside: beside
// suits only data that is inert without its app. It creates a new store of the data set's kind in its namespace for
// the person, so it also refuses one whose requester may not create that kind there. A retained request was checked
// when it was made.
func refusedBeside(ctx context.Context, spec procedureSpec, req *admissionv1.AdmissionRequest, source enrollment.RestoreSource, reviews authorizationclient.SubjectAccessReviewInterface) error {
	if req.Operation != admissionv1.Create || spec.Mode != api.ModeBeside {
		return nil
	}
	if !source.BesideAllowed {
		return enrollment.BesideRefusedError{Procedure: source.Procedure}
	}
	if source.External {
		// the copy of an external point is made at the points' maker: no store is created in the cluster
		return nil
	}
	create := source.ResourceAttributes
	create.Verb, create.Name = "create", ""
	if !mayRestore(ctx, reviews, req, create) {
		return errNoBesideStore
	}
	return nil
}

// errExternalMode refuses a restore of an external point that is neither a restore test nor beside.
var errExternalMode = errors.New("an external point restores as a copy at its maker, in a restore test or beside the store, never into a store")

// errNoBesideStore refuses a restore beside whose requester may not create a store of the data set's kind.
var errNoBesideStore = errors.New("a restore beside creates a new store of the data set's kind in its namespace, which its requester may not create")

type boundRequest struct {
	spec procedureSpec
	uid  string
}

func decodeRequest(raw []byte, r *admissionv1.AdmissionRequest) (boundRequest, bool) {
	var object struct {
		metav1.TypeMeta
		Metadata metav1.ObjectMeta
		Spec     json.RawMessage
	}
	if json.Unmarshal(raw, &object) != nil || object.APIVersion != api.Group+"/"+r.Resource.Version || object.Kind != "Restore" || object.Metadata.Namespace != r.Namespace || (r.Name != "" && object.Metadata.Name != r.Name) {
		return boundRequest{}, false
	}
	var spec procedureSpec
	dec := json.NewDecoder(bytes.NewReader(object.Spec))
	dec.DisallowUnknownFields()
	if dec.Decode(&spec) != nil || len(validation.IsDNS1123Subdomain(spec.DataSetRef.Name)) != 0 ||
		len(spec.RecoveryPointRef.ID) > 256 || (spec.Mode != api.ModeDrill && spec.Mode != api.ModeBeside && spec.Mode != api.ModeInto && spec.Mode != api.ModeRecover) {
		return boundRequest{}, false
	}
	// a restore into another store names its target and no point, since the coordinator takes the final one first; one
	// from another cluster's backups names its import instead of a target, and restores into the DataSet's own store
	into, imported := spec.Mode == api.ModeInto, spec.Import != (importRef{})
	if into != (strings.TrimSpace(spec.RecoveryPointRef.ID) == "") || (into && !imported) != (spec.Target != api.StoreRef{}) || (imported && !into) {
		return boundRequest{}, false
	}
	// only a recover chooses whether it takes a final point of the subject it overwrites
	if spec.FinalPoint != "" && (spec.Mode != api.ModeRecover || (spec.FinalPoint != "Take" && spec.FinalPoint != api.FinalPointSkip)) {
		return boundRequest{}, false
	}
	if imported && (len(validation.IsDNS1123Subdomain(spec.Import.Name)) != 0 || !api.ValidRecoveryPointID(spec.Import.Point) || !validDataSetPath(spec.Import.DataSet)) {
		return boundRequest{}, false
	}
	return boundRequest{spec: spec, uid: string(object.Metadata.UID)}, true
}

// TargetResolver resolves the existing store a Restore in mode into names in its namespace (enrollment.TargetStore).
type TargetResolver func(context.Context, string, api.StoreRef) (enrollment.TargetStore, error)

// errNoTarget refuses a restore into a store that the requester may not update, or that the request cannot have.
var errNoTarget = errors.New("the restore names no target its requester may write into")

// intoTarget checks a new restore into another store: only a person asks for it, the target is another store of a
// kind the data set's procedure restores into, it exists, and the requester may update it. A retained request was
// checked when it was made and keeps its stamped target.
func intoTarget(ctx context.Context, spec procedureSpec, req *admissionv1.AdmissionRequest, source enrollment.RestoreSource, targets TargetResolver, reviews authorizationclient.SubjectAccessReviewInterface) (enrollment.TargetStore, error) {
	if spec.Mode != api.ModeInto || req.Operation != admissionv1.Create {
		return enrollment.TargetStore{}, nil
	}
	own := api.StoreRef{APIVersion: source.Identity.APIVersion, Kind: source.Identity.Kind, Name: source.Identity.Name}
	if targets == nil || spec.Target == own {
		return enrollment.TargetStore{}, errNoTarget
	}
	kind := enrollment.StoreType{APIVersion: spec.Target.APIVersion, Kind: spec.Target.Kind}
	if !slices.Contains(source.IntoTargets, kind) {
		return enrollment.TargetStore{}, enrollment.IntoRefusedError{Procedure: source.Procedure, Target: kind}
	}
	target, err := targets(ctx, req.Namespace, spec.Target)
	var missing enrollment.MissingStoreError
	if errors.As(err, &missing) {
		return enrollment.TargetStore{}, missing
	}
	// the same object can have more than one name (another served API version of its kind): its UID decides
	if err != nil || target.UID == "" || target.UID == source.SubjectUID || !mayRestore(ctx, reviews, req, target.ResourceAttributes) {
		return enrollment.TargetStore{}, errNoTarget
	}
	return target, nil
}

// ImportResolver resolves a ClusterBackupImport by name: its spec and when it was created.
type ImportResolver func(context.Context, string) (api.ImportSpec, time.Time, error)

// errNoImport refuses a restore from another cluster's backups through an import its requester may not use, that does
// not list the pair, that has expired or that is gone.
var errNoImport = errors.New("the restore names no import its requester may use for this data set")

// importTarget checks a new restore from another cluster's backups: only a person asks for it, the import exists, has not
// expired and lists the other cluster's data set with this one, the requester may use it (verb use on its
// clusterbackupimports object), and the DataSet's own store, which it restores into, is of a kind the procedure restores
// into. The requester's right to update that store was checked with the DataSet. A retained request was checked when it
// was made and keeps its stamped target.
func importTarget(ctx context.Context, spec procedureSpec, req *admissionv1.AdmissionRequest, source enrollment.RestoreSource, imports ImportResolver, reviews authorizationclient.SubjectAccessReviewInterface) (enrollment.TargetStore, error) {
	if req.Operation != admissionv1.Create {
		return enrollment.TargetStore{}, nil
	}
	if imports == nil {
		return enrollment.TargetStore{}, errNoImport
	}
	kind := enrollment.StoreType{APIVersion: source.Identity.APIVersion, Kind: source.Identity.Kind}
	if !slices.Contains(source.IntoTargets, kind) {
		return enrollment.TargetStore{}, enrollment.IntoRefusedError{Procedure: source.Procedure, Target: kind}
	}
	imp, created, err := imports(ctx, spec.Import.Name)
	if err != nil {
		return enrollment.TargetStore{}, errNoImport
	}
	if err := imp.Usable(created, time.Now()); err != nil {
		return enrollment.TargetStore{}, fmt.Errorf("the import %s: %w", spec.Import.Name, err)
	}
	if !imp.Lists(spec.Import.DataSet, req.Namespace+"/"+spec.DataSetRef.Name) {
		return enrollment.TargetStore{}, errNoImport
	}
	use := authorizationv1.ResourceAttributes{Verb: "use", Group: api.Group, Version: api.Version, Resource: api.Imports.Resource, Name: spec.Import.Name}
	if !mayRestore(ctx, reviews, req, use) {
		return enrollment.TargetStore{}, errNoImport
	}
	return enrollment.TargetStore{ResourceAttributes: source.ResourceAttributes, UID: source.SubjectUID}, nil
}

// validDataSetPath reports whether s is <namespace>/<name> of a data set.
func validDataSetPath(s string) bool {
	ns, name, ok := strings.Cut(s, "/")
	return ok && len(validation.IsDNS1123Label(ns)) == 0 && len(validation.IsDNS1123Subdomain(name)) == 0
}

// KubeImports resolves ClusterBackupImports from the API server (the reviewer's ClusterRole: get clusterbackupimports).
func KubeImports(dyn dynamic.Interface) ImportResolver {
	return func(ctx context.Context, name string) (api.ImportSpec, time.Time, error) {
		obj, err := dyn.Resource(api.Imports).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return api.ImportSpec{}, time.Time{}, err
		}
		return api.ImportOf(obj)
	}
}
