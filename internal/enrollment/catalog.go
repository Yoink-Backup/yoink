package enrollment

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

// CaptureCatalog freezes the declarations for one registered source and its eventual recovery.
type CaptureCatalog struct {
	Version    int                          `json:"version"`
	Cluster    string                       `json:"cluster"`
	SubjectUID types.UID                    `json:"subjectUID"`
	Inputs     map[string]InputPin          `json:"captureInputs,omitempty"`
	DataSet    *unstructured.Unstructured   `json:"dataSet"`
	Procedure  *unstructured.Unstructured   `json:"procedure"`
	Profile    *unstructured.Unstructured   `json:"targetProfile"`
	Runtimes   []*unstructured.Unstructured `json:"runtimes"`
	// RecoveryServices are the recovery services the target profile names (ClusterRecoveryServices, and a namespaced
	// profile's RecoveryServices of the DataSet's namespace), frozen with the capture so that a restore starts them at the
	// declaration it saw; their runtimes are frozen in Runtimes. A declaration names the ConfigMaps and Secrets a service
	// mounts and their keys, never their contents. A catalog frozen before services were frozen has none, and its restore
	// reads the live declarations.
	RecoveryServices []*unstructured.Unstructured `json:"recoveryServices,omitempty"`
}

// FreezeCapture collects a source-bound catalog. It grants no permissions and starts no Jobs.
func (c Controller) FreezeCapture(ctx context.Context, namespace, name string) (CaptureCatalog, error) {
	var catalog CaptureCatalog
	source, err := c.registeredSubject(ctx, namespace, name, func(ds *unstructured.Unstructured, reg registration) error {
		if ds.GetKind() != "DataSet" || ds.GetNamespace() != namespace || ds.GetName() != name {
			return errors.New("unexpected DataSet identity")
		}
		var err error
		catalog, err = c.freezeCatalog(ctx, ds, reg)
		if err != nil {
			return err
		}
		catalog.Inputs = make(map[string]InputPin, len(reg.Inputs))
		for name, ref := range reg.Inputs {
			pin, err := c.captureInput(ctx, namespace, ref)
			if err != nil {
				return fmt.Errorf("read capture input %q: %w", name, err)
			}
			catalog.Inputs[name] = pin
		}
		// A lookup that races a catalog edit must retry before persisting the capture definition.
		for _, obj := range slices.Concat([]*unstructured.Unstructured{catalog.Procedure, catalog.Profile}, catalog.Runtimes, catalog.RecoveryServices) {
			live, err := c.catalogObject(ctx, namespace, obj.GetKind(), obj.GetName())
			if err != nil {
				return err
			}
			if live.GetUID() != obj.GetUID() || live.GetGeneration() != obj.GetGeneration() {
				return fmt.Errorf("%s %s changed during capture preparation", obj.GetKind(), obj.GetName())
			}
		}
		return c.checkCaptureInputs(ctx, namespace, reg.Inputs, catalog.Inputs)
	})
	if err != nil {
		return CaptureCatalog{}, err
	}
	catalog.SubjectUID = source.SubjectUID
	return catalog, nil
}

func (c Controller) freezeCatalog(ctx context.Context, ds *unstructured.Unstructured, reg registration) (CaptureCatalog, error) {
	ns := ds.GetNamespace()
	frozen, err := ProjectDeclaration(ds)
	if err != nil {
		return CaptureCatalog{}, err
	}
	if reg.ProcedureRef.Namespace != "" || (reg.ProcedureRef.Kind != "BackupProcedure" && reg.ProcedureRef.Kind != "ClusterBackupProcedure") {
		return CaptureCatalog{}, errors.New("invalid procedure scope")
	}
	proc, err := c.catalogObject(ctx, ns, reg.ProcedureRef.Kind, reg.ProcedureRef.Name)
	if err != nil {
		return CaptureCatalog{}, err
	}
	expected, _, err := acceptedInputs(proc, reg.SubjectRef.APIVersion, reg.SubjectRef.Kind)
	if err != nil {
		return CaptureCatalog{}, err
	}
	if !matchesInputs(expected, reg.Inputs) {
		return CaptureCatalog{}, errors.New("procedure inputs differ from the registered DataSet")
	}
	var recipe struct {
		Runtime Procedure `json:"runtimeRef"`
		Target  string    `json:"targetProfileRef"`
		Actions api.Actions[struct {
			Runtime *Procedure `json:"runtimeRef"`
		}] `json:"actions"`
	}
	if err := api.Decode(proc.Object, &recipe, "spec"); err != nil {
		return CaptureCatalog{}, err
	}
	profileKind := "RecoveryTargetProfile"
	if reg.ProcedureRef.Kind == "ClusterBackupProcedure" {
		profileKind = "ClusterRecoveryTargetProfile"
	}
	profile, err := c.catalogObject(ctx, ns, profileKind, recipe.Target)
	if err != nil {
		return CaptureCatalog{}, err
	}
	catalog := CaptureCatalog{Version: 1, Cluster: c.Cluster, DataSet: frozen, Procedure: proc, Profile: profile}
	// the target's recovery services, frozen with the capture, and the runtimes they run beside the procedure's
	services, err := profileServices(profile)
	if err != nil {
		return CaptureCatalog{}, err
	}
	refs := map[Procedure]bool{recipe.Runtime: true}
	for _, ref := range services {
		svc, err := c.catalogObject(ctx, ns, ref.Kind, ref.Name)
		if err != nil {
			return CaptureCatalog{}, fmt.Errorf("the target's recovery service %s: %w", ref.Name, err)
		}
		var spec struct {
			Runtime    Procedure `json:"runtimeRef"`
			Containers []struct {
				Runtime Procedure `json:"runtimeRef"`
			} `json:"containers"`
		}
		if err := api.Decode(svc.Object, &spec, "spec"); err != nil {
			return CaptureCatalog{}, err
		}
		// the server's runtime and those of its further containers
		runtimes := []Procedure{spec.Runtime}
		for _, c := range spec.Containers {
			runtimes = append(runtimes, c.Runtime)
		}
		for _, rt := range runtimes {
			if err := ServiceRuntimeAllowed(ref.Kind, rt.Kind); err != nil {
				return CaptureCatalog{}, fmt.Errorf("the target's recovery service %s: %w", ref.Name, err)
			}
			refs[rt] = true
		}
		catalog.RecoveryServices = append(catalog.RecoveryServices, svc)
	}
	// every phase but the optional prepare and into needs steps
	for _, phase := range []string{"capture", "restore", "verify"} {
		if len(recipe.Actions[phase]) == 0 {
			return CaptureCatalog{}, fmt.Errorf("procedure has no %s steps", phase)
		}
	}
	// the runtimes of every phase's steps and every extra action's
	for _, steps := range recipe.Actions {
		for _, step := range steps {
			if step.Runtime != nil {
				refs[*step.Runtime] = true
			}
		}
	}
	for ref := range refs {
		if (ref.Kind != "BackupRuntime" && ref.Kind != "ClusterBackupRuntime") || ref.Namespace != "" {
			return CaptureCatalog{}, errors.New("invalid runtime reference")
		}
		rt, err := c.catalogObject(ctx, ns, ref.Kind, ref.Name)
		if err != nil {
			return CaptureCatalog{}, err
		}
		catalog.Runtimes = append(catalog.Runtimes, rt)
	}
	slices.SortFunc(catalog.Runtimes, func(a, b *unstructured.Unstructured) int {
		return cmp.Or(cmp.Compare(a.GetKind(), b.GetKind()), cmp.Compare(a.GetName(), b.GetName()))
	})
	return catalog, nil
}

