package offline

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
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
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/kubeapi"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

var (
	restores     = schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "restores"}
	secrets      = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	namespaces   = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	dataSets     = api.DataSets
	deployments  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	statefulSets = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
)

// importLasts is how long a data step's import lasts: under api.MaxImportFor, so that a clock a little ahead of the
// target's API server does not make the import refuse itself.
const importLasts = api.MaxImportFor - time.Hour

// dataPair is one pair of a data step: the source's data set, the target's, and the point restored.
type dataPair struct {
	from, to, point string
	after           []string
	request         *unstructured.Unstructured
	existing        bool
}

// dataStep restores each selected pair of spec.data.map from the source's point into the target's store, via the
// cluster: with the person's target binding it creates a ClusterBackupImport in the target with Secrets that hold the
// reader credential and the mapped namespaces' keys, derived from the source's restore master, then a Restore into
// for each pair that names the import, in the order the pairs' after gives (restorePairs), and waits for each. The import and its Secrets are removed when the step ends,
// whatever its outcome; a resumed step makes them again and finds its Restores by the names the run gave them, and
// makes anew those that ended without success (replaceEnded).
func (r *SwitchoverSteps) dataStep(ctx context.Context, e *switchover.Engine, ref switchover.StepRef, s v1alpha2.SwitchoverPlanStep, rec *switchover.StepRecord) error {
	plan := e.Bundle().Plan.Spec
	data := plan.Data
	if data == nil {
		return errors.New("a data step needs spec.data")
	}
	if data.Via == "workstation" {
		return errors.New("this program restores a data step's points via the cluster only (spec.data.via: cluster)")
	}
	reader, err := e.Keys(s.Bind[switchover.DataReaderBinding])
	if err != nil {
		return fmt.Errorf("binding %s: %w", switchover.DataReaderBinding, err)
	}
	if strings.TrimSpace(reader["access_key"]) == "" || strings.TrimSpace(reader["secret_key"]) == "" {
		return fmt.Errorf("binding %s lacks access_key or secret_key", switchover.DataReaderBinding)
	}
	masterKeys, err := e.Keys(s.Bind[switchover.DataMasterBinding])
	if err != nil {
		return fmt.Errorf("binding %s: %w", switchover.DataMasterBinding, err)
	}
	master := []byte(strings.TrimSpace(masterKeys["master"]))
	targetKeys, err := e.Keys(plan.Target.APIBinding)
	if err != nil {
		return fmt.Errorf("the target's API binding: %w", err)
	}
	client, err := r.client(targetKeys)
	if err != nil {
		return err
	}

	name := objectName(e.Journal.ID, ref.Step, "")
	pairs, err := r.dataPairs(ctx, e, ref, s, reader, client, name)
	if err != nil {
		return err
	}
	keys := map[string]any{}
	listed := make([]any, 0, len(pairs))
	for _, p := range pairs {
		ns, _, _ := strings.Cut(p.from, "/")
		if _, ok := keys[ns]; !ok {
			id, err := repository.NamespaceIdentity(master, plan.Source.Cluster, ns)
			if err != nil {
				return err
			}
			keys[ns] = id.String()
		}
		listed = append(listed, map[string]any{"from": p.from, "to": p.to})
	}
	label := map[string]any{"yoink-backup.org/switchover": e.Journal.ID}
	credentials := secretObject(data.Namespace, name+"-reader", label, map[string]any{
		"access_key": strings.TrimSpace(reader["access_key"]), "secret_key": strings.TrimSpace(reader["secret_key"])})
	keySecret := secretObject(data.Namespace, name+"-keys", label, keys)
	repos := make([]any, 0, len(plan.Repositories))
	for _, repo := range plan.Repositories {
		m := map[string]any{"site": repo.Site, "bucket": repo.Bucket, "endpoint": repo.Endpoint}
		if repo.ObjectBucket != "" {
			m["objectBucket"] = repo.ObjectBucket
		}
		repos = append(repos, m)
	}
	imp := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1alpha2", "kind": "ClusterBackupImport",
		"metadata": map[string]any{"name": name, "labels": label},
		"spec": map[string]any{
			"sourceCluster": plan.Source.Cluster, "repositories": repos,
			"credentialsRef": map[string]any{"name": credentials.GetName()}, "keysRef": map[string]any{"name": keySecret.GetName()},
			"dataSets": listed, "expires": r.now().Add(importLasts).UTC().Format(time.RFC3339),
		},
	}}
	// a resumed step's import may have expired: the step makes its import and Secrets anew
	defer r.removeImport(context.WithoutCancel(ctx), client, e.Output(), ref, data.Namespace, name)
	r.removeImport(ctx, client, io.Discard, ref, data.Namespace, name)
	for _, obj := range []*unstructured.Unstructured{credentials, keySecret} {
		if _, err := client.Resource(secrets).Namespace(data.Namespace).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("the import's Secret %s/%s: %w", data.Namespace, obj.GetName(), err)
		}
	}
	if _, err := client.Resource(api.Imports).Create(ctx, imp, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("the ClusterBackupImport %s: %w", name, err)
	}
	fmt.Fprintf(e.Output(), "%s: ClusterBackupImport %s of %s, %d pairs, until %s\n", ref, name, plan.Source.Cluster, len(pairs),
		imp.Object["spec"].(map[string]any)["expires"])

	if rec.Outputs == nil {
		rec.Outputs = map[string]string{}
	}
	return r.restorePairs(ctx, client, e, ref, s, pairs, rec)
}

