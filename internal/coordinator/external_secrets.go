package coordinator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// componentRunSecrets labels the Secret of a Restore's run secrets in the namespace for external points.
const componentRunSecrets = "external-run-secrets"

// runSecretsName names the Secret of a Restore's run secrets, after the Restore's UID like its copy.
func runSecretsName(uid string) string {
	return "yoink-run-" + strings.TrimPrefix(externalpoints.CopyName(uid), externalpoints.CopyPrefix)
}

// mintRunSecrets makes the Secret of the run secrets the procedure declares (externalPoints.runSecrets) for one
// Restore, before its restore Job: a fresh random value per name, which only the Secret ever holds. A Secret that
// exists already is this Restore's from an earlier pass and stays as it is, so every step reads the same values.
func (r *Runner) mintRunSecrets(ctx context.Context, run externalRun, restore *unstructured.Unstructured) error {
	names := run.proc.ExternalPoints.RunSecrets
	if len(names) == 0 {
		return nil
	}
	uid := string(restore.GetUID())
	secrets := r.Kube.CoreV1().Secrets(r.External.Namespace)
	data := map[string][]byte{}
	for _, name := range names {
		data[name] = []byte(externalpoints.NewRunSecret())
	}
	want := &core.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.External.Namespace, Name: runSecretsName(uid),
			Labels:      map[string]string{api.Key("component"): componentRunSecrets, api.Key("run"): uid},
			Annotations: map[string]string{api.Key("restore"): restore.GetNamespace() + "/" + restore.GetName()}},
		Type: core.SecretTypeOpaque, Data: data,
	}
	_, err := secrets.Create(ctx, want, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	held, err := secrets.Get(ctx, want.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if held.Labels[api.Key("run")] != uid {
		return declaration(fmt.Errorf("the Secret %s of the run secrets is not this Restore's", want.Name))
	}
	for _, name := range names {
		if len(held.Data[name]) == 0 {
			return declaration(fmt.Errorf("the Secret %s of the run secrets holds no %s", want.Name, name))
		}
	}
	return nil
}

// runSecretEnv gives a step's container the run secrets it names, from the Restore's Secret: its program reads them
// and fills $(run.<name>), and the values never stand in the Job.
func runSecretEnv(uid string, step externalStep) []core.EnvVar {
	no := false
	var env []core.EnvVar
	for _, name := range externalpoints.NamesRunSecrets(step.Exec, step.Env) {
		env = append(env, core.EnvVar{Name: externalpoints.RunSecretEnv(name), ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{
			LocalObjectReference: core.LocalObjectReference{Name: runSecretsName(uid)}, Key: name, Optional: &no}}})
	}
	return env
}

// runSecretsKept checks, before a Job whose steps name run secrets, that the Restore's Secret of them still exists:
// steps that read a value the restore steps set cannot start without it.
func (r *Runner) runSecretsKept(ctx context.Context, uid string, steps []externalStep) error {
	if !slices.ContainsFunc(steps, func(s externalStep) bool { return len(externalpoints.NamesRunSecrets(s.Exec, s.Env)) > 0 }) {
		return nil
	}
	_, err := r.Kube.CoreV1().Secrets(r.External.Namespace).Get(ctx, runSecretsName(uid), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return errors.New("the Secret " + runSecretsName(uid) + " of the run secrets is gone, so the steps that read them cannot start")
	}
	return err
}

// dropRunSecrets deletes a Restore's run secrets when it ends.
func (r *Runner) dropRunSecrets(ctx context.Context, uid string) error {
	return ignoreGone(r.Kube.CoreV1().Secrets(r.External.Namespace).Delete(ctx, runSecretsName(uid), metav1.DeleteOptions{}))
}

// collectRunSecrets deletes the run secrets of every Restore that is not running: one that ended without removing
// them, or that was deleted. The Restores that run are the ones a pass lists before it moves any, so a Secret minted
// later in the same pass is never among those deleted.
func (r *Runner) collectRunSecrets(ctx context.Context, running []string) error {
	if r.External == nil {
		return nil
	}
	selector := api.Key("component") + "=" + componentRunSecrets
	if len(running) > 0 {
		slices.Sort(running)
		selector += "," + api.Key("run") + " notin (" + strings.Join(running, ",") + ")"
	}
	return r.Kube.CoreV1().Secrets(r.External.Namespace).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: selector})
}
