package coordinator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

// BesideStoreStep is the step of a beside that creates its new store and waits until the store connects.
const BesideStoreStep = "store"

// statusTarget is the store a beside created and restored into (status.target), with the UID it got, the one object
// the beside writes into.
type statusTarget struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid,omitempty"`
}

// reconcileBeside restores a point next to the live data: it fetches the point, creates a new store of the data set's
// kind in its namespace as the point's frozen procedure declares it (spec.beside.store), waits until the store connects
// and runs the procedure's into steps, which write into it through the into bindings, a grant on the new store. The new
// store is recorded as soon as it exists and stays until a person removes it, whatever becomes of the restore.
func (r *Runner) reconcileBeside(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus, declared PointDeclarations, c enrollment.CaptureCatalog) error {
	// the reviewer admits beside only for a kind whose procedure declares it; the point's frozen procedure decides
	beside, err := enrollment.Beside(c.Procedure)
	if err == nil && beside == nil {
		err = enrollment.BesideRefusedError{Procedure: enrollment.Procedure{Kind: c.Procedure.GetKind(), Name: c.Procedure.GetName()}}
	}
	if err != nil {
		return r.finishRestore(ctx, restore, status, failure.Classed(failure.InvalidDeclaration, err))
	}
	status.Backup, status.PointDataSetUID = declared.Run, string(c.DataSet.GetUID())
	if err := r.ensureRunVolume(ctx, restore); err != nil {
		return err
	}
	if err := r.ensureClaimAccount(ctx, restore.GetNamespace(), StepServiceAccount); err != nil {
		return err
	}
	point := spec.RecoveryPointRef.ID
	done, err := r.fetchPoint(ctx, restore, c, spec.DataSetRef.Name, point, len(declared.Evidence), &status)
	if err != nil || !done {
		return r.restoreError(ctx, restore, status, err)
	}
	done, err = r.besideStore(ctx, restore, spec, c, *beside, &status)
	if err == nil && done {
		done, err = r.runInto(ctx, restore, c, declared, spec, point, &status)
	}
	if err != nil || !done {
		return r.restoreError(ctx, restore, status, besideCause(err, status))
	}
	return r.finishRestore(ctx, restore, status, nil)
}

// besideCause says of a beside's failure that its new store stays, for a person to remove.
func besideCause(err error, status restoreStatus) error {
	if err == nil || transient(err) || status.Target == nil {
		return err
	}
	return fmt.Errorf("%w; the new %s %s stays for a person to remove", err, status.Target.Kind, status.Target.Name)
}