// pairState is where one pair of a data step stands.
type pairState int

const (
	pairPending   pairState = iota // waits for the pairs it comes after
	pairReleased                   // its store servers are released; waits until they are ready
	pairRestoring                  // its Restore runs
	pairEnded                      // its Restore ended, or it was not started
)

// restorePairs restores the pairs in the order their after gives: a pair starts once every pair it comes after
// succeeded, those of the step by the step's Restores and the others by an earlier Restore of the run, so that pairs
// that come after no unrestored pair restore at the same time. Before a pair with after starts, its target data set's
// store servers are released in the target namespace's annotation that the restore hold reads, and its Restore is
// created once they are ready. A pair after one that did not succeed is not started. A failed or unstarted pair fails
// the step after every other pair ran.
func (r *SwitchoverSteps) restorePairs(ctx context.Context, client dynamic.Interface, e *switchover.Engine, ref switchover.StepRef,
	s v1alpha2.SwitchoverPlanStep, pairs []dataPair, rec *switchover.StepRecord) error {
	timeout := 6 * time.Hour
	if s.Timeout != nil && s.Timeout.Duration > 0 {
		timeout = s.Timeout.Duration
	}
	index := map[string]int{}
	for i, p := range pairs {
		index[p.from] = i
	}
	// the pairs come after pairs outside the step: restored by an earlier Restore of the run, or never in this step
	earlier := map[string]bool{}
	for _, p := range pairs {
		for _, dep := range p.after {
			if _, ok := index[dep]; ok {
				continue
			}
			if _, ok := earlier[dep]; ok {
				continue
			}
			done, err := r.restoredByRun(ctx, client, e.Journal.ID, dep, e.Bundle().Plan.Spec.Data.Map)
			if err != nil {
				return err
			}
			earlier[dep] = done
		}
	}
	for _, p := range pairs {
		if len(p.after) == 0 || p.existing || slices.ContainsFunc(p.after, func(dep string) bool {
			i, ok := index[dep]
			return earlier[dep] || ok && pairs[i].existing
		}) {
			continue
		}
		if running, err := r.storeServersRun(ctx, client, p.to); err != nil {
			return err
		} else if running != "" {
			fmt.Fprintf(e.Output(), "%s: warning: the store server %s of %s runs before the pairs %s comes after are restored: the "+
				"restore hold does not keep it waiting (switchover.holdWaitingDataSets)\n", ref, running, p.to, p.from)
		}
	}
	state := make([]pairState, len(pairs))
	outcome := make([]string, len(pairs))
	deadline := make([]time.Time, len(pairs))
	var failed []string
	end := func(i int, phase, why string) {
		p := pairs[i]
		state[i], outcome[i] = pairEnded, phase
		if why != "" {
			rec.Outputs[p.from] = "NotStarted " + why
			failed = append(failed, fmt.Sprintf("%s into %s (not started: %s)", p.from, p.to, why))
			fmt.Fprintf(e.Output(), "%s: %s into %s not started: %s\n", ref, p.from, p.to, why)
			return
		}
		rec.Outputs[p.from] = fmt.Sprintf("%s %s/%s %s", phase, p.request.GetNamespace(), p.request.GetName(), p.point)
		if phase != api.Succeeded {
			failed = append(failed, fmt.Sprintf("%s into %s (Restore %s/%s)", p.from, p.to, p.request.GetNamespace(), p.request.GetName()))
		}
	}
	start := func(i int) error {
		p := pairs[i]
		obj := p.request
		if p.existing {
			if err := r.replaceEnded(ctx, client, e.Output(), ref, obj); err != nil {
				return fmt.Errorf("the Restore of %s into %s: %w", p.from, p.to, err)
			}
		} else if _, err := client.Resource(restores).Namespace(obj.GetNamespace()).Create(ctx, obj, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("the Restore of %s into %s: %w", p.from, p.to, err)
		}
		fmt.Fprintf(e.Output(), "%s: waiting for Restore %s/%s of %s into %s\n", ref, obj.GetNamespace(), obj.GetName(), p.from, p.to)
		state[i], deadline[i] = pairRestoring, time.Now().Add(timeout)
		return nil
	}
	for {
		open := false
		for i, p := range pairs {
			switch state[i] {
			case pairPending:
				ready, blocked := true, ""
				for _, dep := range p.after {
					j, ok := index[dep]
					switch {
					case !ok && !earlier[dep], ok && state[j] == pairEnded && outcome[j] != api.Succeeded:
						blocked = dep + " did not succeed"
					case ok && state[j] != pairEnded:
						ready = false
					}
				}
				switch {
				case blocked != "":
					end(i, "", blocked)
					continue
				case !ready:
				case len(p.after) > 0:
					if err := r.releaseStoreServers(ctx, client, e.Output(), ref, p.to); err != nil {
						return err
					}
					state[i], deadline[i] = pairReleased, time.Now().Add(timeout)
				default:
					if err := start(i); err != nil {
						return err
					}
				}
			case pairReleased:
				if running, err := r.storeServersReady(ctx, client, p.to); err != nil {
					return err
				} else if running {
					if err := start(i); err != nil {
						return err
					}
				} else if time.Now().After(deadline[i]) {
					return fmt.Errorf("the store servers of %s were not ready within %s", p.to, timeout)
				}
			case pairRestoring:
				phase, err := r.restorePhase(ctx, client, p.request)
				if err != nil {
					return err
				}
				switch phase {
				case api.Succeeded, "Failed", "Stopped":
					end(i, phase, "")
					continue
				}
				if time.Now().After(deadline[i]) {
					return fmt.Errorf("the Restore %s/%s did not end within %s", p.request.GetNamespace(), p.request.GetName(), timeout)
				}
			}
			if state[i] != pairEnded {
				open = true
			}
		}
		if !open {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.poll()):
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d of %d restores did not succeed: %s", len(failed), len(pairs), strings.Join(failed, "; "))
	}
	return nil
}

