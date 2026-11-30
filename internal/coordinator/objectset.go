package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A versionedObjectSet artifact names an input of the procedure (its source) whose exact versions the capture
// inventories; the seal stores them (worker/objectset.go). It reads them with the credential of the one capture binding
// that reads that input, as a job-owned copy that ends with the seal.

// SealObjectSet is what a seal Job learns of one object set: the artifact, its inventory's path within the point and the
// directory its read-only credential is mounted at.
type SealObjectSet struct {
	Artifact    string `json:"artifact"`
	Inventory   string `json:"inventory"`
	Credentials string `json:"credentials"`
}

// sealObjectSet is an object set of the frozen procedure with the capture binding that reads its source.
type sealObjectSet struct {
	SealObjectSet
	binding struct{ From, GrantRef, ConfigRef string }
	// workers is how many objects of the set its procedure has the seal store at once; 0 when it names none
	workers int
}

// objectSetDir is where a seal Job finds an object set's credential.
func objectSetDir(artifact string) string { return api.ObjectSetsDir + "/" + artifact }

// objectSetSecret is the name of a seal's copy of its n-th object set's credential.
func objectSetSecret(seal string, n int) string { return fmt.Sprintf("%s-objects-%d", seal, n) }

// objectSets are the frozen procedure's versionedObjectSet artifacts, sorted by name, each with the one capture binding
// that reads its source input.
func objectSets(c enrollment.CaptureCatalog) ([]sealObjectSet, error) {
	var spec struct {
		Artifacts map[string]struct {
			Type      string `json:"type"`
			Inventory string `json:"inventory"`
			Source    string `json:"source"`
			Workers   int    `json:"workers"`
		} `json:"artifacts"`
		CaptureBindings map[string]struct {
			From      string `json:"from"`
			GrantRef  string `json:"grantRef"`
			ConfigRef string `json:"configRef"`
		} `json:"captureBindings"`
	}
	if err := api.Decode(c.Procedure.Object, &spec, "spec"); err != nil {
		return nil, declaration(err)
	}
	var out []sealObjectSet
	for _, name := range slices.Sorted(maps.Keys(spec.Artifacts)) {
		a := spec.Artifacts[name]
		if a.Type != "versionedObjectSet" {
			continue
		}
		inventory, ok := strings.CutPrefix(a.Inventory, "/point/")
		if !ok || inventory == "" || a.Source == "" {
			return nil, declaration(fmt.Errorf("object set %s needs an inventory in the point and a source input", name))
		}
		set := sealObjectSet{SealObjectSet: SealObjectSet{Artifact: name, Inventory: inventory, Credentials: objectSetDir(name)}, workers: a.Workers}
		found := 0
		for _, b := range spec.CaptureBindings {
			if b.From == "inputs."+a.Source {
				set.binding = struct{ From, GrantRef, ConfigRef string }{b.From, b.GrantRef, b.ConfigRef}
				found++
			}
		}
		if found != 1 || set.binding.GrantRef == "" || set.binding.ConfigRef == "" {
			return nil, declaration(fmt.Errorf("object set %s needs exactly one capture binding of its source %s, found %d", name, a.Source, found))
		}
		out = append(out, set)
	}
	return out, nil
}

// objectSetVolumes are a seal Job's mounts of its object sets' credentials.
func objectSetVolumes(seal string, sets []sealObjectSet) ([]core.VolumeMount, []core.Volume) {
	var mounts []core.VolumeMount
	var volumes []core.Volume
	for i, s := range sets {
		volume := fmt.Sprintf("object-set-%d", i)
		mounts = append(mounts, core.VolumeMount{Name: volume, MountPath: s.Credentials, ReadOnly: true})
		volumes = append(volumes, core.Volume{Name: volume, VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: objectSetSecret(seal, i)}}})
	}
	return mounts, volumes
}