// besideStore creates the beside's new store once and records it (status.target), then reports whether it connects:
// whether the grant of every into binding resolves on it to Secrets and ConfigMaps that hold their keys, and the store is
// Ready (besideNotReady). A store that does not connect within the step deadline fails the beside as a timeout.
func (r *Runner) besideStore(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, c enrollment.CaptureCatalog, beside enrollment.BesideStore, status *restoreStatus) (bool, error) {
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	id := spec.Authorization.Store
	if stepState(*status, BesideStoreStep) == api.Succeeded {
		return true, nil
	}
	gvr, err := r.Registrations.StoreResource(id.APIVersion, id.Kind)
	if err != nil {
		if transient(err) {
			return false, err
		}
		return false, failStep(status, BesideStoreStep, failure.InvalidDeclaration, err, r.Now())
	}
	stores := r.Platform.Resource(gvr).Namespace(ns)
	var store *unstructured.Unstructured
	if status.Target == nil {
		name := besideStoreName(id.Name, uid)
		if stepState(*status, BesideStoreStep) == "" {
			setStep(status, BesideStoreStep, api.Running, fmt.Sprintf("creating %s %s", id.Kind, name), r.Now())
		}
		subject, err := r.Registrations.BindingSource(ctx, ns, id.APIVersion, id.Kind, id.Name, types.UID(spec.Authorization.SubjectUID))
		if err != nil {
			if transient(err) {
				return false, err
			}
			return false, failStep(status, BesideStoreStep, failure.InvalidDeclaration, fmt.Errorf("the live %s %s: %w", id.Kind, id.Name, err), r.Now())
		}
		store, err = stores.Create(ctx, besideObject(subject, beside, name, restore), metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			store, err = stores.Get(ctx, name, metav1.GetOptions{})
		}
		if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
			return false, failStep(status, BesideStoreStep, failure.InvalidDeclaration, fmt.Errorf("create %s %s: %w", id.Kind, name, err), r.Now())
		}
		if err != nil {
			return false, err
		}
		if store.GetLabels()[api.Key("restore")] != uid {
			cause := fmt.Errorf("%s %s exists and is not this Restore's: a beside restores only into a store it creates", id.Kind, name)
			return false, failStep(status, BesideStoreStep, failure.InvalidDeclaration, cause, r.Now())
		}
		status.Target = &statusTarget{APIVersion: id.APIVersion, Kind: id.Kind, Name: name, UID: string(store.GetUID())}
		setStep(status, BesideStoreStep, api.Running, fmt.Sprintf("created %s %s; waiting until it connects", id.Kind, name), r.Now())
		if err := r.writeRestore(ctx, restore, *status); err != nil {
			return false, err
		}
	} else if store, err = r.besideTarget(ctx, ns, *status); err != nil {
		if transient(err) {
			return false, err
		}
		return false, failStep(status, BesideStoreStep, failure.PlatformError, err, r.Now())
	}
	waiting, err := r.storeConnects(ctx, ns, c, store)
	if err != nil {
		return false, failStep(status, BesideStoreStep, classOf(err, failure.InvalidDeclaration), err, r.Now())
	}
	if waiting == "" {
		// a provisioner may write the connection before the store's user may use it, such as a database whose owner is
		// granted it last
		if waiting, err = r.besideNotReady(ctx, ns, spec, store); err != nil {
			return false, err
		}
	}
	if waiting != "" {
		if r.Now().Sub(store.GetCreationTimestamp().Time) > r.StepDeadline {
			cause := fmt.Errorf("%s %s did not connect within %s: %s", status.Target.Kind, status.Target.Name, r.StepDeadline, waiting)
			return false, failStep(status, BesideStoreStep, failure.Timeout, cause, r.Now())
		}
		return false, nil
	}
	setStep(status, BesideStoreStep, api.Succeeded, fmt.Sprintf("%s %s connects", status.Target.Kind, status.Target.Name), r.Now())
	return true, nil
}

// besideNotReady says why a beside's new store is not Ready, empty once it is. A store that reports no Ready condition is
// Ready, unless the live store of its kind reports one: then the new store's controller has not reported its own yet. A
// live store that is gone by now says nothing.
func (r *Runner) besideNotReady(ctx context.Context, ns string, spec restoreSpec, store *unstructured.Unstructured) (string, error) {
	if ready := readinessOf(store, r.Now()); !ready.Ready {
		return "it is not Ready: " + ready.Why, nil
	}
	if reportsReady(store) {
		return "", nil
	}
	id := spec.Authorization.Store
	live, err := r.Registrations.BindingSource(ctx, ns, id.APIVersion, id.Kind, id.Name, types.UID(spec.Authorization.SubjectUID))
	switch {
	case err != nil && transient(err):
		return "", err
	case err == nil && reportsReady(live):
		return fmt.Sprintf("it reports no Ready condition yet, which %s %s reports", id.Kind, id.Name), nil
	}
	return "", nil
}

// besideTarget is the store a beside created, as its status records it: the object of the recorded UID, which the beside
// writes into only.
func (r *Runner) besideTarget(ctx context.Context, ns string, status restoreStatus) (*unstructured.Unstructured, error) {
	t := status.Target
	if t == nil {
		return nil, errors.New("the beside records no new store")
	}
	gvr, err := r.Registrations.StoreResource(t.APIVersion, t.Kind)
	if err != nil {
		return nil, err
	}
	store, err := r.Platform.Resource(gvr).Namespace(ns).Get(ctx, t.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && (string(store.GetUID()) != t.UID || store.GetDeletionTimestamp() != nil)) {
		return nil, fmt.Errorf("the new %s %s is gone or was replaced", t.Kind, t.Name)
	}
	return store, err
}

