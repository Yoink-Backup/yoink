package coordinator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/dispatch"

	authentication "k8s.io/api/authentication/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// VolumeSnapshots are the CSI snapshots of the claims a grant gives a step a frozen copy of.
var VolumeSnapshots = schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}

// bindingRef is a procedure binding's declaration: its source and its grant and format.
type bindingRef struct {
	From      string `json:"from"`
	GrantRef  string `json:"grantRef"`
	ConfigRef string `json:"configRef"`
}

// grantedBinding is a step's binding resolved from its grant and format, and what its Job's release creates for it.
type grantedBinding struct {
	Binding   *Binding
	granted   Granted
	ref       bindingRef
	sourceUID types.UID
	// account is the subject ServiceAccount's name, for an apiServerToken grant
	account string
}

// grantBinding resolves a step's binding for the Job name: what the grant gives the step for its source, placed as
// the format says, by default under /bindings/<binding>.<what>. A projected token for one of the API server's audiences
// is refused: a step signs in to a store, never to the cluster. The one deliberate exception is an apiServerToken
// grant, for a procedure whose store is the cluster's own state: the platform's grant and the subject, a ServiceAccount
// of the DataSet's namespace whose annotation APITokenAnnotation names that grant, must both consent, and the step
// gets a token the coordinator requests for it alone, which expires with the step and dies with its Job (issue). What
// that account may read is what the platform's RBAC gives it.
func (r *Runner) grantBinding(ctx context.Context, ns, job, name string, ref bindingRef, source *unstructured.Unstructured, sourceUID types.UID) (*grantedBinding, error) {
	g, f, err := r.bindingResources(ctx, ref.GrantRef, ref.ConfigRef)
	if err != nil {
		return nil, declaration(err)
	}
	granted, err := g.Resolve(ns, source)
	if err != nil {
		return nil, declaration(err)
	}
	if err := f.Check(granted); err != nil {
		return nil, declaration(err)
	}
	if t := granted.Token; t != nil && slices.Contains(r.APIAudiences, t.Audience) {
		return nil, declaration(fmt.Errorf("grant %s gives a token for the API server's audience %q", ref.GrantRef, t.Audience))
	}
	if granted.APIToken != nil && (source.GetNamespace() != ns || source.GetAnnotations()[APITokenAnnotation] != ref.GrantRef) {
		return nil, declaration(fmt.Errorf("the ServiceAccount %s of namespace %s does not consent to grant %s: its annotation %s must name it",
			source.GetName(), ns, ref.GrantRef, APITokenAnnotation))
	}
	b := &Binding{Name: name, Keys: granted.AllKeys(), Env: f.Env, Token: granted.Token}
	secretFiles, configFiles := false, false
	for _, group := range slices.Sorted(maps.Keys(granted.Files)) {
		files := BindingFiles{Group: group, Path: cmp.Or(f.FilePaths[group], path.Join(bindingsPath, name+".files", group))}
		for i, src := range granted.Files[group] {
			for _, item := range src.Items {
				files.Items = append(files.Items, BindingFile{Key: fileKey(group, i, item.Key), Path: item.Path, Mode: item.Mode, FromSecret: src.Secret != ""})
				secretFiles = secretFiles || src.Secret != ""
				configFiles = configFiles || src.ConfigMap != ""
			}
		}
		b.Files = append(b.Files, files)
	}
	if granted.Secret != "" || secretFiles || granted.APIToken != nil {
		b.Secret = job + "-grant"
	}
	if configFiles {
		b.ConfigMap = job + "-files"
	}
	if b.Token != nil {
		b.TokenPath = cmp.Or(f.TokenPath, path.Join(bindingsPath, name+".token"))
	}
	if granted.Claim != "" {
		b.Volume = job + "-source"
		b.VolumePath = cmp.Or(f.VolumePath, path.Join(bindingsPath, name+".volume"))
	}
	if err := distinctMounts(b); err != nil {
		return nil, declaration(fmt.Errorf("binding %s: %w", name, err))
	}
	return &grantedBinding{Binding: b, granted: granted, ref: ref, sourceUID: sourceUID, account: source.GetName()}, nil
}

// distinctMounts refuses a binding whose directories coincide or nest: the keys' directory, each file group's, the
// token's and the volume's are mounts of one container, which must neither repeat nor shadow one another. The step's
// writable directories must stay apart from them as well, but may nest among themselves: each is an empty directory, so
// a mount point inside one of them is writable.
func distinctMounts(b *Binding, writable ...string) error {
	var dirs []string
	if len(b.Keys) > 0 {
		dirs = append(dirs, path.Join(bindingsPath, b.Name))
	}
	for _, f := range b.Files {
		dirs = append(dirs, f.Path)
	}
	if b.Token != nil {
		dirs = append(dirs, b.TokenPath)
	}
	if b.Volume != "" {
		dirs = append(dirs, b.VolumePath)
	}
	for i, a := range dirs {
		for _, other := range append(slices.Clone(dirs[i+1:]), writable...) {
			if a == other || strings.HasPrefix(a, other+"/") || strings.HasPrefix(other, a+"/") {
				return fmt.Errorf("the directories %s and %s coincide or nest", a, other)
			}
		}
	}
	return nil
}