// restoredByRun says whether a Restore of the run restored the source data set dataSet into its target data set of the
// map: one in the target's namespace, labelled with the run, that imported it and succeeded, as an earlier data step's do.
func (r *SwitchoverSteps) restoredByRun(ctx context.Context, client dynamic.Interface, run, dataSet string, pairs []v1alpha2.SwitchoverPlanDataPair) (bool, error) {
	i := slices.IndexFunc(pairs, func(p v1alpha2.SwitchoverPlanDataPair) bool { return p.From == dataSet })
	if i < 0 {
		return false, nil
	}
	namespace, _, _ := strings.Cut(pairs[i].To, "/")
	list, err := client.Resource(restores).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: "yoink-backup.org/switchover=" + run})
	if err != nil {
		return false, fmt.Errorf("the run's Restores: %w", err)
	}
	for _, item := range list.Items {
		from, _, _ := unstructured.NestedString(item.Object, "spec", "import", "dataSet")
		phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
		if from == dataSet && phase == api.Succeeded {
			return true, nil
		}
	}
	return false, nil
}

// releaseStoreServers adds the target data set's name to its namespace's annotation AnnotationStoreServersReleased, so
// that the restore hold admits the Pods of its store servers if it keeps them waiting; the annotation stays.
func (r *SwitchoverSteps) releaseStoreServers(ctx context.Context, client dynamic.Interface, w io.Writer, ref switchover.StepRef, to string) error {
	namespace, dataSet, _ := strings.Cut(to, "/")
	ns, err := client.Resource(namespaces).Get(ctx, namespace, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("the namespace %s: %w", namespace, err)
	}
	var released []string
	if v := ns.GetAnnotations()[api.AnnotationStoreServersReleased]; v != "" {
		released = strings.Split(v, ",")
	}
	if slices.Contains(released, dataSet) {
		return nil
	}
	released = append(released, dataSet)
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{
		api.AnnotationStoreServersReleased: strings.Join(released, ",")}}})
	if err != nil {
		return err
	}
	if _, err := client.Resource(namespaces).Patch(ctx, namespace, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("releasing the store servers of %s: %w", to, err)
	}
	fmt.Fprintf(w, "%s: the store servers of %s released (namespace %s, annotation %s)\n", ref, to, namespace, api.AnnotationStoreServersReleased)
	return nil
}

