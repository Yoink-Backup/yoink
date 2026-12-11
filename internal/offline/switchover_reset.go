package offline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

var (
	pods                  = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	configMapResource     = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	admissionBindings     = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}
	labelStoreServer      = "yoink-backup.org/store-server"
	labelSwitchoverRun    = "yoink-backup.org/switchover"
	resetPodsGoneDeadline = 10 * time.Minute
)

// resetStep puts the target stores of each selected pair of spec.data.map back for the data step of a rerun's attempt,
// which then restores into them with spec.import.replace, so that each procedure's into steps replace what the
// earlier attempt and the target's apps wrote. It acts only in a rerun's attempt, only in a target that declares
// itself the plan's drill target (Engine.CheckDrillTarget) and only once the restore hold keeps every selected pair's
// target namespace (holdKeeps); otherwise it fails before it changes anything. Then, for each pair, it takes the
// target data set out of its namespace's release of store servers, so that store servers that wait for an earlier pair
// wait again; it deletes the run's Restores of the pair, so the data step makes them anew; and it deletes each Pod of
// the pairs' namespaces that the hold would not admit now, the writers that started after the earlier attempt's
// release, and waits until they are gone: the hold keeps their controllers from starting them again. The Pods of the
// platform's own accounts and of the store servers the hold admits keep running.
func (r *SwitchoverSteps) resetStep(ctx context.Context, e *switchover.Engine, ref switchover.StepRef, s v1alpha2.SwitchoverPlanStep, rec *switchover.StepRecord) error {
	plan := e.Bundle().Plan.Spec
	if e.Attempt() < 2 {
		return errors.New("a reset step runs only in a rerun's attempt (switchover rerun)")
	}
	if plan.Data == nil || plan.Data.Namespace == "" {
		return errors.New("a reset step needs spec.data.namespace")
	}
	if err := e.CheckDrillTarget(ctx); err != nil {
		return err
	}
	targetKeys, err := e.Keys(plan.Target.APIBinding)
	if err != nil {
		return fmt.Errorf("the target's API binding: %w", err)
	}
	client, err := r.client(targetKeys)
	if err != nil {
		return err
	}
	var pairs []v1alpha2.SwitchoverPlanDataPair
	var namespaces []string
	for _, pair := range plan.Data.Map {
		if len(s.Select) > 0 && !slices.Contains(s.Select, pair.From) {
			continue
		}
		pairs = append(pairs, pair)
		if ns, _, _ := strings.Cut(pair.To, "/"); !slices.Contains(namespaces, ns) {
			namespaces = append(namespaces, ns)
		}
	}
	if len(pairs) == 0 {
		return errors.New("the reset step selects no pair of spec.data.map")
	}
	hold, err := holdKeeps(ctx, client, plan.Data.Namespace, namespaces)
	if err != nil {
		return err
	}
	if rec.Outputs == nil {
		rec.Outputs = map[string]string{}
	}
	for _, pair := range pairs {
		if err := r.holdStoreServersAgain(ctx, client, e.Output(), ref, pair.To); err != nil {
			return err
		}
		if err := r.removeRunRestores(ctx, client, e.Output(), ref, e.Journal.ID, pair); err != nil {
			return err
		}
	}
	for _, ns := range namespaces {
		if err := r.stopHeldWriters(ctx, client, e.Output(), ref, ns, hold); err != nil {
			return err
		}
	}
	for _, pair := range pairs {
		rec.Outputs[pair.From] = switchover.ResetDone
		fmt.Fprintf(e.Output(), "%s: %s reset for the data step, which replaces what %s holds\n", ref, pair.From, pair.To)
	}
	return nil
}

// restoreHold is what the target's restore hold keeps: its namespaces, the store servers it admits
// (<namespace>/<data set>/<kind>/<name>), the data sets whose store servers wait, and the accounts whose Pods it admits.
type restoreHold struct {
	namespaces, storeServers, waiting, podAccounts []string
}

