package switchover

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/kubeapi"
)

// Clusters builds a client of a cluster from a binding's keys; tests replace it.
type Clusters func(keys map[string]string) (kubernetes.Interface, error)

// KubernetesClusters is the client of the API server a binding's keys name.
func KubernetesClusters(keys map[string]string) (kubernetes.Interface, error) {
	cfg, err := kubeapi.RESTConfig(keys)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}

// inCluster runs an action step as a Pod in the target or source cluster, started with the person's identity
// through that cluster's API binding, for a step that needs the cluster's network: the runtime's image from its
// registry, its files from a ConfigMap and the step's bindings from a Secret, both of the run, the platform's
// security context, /work and /tmp empty. Its output goes to the step's log; such a step has no file outputs.
func (e *Engine) inCluster(ctx context.Context, ref StepRef, s v1alpha2.SwitchoverPlanStep, rec *StepRecord, kind string,
	action *v1alpha2.SwitchoverAction, runtime *v1alpha2.ClusterBackupRuntime, argv []string) error {
	if len(action.Spec.Outputs) > 0 {
		return fmt.Errorf("action %s declares outputs, which a step in a cluster cannot hand back", action.Name)
	}
	binding := e.o.Bundle.Plan.Spec.Target.APIBinding
	if s.Where == "source" {
		binding = e.o.Bundle.Plan.Spec.Source.APIBinding
	}
	if binding == "" {
		return fmt.Errorf("a step in the %s cluster needs the plan's %s API binding", s.Where, s.Where)
	}
	keys, err := e.Keys(binding)
	if err != nil {
		return err
	}
	clusters := e.o.Clusters
	if clusters == nil {
		clusters = KubernetesClusters
	}
	client, err := clusters(keys)
	if err != nil {
		return err
	}
	if len(runtime.Spec.Image.Sources) == 0 || runtime.Spec.Image.Sources[0].Registry == "" {
		return fmt.Errorf("runtime %s names no registry a cluster could pull its image from", runtime.Name)
	}
	image := runtime.Spec.Image.Sources[0].Registry + "@" + runtime.Spec.Image.Digest
	rec.Image = image
	name := containerName(e.Journal.ID, ref.Phase+"-"+ref.Step, kind)
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	labels := map[string]string{"app.kubernetes.io/managed-by": "yoink", "yoink-backup.org/switchover": e.Journal.ID}
	meta := metav1.ObjectMeta{Name: name, Namespace: s.Namespace, Labels: labels}
	var user int64
	if runtime.Spec.User != nil {
		user = *runtime.Spec.User
	}
	if user == 0 {
		user = coordinator.StepUser
	}
	caps := make([]string, len(runtime.Spec.Capabilities))
	for i, c := range runtime.Spec.Capabilities {
		caps[i] = string(c)
	}
	container := core.Container{
		Name: "step", Image: image, Command: argv[:1], Args: argv[1:],
		SecurityContext: coordinator.ContainerSecurity(user, caps),
		VolumeMounts:    []core.VolumeMount{{Name: "work", MountPath: "/work"}, {Name: "tmp", MountPath: "/tmp"}},
	}
	volumes := []core.Volume{
		{Name: "work", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
		{Name: "tmp", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
	}
	cleanup := []func(){}
	defer func() {
		for _, f := range cleanup {
			f()
		}
	}()
	background := context.WithoutCancel(ctx)
	if f := runtime.Spec.Files; f != nil {
		data := map[string]string{}
		for k, v := range f.Items {
			data[k] = string(v)
		}
		if _, err := client.CoreV1().ConfigMaps(s.Namespace).Create(ctx, &core.ConfigMap{ObjectMeta: meta, Data: data}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("the step's files: %w", err)
		}
		cleanup = append(cleanup, func() { _ = client.CoreV1().ConfigMaps(s.Namespace).Delete(background, name, metav1.DeleteOptions{}) })
		mode := int32(0o555)
		volumes = append(volumes, core.Volume{Name: "files", VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: name}, DefaultMode: &mode}}})
		container.VolumeMounts = append(container.VolumeMounts, core.VolumeMount{Name: "files", MountPath: f.MountPath, ReadOnly: true})
	}
	renewing := map[string]func(context.Context, func(map[string]string) error){}
	if len(action.Spec.Bindings) > 0 {
		secret := &core.Secret{ObjectMeta: meta, Data: map[string][]byte{}}
		var items []core.KeyToPath
		for _, own := range sortedKeys(action.Spec.Bindings) {
			if why := e.absentBinding(action, s, own); why != "" {
				if err := e.logAbsent(ref, kind, why); err != nil {
					return err
				}
				continue
			}
			bkeys, renew, err := e.StepKeys(ctx, s.Bind[own])
			if err != nil {
				return fmt.Errorf("binding %s: %w", own, err)
			}
			if renew != nil {
				renewing[own] = renew
			}
			for _, k := range slices.Sorted(maps.Keys(bkeys)) {
				v := []byte(bkeys[k])
				secret.Data[own+"."+k] = v
				items = append(items, core.KeyToPath{Key: own + "." + k, Path: own + "/" + k})
				if f := e.o.Bundle.Formats[action.Spec.Bindings[own].FormatRef]; f != nil {
					for env, key := range f.Spec.Env {
						if string(key) == k {
							container.Env = append(container.Env, core.EnvVar{Name: env, ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{LocalObjectReference: core.LocalObjectReference{Name: name}, Key: own + "." + k}}})
						}
					}
				}
			}
		}
		if _, err := client.CoreV1().Secrets(s.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("the step's bindings: %w", err)
		}
		cleanup = append(cleanup, func() { _ = client.CoreV1().Secrets(s.Namespace).Delete(background, name, metav1.DeleteOptions{}) })
		mode := int32(0o400)
		volumes = append(volumes, core.Volume{Name: "bindings", VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: name, Items: items, DefaultMode: &mode}}})
		container.VolumeMounts = append(container.VolumeMounts, core.VolumeMount{Name: "bindings", MountPath: "/bindings", ReadOnly: true})
	}
	no := false
	pod := &core.Pod{ObjectMeta: meta, Spec: core.PodSpec{
		RestartPolicy: core.RestartPolicyNever, AutomountServiceAccountToken: &no, EnableServiceLinks: &no,
		Containers: []core.Container{container}, Volumes: volumes,
		SecurityContext: &core.PodSecurityContext{SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault}},
	}}
	_ = client.CoreV1().Pods(s.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if _, err := client.CoreV1().Pods(s.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("the step's Pod: %w", err)
	}
	cleanup = append(cleanup, func() { _ = client.CoreV1().Pods(s.Namespace).Delete(background, name, metav1.DeleteOptions{}) })
	// the Pod carries the person's token of the moment: the run renews it in the Secret while it waits for the Pod
	for _, own := range sortedKeys(renewing) {
		stop := keep(ctx, renewing[own], func(renewed map[string]string) error {
			data := map[string][]byte{}
			for k, v := range renewed {
				data[own+"."+k] = []byte(v)
			}
			patch, err := json.Marshal(map[string]any{"data": data})
			if err != nil {
				return err
			}
			_, err = client.CoreV1().Secrets(s.Namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
			return err
		})
		defer stop()
	}
	timeout := time.Hour
	if s.Timeout != nil && s.Timeout.Duration > 0 {
		timeout = s.Timeout.Duration
	}
	deadline := time.Now().Add(timeout)
	var phase core.PodPhase
	for {
		live, err := client.CoreV1().Pods(s.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		phase = live.Status.Phase
		if phase == core.PodSucceeded || phase == core.PodFailed {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the step's Pod %s/%s did not end within %s (%s)", s.Namespace, name, timeout, phase)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(e.pollInterval()):
		}
	}
	log, err := e.logFile(ref, kind)
	if err != nil {
		return err
	}
	defer log.Close()
	if stream, err := client.CoreV1().Pods(s.Namespace).GetLogs(name, &core.PodLogOptions{}).Stream(ctx); err == nil {
		_, _ = io.Copy(io.MultiWriter(log, e.o.Err), stream)
		_ = stream.Close()
	}
	code := 0
	if phase == core.PodFailed {
		code = 1
	}
	rec.Attempts[len(rec.Attempts)-1].ExitCode = &code
	if phase == core.PodFailed {
		return fmt.Errorf("%s failed in the %s cluster (its output: %s)", kind, s.Where, log.Name())
	}
	return nil
}

func (e *Engine) pollInterval() time.Duration {
	if e.o.PollInterval > 0 {
		return e.o.PollInterval
	}
	return 3 * time.Second
}