// storeServer is one store server of a target data set, as its DataSet's spec.storeServers declares it, read live.
type storeServer struct {
	name                 string
	desired, ready       int64
	generation, observed int64
}

// storeServers reads the store servers the target data set's DataSet declares; a workload that does not exist yet is
// one with no ready replica.
func (r *SwitchoverSteps) storeServers(ctx context.Context, client dynamic.Interface, to string) ([]storeServer, error) {
	namespace, name, _ := strings.Cut(to, "/")
	ds, err := client.Resource(dataSets).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the DataSet %s: %w", to, err)
	}
	declared, _, _ := unstructured.NestedSlice(ds.Object, "spec", "storeServers")
	var servers []storeServer
	for _, d := range declared {
		m, _ := d.(map[string]any)
		kind, _ := m["kind"].(string)
		workload, _ := m["name"].(string)
		gvr := deployments
		if kind == "StatefulSet" {
			gvr = statefulSets
		}
		server := storeServer{name: kind + " " + workload, desired: 1, generation: 1}
		live, err := client.Resource(gvr).Namespace(namespace).Get(ctx, workload, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("the store server %s of %s: %w", server.name, to, err)
		default:
			if n, ok, _ := unstructured.NestedInt64(live.Object, "spec", "replicas"); ok {
				server.desired = n
			}
			server.ready, _, _ = unstructured.NestedInt64(live.Object, "status", "readyReplicas")
			server.generation = live.GetGeneration()
			server.observed, _, _ = unstructured.NestedInt64(live.Object, "status", "observedGeneration")
		}
		servers = append(servers, server)
	}
	return servers, nil
}

// storeServersReady says whether every store server of the target data set has observed its spec and has as many
// ready replicas as it asks for.
func (r *SwitchoverSteps) storeServersReady(ctx context.Context, client dynamic.Interface, to string) (bool, error) {
	servers, err := r.storeServers(ctx, client, to)
	if err != nil {
		return false, err
	}
	for _, s := range servers {
		if s.observed < s.generation || s.ready < s.desired {
			return false, nil
		}
	}
	return true, nil
}

// storeServersRun names a store server of the target data set that has a ready replica, or is empty.
func (r *SwitchoverSteps) storeServersRun(ctx context.Context, client dynamic.Interface, to string) (string, error) {
	servers, err := r.storeServers(ctx, client, to)
	if err != nil {
		return "", err
	}
	for _, s := range servers {
		if s.ready > 0 {
			return s.name, nil
		}
	}
	return "", nil
}

// replaceEnded makes anew an earlier attempt's Restore of the request that ended without success: a Restore never
// runs twice, so a resumed or redone step removes its own failed or stopped Restore, waits until it is gone and creates
// the request again, with the point the earlier attempt pinned. One that succeeded or still runs is kept.
func (r *SwitchoverSteps) replaceEnded(ctx context.Context, client dynamic.Interface, w io.Writer, ref switchover.StepRef, request *unstructured.Unstructured) error {
	ns, name := request.GetNamespace(), request.GetName()
	live, err := client.Resource(restores).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	phase, _, _ := unstructured.NestedString(live.Object, "status", "phase")
	if phase != "Failed" && phase != "Stopped" {
		return nil
	}
	uid := live.GetUID()
	if err := client.Resource(restores).Namespace(ns).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("the earlier attempt's Restore %s/%s (%s) was not removed: %w", ns, name, phase, err)
	}
	fmt.Fprintf(w, "%s: Restore %s/%s of an earlier attempt ended %s: made anew\n", ref, ns, name, phase)
	deadline := time.Now().Add(10 * time.Minute)
	for {
		_, err := client.Resource(restores).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			break
		}
		if err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the earlier attempt's Restore %s/%s is still there after 10m", ns, name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.poll()):
		}
	}
	_, err = client.Resource(restores).Namespace(ns).Create(ctx, request, metav1.CreateOptions{})
	return err
}