// storeConnects reports what a new store still lacks before the into steps can write into it, empty once nothing: the
// grant of every into binding they bind resolves on the store to Secrets and ConfigMaps that hold the granted keys, the
// connection its provisioner writes. A grant that does not cover the store is an error.
func (r *Runner) storeConnects(ctx context.Context, ns string, c enrollment.CaptureCatalog, store *unstructured.Unstructured) (string, error) {
	var proc intoActions
	if err := api.Decode(c.Procedure.Object, &proc, "spec"); err != nil {
		return "", err
	}
	bound := map[string]bool{}
	for _, a := range proc.Actions.Into {
		if a.Bind != "" {
			bound[a.Bind] = true
		}
	}
	readSecret := func(name string) (map[string][]byte, error) {
		s, err := r.Kube.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		return s.Data, nil
	}
	readConfig := func(name string) (map[string]string, error) {
		cm, err := r.Kube.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		return cm.Data, nil
	}
	for _, name := range slices.Sorted(maps.Keys(bound)) {
		b, ok := proc.IntoBindings[name]
		if !ok || b.From != "target" || b.GrantRef == "" || b.ConfigRef == "" {
			return "", declaration(fmt.Errorf("into binding %q names no grant and format of the target", name))
		}
		g, _, err := r.bindingResources(ctx, b.GrantRef, b.ConfigRef)
		if err != nil {
			return "", declaration(err)
		}
		granted, err := g.Resolve(ns, store)
		if err != nil {
			return "", declaration(err)
		}
		if _, _, err := grantedData(granted, readSecret, readConfig); err != nil {
			return fmt.Sprintf("into binding %s: %v", name, err), nil
		}
	}
	return "", nil
}

// besideObject is a beside's new store: an object of the subject's API version and kind in its namespace, labelled with
// the Restore's UID and annotated with its name, whose spec holds the subject's fields the procedure copies and no
// other. It has no owner: the store outlives the Restore.
func besideObject(subject *unstructured.Unstructured, beside enrollment.BesideStore, name string, restore *unstructured.Unstructured) *unstructured.Unstructured {
	spec := map[string]any{}
	for _, p := range beside.Copy {
		fields := strings.Split(p, ".")[1:]
		v, found, err := unstructured.NestedFieldCopy(subject.Object, append([]string{"spec"}, fields...)...)
		if err != nil || !found {
			continue // a field the subject does not set stays unset
		}
		_ = unstructured.SetNestedField(spec, v, fields...)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": subject.GetAPIVersion(), "kind": subject.GetKind(),
		"metadata": map[string]any{
			"namespace": restore.GetNamespace(), "name": name,
			"labels":      map[string]any{api.Key("restore"): string(restore.GetUID())},
			"annotations": map[string]any{api.Key("restore"): restore.GetName()},
		},
		"spec": spec,
	}}
}

// besideStoreName is a beside's new store's name: the subject's, shortened so the whole stays a DNS label, then
// -restore- and the first 8 characters of the Restore's UID.
func besideStoreName(subject, uid string) string {
	short := uid[:min(8, len(uid))]
	if room := validation.DNS1123LabelMaxLength - len("-restore-") - len(short); len(subject) > room {
		subject = strings.TrimRight(subject[:room], "-.")
	}
	return subject + "-restore-" + short
}

// checkedSuffix names what a Restore's into steps checked, in parentheses, empty when they reported nothing.
func checkedSuffix(status restoreStatus) string {
	if len(status.Checked) == 0 {
		return ""
	}
	var checked []string
	for _, k := range slices.Sorted(maps.Keys(status.Checked)) {
		checked = append(checked, k+" "+status.Checked[k])
	}
	return " (" + strings.Join(checked, ", ") + ")"
}