// holdKeeps reads the target's restore hold and refuses one that is not in place for every namespace: the binding
// coordinator.RestoreHold that denies through the policy of that name with the parameter object of that name in the
// platform's namespace, and that parameter object, whose namespaces list each of them.
func holdKeeps(ctx context.Context, client dynamic.Interface, platform string, namespaces []string) (restoreHold, error) {
	var hold restoreHold
	binding, err := client.Resource(admissionBindings).Get(ctx, coordinator.RestoreHold, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return hold, fmt.Errorf("the target holds no namespace: it has no ValidatingAdmissionPolicyBinding %s, and a reset changes only stores the restore hold keeps (switchover.holdNamespaces)", coordinator.RestoreHold)
	}
	if err != nil {
		return hold, fmt.Errorf("the restore hold's binding %s: %w", coordinator.RestoreHold, err)
	}
	policy, _, _ := unstructured.NestedString(binding.Object, "spec", "policyName")
	actions, _, _ := unstructured.NestedStringSlice(binding.Object, "spec", "validationActions")
	param, _, _ := unstructured.NestedString(binding.Object, "spec", "paramRef", "name")
	paramNamespace, _, _ := unstructured.NestedString(binding.Object, "spec", "paramRef", "namespace")
	if policy != coordinator.RestoreHold || !slices.Contains(actions, "Deny") || param != coordinator.RestoreHold || paramNamespace != platform {
		return hold, fmt.Errorf("the ValidatingAdmissionPolicyBinding %s does not deny through the policy %s with the parameter object %s/%s: the restore hold is not in place",
			coordinator.RestoreHold, coordinator.RestoreHold, platform, coordinator.RestoreHold)
	}
	cm, err := client.Resource(configMapResource).Namespace(platform).Get(ctx, coordinator.RestoreHold, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return hold, fmt.Errorf("the target holds no namespace: it has no ConfigMap %s/%s (switchover.holdNamespaces)", platform, coordinator.RestoreHold)
	}
	if err != nil {
		return hold, fmt.Errorf("the restore hold %s/%s: %w", platform, coordinator.RestoreHold, err)
	}
	list := func(key string) []string {
		v, _, _ := unstructured.NestedString(cm.Object, "data", key)
		var out []string
		for _, item := range strings.Split(v, ",") {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		return out
	}
	hold = restoreHold{namespaces: list("namespaces"), storeServers: list("storeServers"), waiting: list("waitingDataSets"), podAccounts: list("podAccounts")}
	var free []string
	for _, ns := range namespaces {
		if !slices.Contains(hold.namespaces, ns) {
			free = append(free, ns)
		}
	}
	if len(free) > 0 {
		return hold, fmt.Errorf("the restore hold does not keep %s: hold them again (switchover.holdNamespaces) before a reset, which changes only held stores", strings.Join(free, ", "))
	}
	return hold, nil
}

// holdStoreServersAgain takes the target data set out of its namespace's annotation AnnotationStoreServersReleased,
// which the earlier attempt's data step added, so that the hold keeps its waiting store servers from starting again.
func (r *SwitchoverSteps) holdStoreServersAgain(ctx context.Context, client dynamic.Interface, w io.Writer, ref switchover.StepRef, to string) error {
	namespace, dataSet, _ := strings.Cut(to, "/")
	ns, err := client.Resource(namespaces).Get(ctx, namespace, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("the namespace %s: %w", namespace, err)
	}
	v, ok := ns.GetAnnotations()[api.AnnotationStoreServersReleased]
	if !ok {
		return nil
	}
	released := slices.DeleteFunc(strings.Split(v, ","), func(s string) bool { return s == dataSet || s == "" })
	if strings.Join(released, ",") == v {
		return nil
	}
	var value any = strings.Join(released, ",")
	if len(released) == 0 {
		value = nil
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{api.AnnotationStoreServersReleased: value}}})
	if err != nil {
		return err
	}
	if _, err := client.Resource(namespaces).Patch(ctx, namespace, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("holding the store servers of %s again: %w", to, err)
	}
	fmt.Fprintf(w, "%s: the store servers of %s wait again (namespace %s, annotation %s)\n", ref, to, namespace, api.AnnotationStoreServersReleased)
	return nil
}