// dataPairs are the step's pairs with their points: the step's point, else the plan's default, else the latest; final
// is the run's final point of the source's data set; a run's ID or a point's ID name one.
func (r *SwitchoverSteps) dataPairs(ctx context.Context, e *switchover.Engine, ref switchover.StepRef, s v1alpha2.SwitchoverPlanStep, reader map[string]string, client dynamic.Interface, importName string) ([]dataPair, error) {
	plan := e.Bundle().Plan.Spec
	which := s.Point
	if which == "" && plan.Data.Defaults != nil {
		which = plan.Data.Defaults.Point
	}
	if which == "" {
		which = "latest"
	}
	var pairs []dataPair
	for _, m := range plan.Data.Map {
		if len(s.Select) > 0 && !slices.Contains(s.Select, m.From) {
			continue
		}
		replace := e.Attempt() > 1
		if replace && !slices.Contains(e.ResetPairs(), m.From) {
			// a later attempt's store holds what an earlier attempt and the target's apps wrote
			return nil, fmt.Errorf("attempt %d restores %s, which no reset step of the attempt reset: its store holds what an earlier attempt wrote", e.Attempt(), m.From)
		}
		request := dataRestore(e, ref, importName, m, len(pairs)+1, replace)
		namespace, name := request.GetNamespace(), request.GetName()
		live, err := client.Resource(restores).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		var point string
		switch {
		case err == nil:
			if err := matchesStepRequest(request, live); err != nil {
				return nil, err
			}
			point, _, _ = unstructured.NestedString(live.Object, "spec", "import", "point")
			if !api.ValidRecoveryPointID(point) {
				return nil, fmt.Errorf("the Restore %s/%s has no valid import point", namespace, name)
			}
		case apierrors.IsNotFound(err):
			point, err = r.dataPoint(ctx, e, m.From, which, reader)
			if err != nil {
				return nil, fmt.Errorf("the point of %s: %w", m.From, err)
			}
		default:
			return nil, err
		}
		if err := unstructured.SetNestedField(request.Object, point, "spec", "import", "point"); err != nil {
			return nil, err
		}
		pairs = append(pairs, dataPair{from: m.From, to: m.To, after: m.After, point: point, request: request, existing: live != nil})
	}
	if len(pairs) == 0 {
		return nil, errors.New("the data step selects no pair of spec.data.map")
	}
	return pairs, nil
}

func (r *SwitchoverSteps) dataPoint(ctx context.Context, e *switchover.Engine, from, which string, reader map[string]string) (string, error) {
	plan := e.Bundle().Plan.Spec
	run := ""
	switch which {
	case "latest":
	case "final":
		run = e.Journal.Source.Points[from]
		if run == "" {
			return "", fmt.Errorf("the run has taken no final point of %s yet", from)
		}
	default:
		run = which
	}
	if strings.HasPrefix(run, "sha256:") {
		return run, nil
	}
	return r.pointID(ctx, plan.Source.Cluster, from, run, reader)
}

// dataRestore is the Restore of a data step's pair: an into from the step's import, which replaces what the store holds
// in a rerun's attempt (replace), whose reset step reset the pair.
func dataRestore(e *switchover.Engine, ref switchover.StepRef, importName string, pair v1alpha2.SwitchoverPlanDataPair, ordinal int, replace bool) *unstructured.Unstructured {
	runID := e.Journal.ID
	ns, dataSet, _ := strings.Cut(pair.To, "/")
	restore := objectName(runID, ref.Step, fmt.Sprint(ordinal))
	imported := map[string]any{"name": importName, "dataSet": pair.From}
	if replace {
		imported["replace"] = true
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1alpha2", "kind": "Restore",
		"metadata": map[string]any{"name": restore, "namespace": ns, "labels": map[string]any{"yoink-backup.org/switchover": runID}},
		"spec": map[string]any{
			"mode": api.ModeInto, "dataSetRef": map[string]any{"name": dataSet},
			"import": imported,
			"reason": fmt.Sprintf("switchover %s from %s, step %s", runID, e.Bundle().Plan.Spec.Source.Cluster, ref),
		},
	}}
}