// issued are the objects a step's grant gave its Job, which the approval pins: the copy of the granted Secret keys and
// secret files, the copy of the granted ConfigMap files and the frozen copy of the granted claim.
type issued struct {
	Secret, ConfigMap, Volume *dispatch.PinnedObject
}

// issue creates what the binding gives the step once its Job exists, each owned by the Job so that it ends with it:
// the copy of the granted Secret keys and secret files, the copy of the granted ConfigMap files, and the frozen copy of
// the granted claim (a VolumeSnapshot and a claim restored from it, which the step's Pod waits for). It reads the
// sources only for a copy that does not exist yet, so a step that runs keeps its copies whatever happens to the sources
// meanwhile, and a copy that is not the Job's refuses the step.
func (r *Runner) issue(ctx context.Context, gb *grantedBinding, job *batch.Job, stepDigest string) (issued, error) {
	ns := gb.granted.Namespace
	readSecret := func(name string) (map[string][]byte, error) {
		s, err := r.Kube.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		return s.Data, nil
	}
	readConfig := func(name string) (map[string]string, error) {
		c, err := r.Kube.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		return c.Data, nil
	}
	b := gb.Binding
	ownedBy := []metav1.OwnerReference{jobOwner(job)}
	var out issued
	if b.ConfigMap != "" {
		cm, err := ensureJobOwned(ctx, r.Kube.CoreV1().ConfigMaps(ns), b.ConfigMap, job, func() (*core.ConfigMap, error) {
			_, configs, err := grantedData(gb.granted, nil, readConfig)
			if err != nil {
				return nil, declaration(err)
			}
			yes := true
			return &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: b.ConfigMap, Namespace: ns, OwnerReferences: ownedBy}, Immutable: &yes, Data: configs}, nil
		})
		if err != nil {
			return out, err
		}
		out.ConfigMap = pin(cm)
	}
	if b.Volume != "" {
		claim, err := r.freezeClaim(ctx, ns, b.Volume, gb.granted, job)
		if err != nil {
			return out, err
		}
		out.Volume = pin(claim)
	}
	if b.Secret != "" {
		id := GrantIdentity{Name: b.Secret, JobName: job.Name, JobUID: job.UID, StepDigest: stepDigest, SourceUID: gb.sourceUID, GrantRef: gb.ref.GrantRef, ConfigRef: gb.ref.ConfigRef}
		secret, err := ensureJobOwned(ctx, r.Kube.CoreV1().Secrets(ns), b.Secret, job, func() (*core.Secret, error) {
			secrets, _, err := grantedData(gb.granted, readSecret, nil)
			if err != nil {
				return nil, declaration(err)
			}
			if gb.granted.APIToken != nil {
				token, ca, err := r.apiToken(ctx, gb, job)
				if err != nil {
					return nil, err
				}
				secrets[APITokenKey], secrets[APICAKey] = token, ca
			}
			return GrantSecret(ns, secrets, id), nil
		})
		if err != nil {
			return out, err
		}
		out.Secret = pin(secret)
	}
	return out, nil
}

// apiToken requests the API server token an apiServerToken grant gives the step: of the subject's ServiceAccount, for
// the API server's audiences, expiring with the Job's deadline (at least 10 minutes, at most the grant's expiry), and
// bound to the Job's own Secret <job>-api-token, so the API server stops accepting it once the Job and that Secret are
// gone. It returns the token and the cluster's CA certificate (the namespace's kube-root-ca.crt).
func (r *Runner) apiToken(ctx context.Context, gb *grantedBinding, job *batch.Job) ([]byte, []byte, error) {
	ns, account := gb.granted.Namespace, gb.account
	yes := true
	anchor, err := ensureJobOwned(ctx, r.Kube.CoreV1().Secrets(ns), job.Name+"-api-token", job, func() (*core.Secret, error) {
		return &core.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-api-token", Namespace: ns, OwnerReferences: []metav1.OwnerReference{jobOwner(job)},
				Annotations: map[string]string{api.Key("api-token-account"): account, api.Key("grant-ref"): gb.ref.GrantRef}},
			Immutable: &yes, Type: core.SecretTypeOpaque,
		}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	expiry := int64(600)
	if d := job.Spec.ActiveDeadlineSeconds; d != nil && *d > expiry {
		expiry = *d
	}
	expiry = min(expiry, gb.granted.APIToken.ExpirationSeconds)
	request := &authentication.TokenRequest{Spec: authentication.TokenRequestSpec{
		Audiences: slices.Clone(r.APIAudiences), ExpirationSeconds: &expiry,
		BoundObjectRef: &authentication.BoundObjectReference{APIVersion: "v1", Kind: "Secret", Name: anchor.Name, UID: anchor.UID},
	}}
	issued, err := r.Kube.CoreV1().ServiceAccounts(ns).CreateToken(ctx, account, request, metav1.CreateOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("the API server token of ServiceAccount %s: %w", account, err)
	}
	if issued.Status.Token == "" {
		return nil, nil, fmt.Errorf("the API server issued no token of ServiceAccount %s", account)
	}
	root, err := r.Kube.CoreV1().ConfigMaps(ns).Get(ctx, "kube-root-ca.crt", metav1.GetOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("the cluster's CA certificate: %w", err)
	}
	return []byte(issued.Status.Token), []byte(root.Data["ca.crt"]), nil
}

