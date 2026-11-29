package dispatch

import (
	"context"
	"errors"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

type PinnedObject struct {
	Name            string    `json:"name"`
	UID             types.UID `json:"uid"`
	ResourceVersion string    `json:"resourceVersion"`
}

type grantKeys map[string]bool

// Explicit keys keep the job from implicitly acquiring additional credentials.
func (keys grantKeys) add(pin *PinnedObject, name, key string, optional *bool) error {
	if pin == nil || name != pin.Name || len(validation.IsConfigMapKey(key)) != 0 || (optional != nil && *optional) {
		return errors.New("capture Secret reference requires a pinned grant and explicit required key")
	}
	keys[key] = true
	return nil
}

func (keys grantKeys) volume(pin *PinnedObject, name string, items []core.KeyToPath, optional *bool) error {
	if len(items) == 0 {
		return errors.New("capture Secret volume must explicitly select each key")
	}
	for _, item := range items {
		if err := keys.add(pin, name, item.Key, optional); err != nil {
			return err
		}
	}
	return nil
}

func grantSecretKeys(p *core.PodSpec, pin *PinnedObject) (grantKeys, error) {
	keys := grantKeys{}
	volumes := map[string]bool{}
	for _, v := range p.Volumes {
		if s := v.Secret; s != nil {
			if err := keys.volume(pin, s.SecretName, s.Items, s.Optional); err != nil {
				return nil, err
			}
			volumes[v.Name] = true
		}
		if proj := v.Projected; proj != nil {
			for _, source := range proj.Sources {
				if s := source.Secret; s != nil {
					if err := keys.volume(pin, s.Name, s.Items, s.Optional); err != nil {
						return nil, err
					}
					volumes[v.Name] = true
				}
			}
		}
	}
	for _, group := range []struct {
		native     bool
		containers []core.Container
	}{{false, p.InitContainers}, {true, p.Containers}} {
		for _, c := range group.containers {
			for _, e := range c.EnvFrom {
				if e.SecretRef != nil {
					return nil, errors.New("capture cannot import a whole Secret as its environment")
				}
			}
			for _, e := range c.Env {
				if e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil {
					continue
				}
				s := e.ValueFrom.SecretKeyRef
				if !group.native {
					return nil, errors.New("capture init containers cannot receive native binding credentials")
				}
				if err := keys.add(pin, s.Name, s.Key, s.Optional); err != nil {
					return nil, err
				}
			}
			for _, m := range c.VolumeMounts {
				if _, isSecret := volumes[m.Name]; isSecret {
					if !group.native || !m.ReadOnly {
						return nil, errors.New("capture binding volume belongs only in a read-only native mount")
					}
					volumes[m.Name] = false
				}
			}
		}
	}
	for _, unused := range volumes {
		if unused {
			return nil, errors.New("capture Secret volume has no native mount")
		}
	}
	return keys, nil
}

func (a *Approval) checkGrantSecret(ctx context.Context, client kubernetes.Interface, step procedure.Step) error {
	if !granted(step) {
		return nil
	}
	pin := a.GrantSecret
	keys, err := grantSecretKeys(&a.Job.Spec.Template.Spec, pin)
	if err != nil {
		return err
	}
	if pin == nil {
		return nil
	}
	g := step.Grant
	if pin.UID == "" || pin.ResourceVersion == "" || len(validation.IsDNS1123Subdomain(pin.Name)) != 0 || g.GrantRef == "" || g.ConfigRef == "" || len(keys) == 0 {
		return errors.New("capture binding requires an exact Secret identity and declared credential consumer")
	}
	sourceUID := a.SubjectUID
	if g.From != "subjectRef" && step.Phase == "prepare" {
		return errors.New("a prepare binding reads the store it restores into only")
	}
	// an into's grant is on its target, whose UID the approval names as its subject; no other step binds a target
	if (g.From == "target") != (step.Phase == "into") {
		return errors.New("an into binding, and only one, writes into its target")
	}
	if g.From != "subjectRef" && g.From != "target" {
		input, ok := strings.CutPrefix(g.From, "inputs.")
		if !ok {
			return errors.New("invalid capture binding source")
		}
		sourceUID = string(a.CaptureInputs[input].UID)
	}
	// The execution account needs get only on the pre-provisioned, job-owned grant in its own namespace.
	secret, err := client.CoreV1().Secrets(a.Job.Namespace).Get(ctx, pin.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if secret.UID != pin.UID || secret.ResourceVersion != pin.ResourceVersion || secret.DeletionTimestamp != nil || secret.Immutable == nil || !*secret.Immutable || secret.Type != core.SecretTypeOpaque || len(secret.OwnerReferences) != 1 {
		return errors.New("capture grant is mutable, replaced or lacks exclusive Job ownership")
	}
	owner := secret.OwnerReferences[0]
	tags := secret.Annotations
	if owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.Name != a.Job.Name || owner.UID != a.Job.UID || tags[api.Key("step-digest")] != a.StepDigest || sourceUID == "" || tags[api.Key("grant-source-uid")] != sourceUID || tags[api.Key("grant-ref")] != g.GrantRef || tags[api.Key("grant-config-ref")] != g.ConfigRef {
		return errors.New("capture grant differs from the frozen step, Job or binding source")
	}
	if len(keys) != len(secret.Data) {
		return errors.New("capture grant must contain exactly the selected keys")
	}
	for key := range keys {
		if _, ok := secret.Data[key]; !ok {
			return errors.New("capture grant lacks a selected key")
		}
	}
	return nil
}

// grantedTokenInInit reports whether an init container other than the claim mounts the granted token: it is the tool
// container's alone.
func grantedTokenInInit(p core.PodSpec, audience string) bool {
	if audience == "" || len(p.InitContainers) < 2 {
		return false
	}
	spec := core.PodSpec{Volumes: p.Volumes, InitContainers: p.InitContainers[1:]}
	return ExposesClaimCredentials(spec, audience)
}

// checkCopyMounts holds the Pod to the step's own objects: a ConfigMap only of its plan, the cluster's CA beside the
// claim's token and its granted files' copy, and a read-only claim only of its granted volume's copy.
func (a *Approval) checkCopyMounts(p core.PodSpec) error {
	for _, v := range p.Volumes {
		if cm := v.ConfigMap; cm != nil && cm.Name != a.Ticket {
			return errors.New("a step mounts no ConfigMap but its plan")
		}
		if pr := v.Projected; pr != nil {
			for _, src := range pr.Sources {
				if cm := src.ConfigMap; cm != nil && cm.Name != "kube-root-ca.crt" && (a.GrantConfigMap == nil || cm.Name != a.GrantConfigMap.Name) {
					return errors.New("a step mounts no ConfigMap but its granted files' copy")
				}
			}
		}
		if pvc := v.PersistentVolumeClaim; pvc != nil && pvc.ReadOnly && (a.GrantVolume == nil || pvc.ClaimName != a.GrantVolume.Name) {
			return errors.New("a step mounts no claim read-only but its granted volume's copy")
		}
	}
	return nil
}

// checkGrantCopies checks, before the step is released, that its granted files' copy and its granted volume's copy are
// the exact objects the approval pinned and belong to its Job alone.
func (a *Approval) checkGrantCopies(ctx context.Context, client kubernetes.Interface) error {
	owned := func(o metav1.Object) bool {
		owner := metav1.GetControllerOf(o)
		return owner != nil && owner.Kind == "Job" && owner.UID == a.Job.UID && len(o.GetOwnerReferences()) == 1
	}
	if pin := a.GrantConfigMap; pin != nil {
		cm, err := client.CoreV1().ConfigMaps(a.Job.Namespace).Get(ctx, pin.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if cm.UID != pin.UID || cm.ResourceVersion != pin.ResourceVersion || cm.DeletionTimestamp != nil || cm.Immutable == nil || !*cm.Immutable || !owned(cm) {
			return errors.New("the granted files' copy is mutable, replaced or not the step Job's")
		}
	}
	if pin := a.GrantVolume; pin != nil {
		pvc, err := client.CoreV1().PersistentVolumeClaims(a.Job.Namespace).Get(ctx, pin.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		// a claim's resourceVersion moves as it binds: its identity is its UID and its owner
		if pvc.UID != pin.UID || pvc.DeletionTimestamp != nil || !owned(pvc) {
			return errors.New("the granted volume's copy is replaced or not the step Job's")
		}
	}
	return nil
}