// pointID is the ID of a source data set's point in the plan's repositories, the newest complete one or the one of
// run, read on the workstation as the run's other reads there are: with the workstation's credential from the
// environment. The reader binding is the in-cluster import's, which a store may admit only from the target cluster;
// the lookup takes it only when the environment carries no credential.
func (r *SwitchoverSteps) pointID(ctx context.Context, cluster, dataSet, run string, reader map[string]string) (string, error) {
	if r.PointID != nil {
		return r.PointID(ctx, cluster, dataSet, run)
	}
	env := *r.Env
	getenv := env.Getenv
	if strings.TrimSpace(getenv(s3.EnvAccessKey)) == "" || strings.TrimSpace(getenv(s3.EnvSecretKey)) == "" {
		env.Getenv = func(k string) string {
			switch k {
			case s3.EnvAccessKey:
				return strings.TrimSpace(reader["access_key"])
			case s3.EnvSecretKey:
				return strings.TrimSpace(reader["secret_key"])
			}
			return getenv(k)
		}
	}
	return env.PointID(ctx, r.Stores, cluster, dataSet, run)
}

// PointID is the ID (sha256:<hex> of its manifest) of a data set's point (<namespace>/<name>) of cluster in the
// repositories that stores (the offline restore's store options) name: the newest complete one, or the one of run.
func (e *Env) PointID(ctx context.Context, stores []string, cluster, dataSet, run string) (string, error) {
	fs := flagset.New("point", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts storeOptions
	opts.flags(fs)
	if err := fs.Parse(stores); err != nil {
		return "", err
	}
	locations, err := e.sites(opts)
	if err != nil {
		return "", err
	}
	namespace, name, _ := strings.Cut(dataSet, "/")
	copies, err := e.selectCopies(ctx, locations, namespace, name, cluster, run, time.Time{})
	if err != nil {
		return "", err
	}
	point, err := e.readPoint(ctx, copies)
	if err != nil {
		return "", err
	}
	return repository.PointID(point.data), nil
}

// restorePhase is the phase of a step's Restore, which must still be the step's request.
func (r *SwitchoverSteps) restorePhase(ctx context.Context, client dynamic.Interface, request *unstructured.Unstructured) (string, error) {
	live, err := client.Resource(restores).Namespace(request.GetNamespace()).Get(ctx, request.GetName(), metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if err := matchesStepRequest(request, live); err != nil {
		return "", err
	}
	phase, _, _ := unstructured.NestedString(live.Object, "status", "phase")
	return phase, nil
}

// removeImport deletes a data step's import and its Secrets, telling w what it removed.
func (r *SwitchoverSteps) removeImport(ctx context.Context, client dynamic.Interface, w io.Writer, ref switchover.StepRef, namespace, name string) {
	if err := client.Resource(api.Imports).Delete(ctx, name, metav1.DeleteOptions{}); err == nil {
		fmt.Fprintf(w, "%s: ClusterBackupImport %s removed\n", ref, name)
	} else if !apierrors.IsNotFound(err) {
		fmt.Fprintf(w, "%s: the ClusterBackupImport %s was not removed: %v\n", ref, name, err)
	}
	for _, secret := range []string{name + "-reader", name + "-keys"} {
		if err := client.Resource(secrets).Namespace(namespace).Delete(ctx, secret, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			fmt.Fprintf(w, "%s: the Secret %s/%s was not removed: %v\n", ref, namespace, secret, err)
		}
	}
}

// client is the dynamic client of an API binding's keys.
func (r *SwitchoverSteps) client(keys map[string]string) (dynamic.Interface, error) {
	if r.Dynamic != nil {
		return r.Dynamic(keys)
	}
	cfg, err := kubeapi.RESTConfig(keys)
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(cfg)
}

func (r *SwitchoverSteps) now() time.Time {
	if r.Env != nil && r.Env.Now != nil {
		return r.Env.Now()
	}
	return time.Now()
}

func secretObject(namespace, name string, labels map[string]any, data map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata":   map[string]any{"name": name, "namespace": namespace, "labels": labels},
		"stringData": data,
	}}
}

// objectName is a run's object name for a step and a suffix (none when empty): lower case, at most 63 characters, the
// suffix always kept, so that the objects of one step stay apart.
func objectName(run, step, suffix string) string {
	base := strings.Trim(unsafeObjectName.ReplaceAllString(strings.ToLower(run+"-"+step), "-"), "-")
	limit := 63
	if suffix != "" {
		limit -= len(suffix) + 1
	}
	if len(base) > limit {
		base = strings.TrimRight(base[:limit], "-")
	}
	if suffix == "" {
		return base
	}
	return base + "-" + suffix
}