// removeRunRestores deletes the run's Restores of a pair in its target namespace, which an earlier attempt's data step
// made, and waits until they are gone, so that the attempt's data step makes them anew.
func (r *SwitchoverSteps) removeRunRestores(ctx context.Context, client dynamic.Interface, w io.Writer, ref switchover.StepRef, run string, pair v1alpha2.SwitchoverPlanDataPair) error {
	namespace, _, _ := strings.Cut(pair.To, "/")
	list, err := client.Resource(restores).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSwitchoverRun + "=" + run})
	if err != nil {
		return fmt.Errorf("the run's Restores in %s: %w", namespace, err)
	}
	for _, item := range list.Items {
		if from, _, _ := unstructured.NestedString(item.Object, "spec", "import", "dataSet"); from != pair.From {
			continue
		}
		uid := item.GetUID()
		if err := client.Resource(restores).Namespace(namespace).Delete(ctx, item.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("the earlier attempt's Restore %s/%s: %w", namespace, item.GetName(), err)
		}
		fmt.Fprintf(w, "%s: the earlier attempt's Restore %s/%s of %s removed\n", ref, namespace, item.GetName(), pair.From)
		if err := r.waitGone(ctx, client.Resource(restores).Namespace(namespace), item.GetName(), uid); err != nil {
			return err
		}
	}
	return nil
}

// stopHeldWriters deletes each Pod of a held namespace that the hold would not admit now, and waits until they are
// gone: those of no platform account and no admitted store server. A store server is admitted when the hold lists it
// and its data set waits for no earlier pair; its Pods carry the label naming that data set.
func (r *SwitchoverSteps) stopHeldWriters(ctx context.Context, client dynamic.Interface, w io.Writer, ref switchover.StepRef, namespace string, hold restoreHold) error {
	list, err := client.Resource(pods).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("the Pods of %s: %w", namespace, err)
	}
	type gone struct {
		name string
		uid  types.UID
	}
	var deleted []gone
	for _, pod := range list.Items {
		if pod.GetDeletionTimestamp() != nil {
			deleted = append(deleted, gone{pod.GetName(), pod.GetUID()})
			continue
		}
		if hold.admits(namespace, pod) {
			continue
		}
		uid := pod.GetUID()
		if err := client.Resource(pods).Namespace(namespace).Delete(ctx, pod.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("stopping the Pod %s/%s: %w", namespace, pod.GetName(), err)
		}
		deleted = append(deleted, gone{pod.GetName(), uid})
	}
	if len(deleted) > 0 {
		fmt.Fprintf(w, "%s: %d Pods of %s stopped, which the restore hold keeps from starting again\n", ref, len(deleted), namespace)
	}
	for _, d := range deleted {
		if err := r.waitGone(ctx, client.Resource(pods).Namespace(namespace), d.name, d.uid); err != nil {
			return err
		}
	}
	return nil
}

// admits tells whether the hold admits a Pod of a held namespace: one of the platform's accounts, or of a store server
// the hold lists whose data set does not wait.
func (h restoreHold) admits(namespace string, pod unstructured.Unstructured) bool {
	account, _, _ := unstructured.NestedString(pod.Object, "spec", "serviceAccountName")
	if account != "" && slices.Contains(h.podAccounts, account) {
		return true
	}
	dataSet := pod.GetLabels()[labelStoreServer]
	if dataSet == "" || slices.Contains(h.waiting, namespace+"/"+dataSet) {
		return false
	}
	return slices.ContainsFunc(h.storeServers, func(s string) bool { return strings.HasPrefix(s, namespace+"/"+dataSet+"/") })
}

// waitGone waits until the object of that name and UID no longer exists.
func (r *SwitchoverSteps) waitGone(ctx context.Context, res dynamic.ResourceInterface, name string, uid types.UID) error {
	deadline := r.now().Add(resetPodsGoneDeadline)
	for {
		live, err := res.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && live.GetUID() != uid) {
			return nil
		}
		if err != nil {
			return err
		}
		if r.now().After(deadline) {
			return fmt.Errorf("%s is still there after %s", name, resetPodsGoneDeadline)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.poll()):
		}
	}
}