func pin(o metav1.Object) *dispatch.PinnedObject {
	return &dispatch.PinnedObject{Name: o.GetName(), UID: o.GetUID(), ResourceVersion: o.GetResourceVersion()}
}

// ensureJobOwned returns the named object of the step's Job, made by build when it does not exist yet; one of the same
// name that the Job does not control belongs to someone else and refuses the step.
func ensureJobOwned[T metav1.Object](ctx context.Context, c getCreator[T], name string, job *batch.Job, build func() (T, error)) (T, error) {
	got, err := c.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		want, buildErr := build()
		if buildErr != nil {
			return got, buildErr
		}
		got, err = c.Create(ctx, want, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			got, err = c.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return got, err
	}
	if owner := metav1.GetControllerOf(got); owner == nil || owner.UID != job.UID {
		return got, fmt.Errorf("%s is not the copy of step Job %s", name, job.Name)
	}
	return got, nil
}

func jobOwner(job *batch.Job) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &controller}
}

// freezeClaim takes a VolumeSnapshot of the granted claim and restores it into the claim name, of the source's class
// and size, which the step mounts read-only: a copy of the claim as it was when the step was released. Once the copy
// exists, the source is not read again.
func (r *Runner) freezeClaim(ctx context.Context, ns, name string, granted Granted, job *batch.Job) (*core.PersistentVolumeClaim, error) {
	ownedBy := []metav1.OwnerReference{jobOwner(job)}
	claims := r.Kube.CoreV1().PersistentVolumeClaims(ns)
	return ensureJobOwned(ctx, claims, name, job, func() (*core.PersistentVolumeClaim, error) {
		source, err := claims.Get(ctx, granted.Claim, metav1.GetOptions{})
		if err != nil {
			return nil, declaration(fmt.Errorf("the granted claim %s: %w", granted.Claim, err))
		}
		snapshots := r.Platform.Resource(VolumeSnapshots).Namespace(ns)
		existing, err := snapshots.Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			snapshot := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": VolumeSnapshots.GroupVersion().String(), "kind": "VolumeSnapshot",
				"metadata": map[string]any{"name": name, "namespace": ns},
				"spec":     map[string]any{"volumeSnapshotClassName": granted.SnapshotClass, "source": map[string]any{"persistentVolumeClaimName": granted.Claim}},
			}}
			snapshot.SetOwnerReferences(ownedBy)
			if _, err := snapshots.Create(ctx, snapshot, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
				return nil, err
			}
		case err != nil:
			return nil, err
		default:
			if owner := metav1.GetControllerOf(existing); owner == nil || owner.UID != job.UID {
				return nil, fmt.Errorf("the snapshot %s is not step Job %s's", name, job.Name)
			}
		}
		size := source.Spec.Resources.Requests[core.ResourceStorage]
		if q, ok := source.Status.Capacity[core.ResourceStorage]; ok && q.Cmp(size) > 0 {
			size = q
		}
		group := VolumeSnapshots.Group
		return &core.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, OwnerReferences: ownedBy, Labels: map[string]string{api.Key("source-copy"): granted.Claim}},
			Spec: core.PersistentVolumeClaimSpec{
				AccessModes:      []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
				StorageClassName: source.Spec.StorageClassName,
				DataSource:       &core.TypedLocalObjectReference{APIGroup: &group, Kind: "VolumeSnapshot", Name: name},
				Resources:        core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse(size.String())}},
			},
		}, nil
	})
}

// releaseGranted removes what a finished step was given: the copies of its Secret and ConfigMap files and the frozen
// copy of its claim, which its Job owns but which end with the step, not with the retained Job.
func (r *Runner) releaseGranted(ctx context.Context, ns, job string) error {
	return errors.Join(
		ignoreGone(r.Kube.CoreV1().Secrets(ns).Delete(ctx, job+"-grant", metav1.DeleteOptions{})),
		ignoreGone(r.Kube.CoreV1().ConfigMaps(ns).Delete(ctx, job+"-files", metav1.DeleteOptions{})),
		ignoreGone(r.Kube.CoreV1().PersistentVolumeClaims(ns).Delete(ctx, job+"-source", metav1.DeleteOptions{})),
		ignoreGone(r.Platform.Resource(VolumeSnapshots).Namespace(ns).Delete(ctx, job+"-source", metav1.DeleteOptions{})),
	)
}