// resolveObjectSets resolves each object set's grant to the Secret and keys it copies, before the seal Job exists: a
// grant that does not resolve, or gives the seal more than a Secret's keys, fails the run without a Job.
func (r *Runner) resolveObjectSets(ctx context.Context, c enrollment.CaptureCatalog, sets []sealObjectSet) ([]Granted, error) {
	out := make([]Granted, len(sets))
	for i, s := range sets {
		g, f, err := r.bindingResources(ctx, s.binding.GrantRef, s.binding.ConfigRef)
		if err != nil {
			return nil, declaration(err)
		}
		source, err := r.bindingSource(ctx, c, s.binding.From)
		if err != nil {
			return nil, declaration(err)
		}
		if out[i], err = g.Resolve(c.DataSet.GetNamespace(), source); err != nil {
			return nil, declaration(err)
		}
		if out[i].Secret == "" || len(out[i].Files) > 0 || out[i].Token != nil || out[i].Claim != "" {
			return nil, declaration(fmt.Errorf("the object set's grant %s gives the seal a Secret's keys and nothing else", s.binding.GrantRef))
		}
		if err := f.Check(out[i]); err != nil {
			return nil, declaration(err)
		}
	}
	return out, nil
}

// grantObjectSets gives the seal Job a copy of each object set's resolved credential, owned by the Job.
func (r *Runner) grantObjectSets(ctx context.Context, c enrollment.CaptureCatalog, sealJob metav1.Object, catalogDigest string, sets []sealObjectSet, granted []Granted) error {
	for i, s := range sets {
		secrets := r.Kube.CoreV1().Secrets(granted[i].Namespace)
		id := GrantIdentity{
			Name: objectSetSecret(sealJob.GetName(), i), JobName: sealJob.GetName(), JobUID: sealJob.GetUID(), StepDigest: catalogDigest,
			SourceUID: r.sourceUID(c, s.binding.From), GrantRef: s.binding.GrantRef, ConfigRef: s.binding.ConfigRef,
		}
		if _, err := secrets.Get(ctx, id.Name, metav1.GetOptions{}); err == nil {
			continue
		} else if !apierrors.IsNotFound(err) {
			return err
		}
		data, _, err := grantedData(granted[i], func(name string) (map[string][]byte, error) {
			source, err := secrets.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}
			return source.Data, nil
		}, nil)
		if err != nil {
			return declaration(err)
		}
		if _, _, err := getOrCreate(ctx, secrets, GrantSecret(granted[i].Namespace, data, id)); err != nil {
			return err
		}
	}
	return nil
}

// abandonSeal removes a seal Job whose credentials could not be granted, and the copies already made: the run fails, and
// the coordinator does not come back to it.
func (r *Runner) abandonSeal(ctx context.Context, backup *unstructured.Unstructured, seal string, sets []sealObjectSet) error {
	background := metav1.DeletePropagationBackground
	err := r.Kube.BatchV1().Jobs(backup.GetNamespace()).Delete(ctx, seal, metav1.DeleteOptions{PropagationPolicy: &background})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return r.revokeObjectSets(ctx, backup, seal, sets)
}

// sealJobName is the name of a run's seal Job and of its ConfigMap.
func sealJobName(backup metav1.Object) string { return fmt.Sprintf("yk-%.12s-seal", backup.GetUID()) }

// removeSeal removes a stopped run's seal Job, whether or not its start was recorded, and every credential copy made
// for it: the copies are numbered from 0, so the first one missing ends them.
func (r *Runner) removeSeal(ctx context.Context, backup *unstructured.Unstructured) error {
	ns, seal := backup.GetNamespace(), sealJobName(backup)
	background := metav1.DeletePropagationBackground
	if err := ignoreGone(r.Kube.BatchV1().Jobs(ns).Delete(ctx, seal, metav1.DeleteOptions{PropagationPolicy: &background})); err != nil {
		return err
	}
	for i := 0; ; i++ {
		err := r.Kube.CoreV1().Secrets(ns).Delete(ctx, objectSetSecret(seal, i), metav1.DeleteOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// revokeObjectSets removes a finished seal's credential copies.
func (r *Runner) revokeObjectSets(ctx context.Context, backup *unstructured.Unstructured, seal string, sets []sealObjectSet) error {
	for i := range sets {
		err := r.Kube.CoreV1().Secrets(backup.GetNamespace()).Delete(ctx, objectSetSecret(seal, i), metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// objectSetConfig is the seal ConfigMap's objectsets.json.
func objectSetConfig(sets []sealObjectSet) (string, error) {
	out := make([]SealObjectSet, len(sets))
	for i, s := range sets {
		out[i] = s.SealObjectSet
	}
	raw, err := json.Marshal(out)
	return string(raw), err
}