// ServiceRef names a recovery service of a target profile: its kind and name.
type ServiceRef struct {
	Kind, Name string
}

// ServiceKind is the kind of the recovery service a target profile's service names with imageRef: a
// ClusterRecoveryService unless it declares RecoveryService, a service of the profile's own namespace.
func ServiceKind(declared string) string { return cmp.Or(declared, "ClusterRecoveryService") }

// profileServices are the distinct recovery services a target profile names, sorted. A cluster profile names cluster
// services only; a RecoveryTargetProfile may name a RecoveryService of its namespace.
func profileServices(profile *unstructured.Unstructured) ([]ServiceRef, error) {
	var target struct {
		Services map[string]struct {
			ImageRef string `json:"imageRef"`
			Kind     string `json:"kind"`
		} `json:"services"`
	}
	if err := api.Decode(profile.Object, &target, "spec"); err != nil {
		return nil, err
	}
	seen := map[ServiceRef]bool{}
	for name, svc := range target.Services {
		ref := ServiceRef{Kind: ServiceKind(svc.Kind), Name: svc.ImageRef}
		switch {
		case ref.Kind == "ClusterRecoveryService":
		case ref.Kind == "RecoveryService" && profile.GetKind() == "RecoveryTargetProfile":
		default:
			return nil, fmt.Errorf("the target's service %s names a %s, which a %s cannot start", name, ref.Kind, profile.GetKind())
		}
		seen[ref] = true
	}
	return slices.SortedFunc(maps.Keys(seen), func(a, b ServiceRef) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	}), nil
}

// ServiceRuntimeAllowed says whether a recovery service of kind may run a runtime of runtimeKind: a cluster service a
// ClusterBackupRuntime, a namespaced one also a BackupRuntime of its namespace.
func ServiceRuntimeAllowed(kind, runtimeKind string) error {
	if runtimeKind == "ClusterBackupRuntime" || kind == "RecoveryService" && runtimeKind == "BackupRuntime" {
		return nil
	}
	return fmt.Errorf("a %s runs a ClusterBackupRuntime%s, not a %q", kind, map[bool]string{true: " or a BackupRuntime of its namespace"}[kind == "RecoveryService"], runtimeKind)
}

func (c Controller) catalogObject(ctx context.Context, namespace, kind, name string) (*unstructured.Unstructured, error) {
	// All callers select from the procedure, target, runtime and recovery service kinds in the platform API.
	scope := namespace
	if strings.HasPrefix(kind, "Cluster") {
		scope = ""
	}
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return nil, fmt.Errorf("invalid %s name", kind)
	}
	gvr := sets.GroupVersion().WithResource(strings.ToLower(kind) + "s")
	obj, err := c.Platform.Resource(gvr).Namespace(scope).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if obj.GetKind() != kind || obj.GetNamespace() != scope || obj.GetName() != name {
		return nil, errors.New("catalog returned an unexpected resource identity")
	}
	return ProjectDeclaration(obj)
}

// ProjectDeclaration reduces a live declaration to what a catalog freezes of it: its kind, name, namespace, UID,
// generation and spec. It refuses one without a live identity, or one being deleted.
func ProjectDeclaration(obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	spec, found, err := unstructured.NestedMap(obj.Object, "spec")
	if err != nil || !found || obj.GetAPIVersion() != sets.GroupVersion().String() || obj.GetUID() == "" || obj.GetGeneration() < 1 || obj.GetDeletionTimestamp() != nil {
		return nil, errors.New("catalog declaration lacks a live identity or spec")
	}
	out := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	out.SetGroupVersionKind(obj.GroupVersionKind())
	out.SetName(obj.GetName())
	out.SetNamespace(obj.GetNamespace())
	out.SetUID(obj.GetUID())
	out.SetGeneration(obj.GetGeneration())
	return out, nil
}
