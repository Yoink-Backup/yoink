package coordinator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	"filippo.io/age"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// prepareActions are a frozen procedure's prepare steps and the bindings they name.
type prepareActions struct {
	PrepareBindings map[string]struct {
		From      string `json:"from"`
		GrantRef  string `json:"grantRef"`
		ConfigRef string `json:"configRef"`
	} `json:"prepareBindings"`
	Actions struct {
		Prepare []struct {
			Bind    string `json:"bind"`
			Outputs map[string]struct {
				Type string `json:"type"`
			} `json:"outputs"`
		} `json:"prepare"`
	} `json:"actions"`
}

// PreparedSecret is the Secret of a Restore that holds a prepare step's secret outputs, by output name.
type PreparedSecret struct {
	Name string
	Keys []string
}

func preparedSecretName(uid string, index int) string {
	return shortName(uid, fmt.Sprintf("p%d-secrets", index))
}

func prepareIdentityName(uid string) string { return fmt.Sprintf("yk-%s-prepare-identity", uid) }

// prepareTarget runs the procedure's prepare steps in order, before the target starts: each as yoink-prepare, without
// the run volume, reading the store's live credential through its prepare binding, and each hands its secret outputs,
// encrypted to the run's own recipient, to the coordinator, which keeps them in a Secret of the Restore that its target
// mounts and that ends with the target. It returns the Secret of each output, by output name.
func (r *Runner) prepareTarget(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, catalog []byte, spec restoreSpec, status *restoreStatus) (map[string]PreparedSecret, bool, error) {
	var proc prepareActions
	if err := api.Decode(c.Procedure.Object, &proc, "spec"); err != nil {
		return nil, false, err
	}
	prepared := map[string]PreparedSecret{}
	if len(proc.Actions.Prepare) == 0 {
		return prepared, true, nil
	}
	uid := string(restore.GetUID())
	outputs := make([][]string, len(proc.Actions.Prepare))
	for i, action := range proc.Actions.Prepare {
		names := slices.Sorted(maps.Keys(action.Outputs))
		for _, name := range names {
			if _, taken := prepared[name]; taken {
				return nil, false, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("two prepare steps write the secret %s", name))
			}
			prepared[name] = PreparedSecret{Name: preparedSecretName(uid, i+1), Keys: names}
		}
		outputs[i] = names
	}
	groups, err := phaseGroups(c, "prepare", PrepareAccount)
	if err != nil {
		return nil, false, err
	}
	for _, g := range groups {
		done, err := r.prepareGroup(ctx, restore, c, catalog, proc, spec, g, outputs, status)
		if err != nil || !done {
			return nil, false, err
		}
	}
	return prepared, true, nil
}

// prepareGroup releases and observes one group of prepare steps in one Job and keeps each step's secret outputs
// (outputs, by step index from 0) once it succeeded.
func (r *Runner) prepareGroup(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, catalog []byte, proc prepareActions,
	spec restoreSpec, g stepGroupRange, outputs [][]string, status *restoreStatus) (bool, error) {
	if groupSettled(*status, "prepare", g) {
		return r.runRestoreGroup(ctx, restore, c, catalog, stepRelease{Steps: prepareSteps(g)}, status, nil)
	}
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	if err := r.ensureClaimAccount(ctx, ns, PrepareAccount); err != nil {
		return false, err
	}
	identity, err := r.prepareIdentity(ctx, restore)
	if err != nil {
		return false, err
	}
	name := shortName(uid, fmt.Sprintf("p%d", g.Start+1))
	release := stepRelease{Owner: restore, Name: name, Account: PrepareAccount}
	var inherit []string
	binds := make([]string, 0, g.End-g.Start)
	for _, a := range proc.Actions.Prepare[g.Start:g.End] {
		binds = append(binds, a.Bind)
	}
	if bind := cmp.Or(binds...); bind != "" {
		b, ok := proc.PrepareBindings[bind]
		if !ok || b.From != "subjectRef" || b.GrantRef == "" || b.ConfigRef == "" {
			return false, declaration(fmt.Errorf("prepare binding %q names no grant and format of the store", bind))
		}
		source, err := r.currentStore(ctx, restore, spec)
		if err != nil {
			return false, err
		}
		granted, err := r.grantBinding(ctx, ns, name, bind, bindingRef{From: b.From, GrantRef: b.GrantRef, ConfigRef: b.ConfigRef}, source, source.GetUID())
		if err != nil {
			return false, err
		}
		release.Granted = granted
		release.SubjectUID = string(source.GetUID())
		inherit = slices.Sorted(maps.Keys(granted.Binding.Env))
	}
	for i, st := range prepareSteps(g) {
		request := map[string]any{"phase": "prepare", "stepIndex": g.Start + i + 1, "runID": uid, "timeout": r.StepDeadline.String(),
			"recoveryPointID": spec.RecoveryPointRef.ID, "secretRecipient": identity.Recipient().String()}
		if binds[i] != "" && len(inherit) > 0 {
			request["inheritEnv"] = inherit
		}
		st.Request = request
		release.Steps = append(release.Steps, st)
	}
	return r.runRestoreGroup(ctx, restore, c, catalog, release, status, func(i int, step StepStatus) (string, error) {
		index := g.Start + i + 1
		if err := r.keepPrepared(ctx, restore, index, outputs[index-1], step.Secrets, identity); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d secrets for the target", len(outputs[index-1])), nil
	})
}

// prepareSteps are the labels and attempt directories of a group of prepare steps.
func prepareSteps(g stepGroupRange) []releaseStep {
	var steps []releaseStep
	for i := g.Start; i < g.End; i++ {
		label := fmt.Sprintf("prepare-%d", i+1)
		steps = append(steps, releaseStep{Label: label, Attempt: label})
	}
	return steps
}

// currentStore is the store the Restore restores into, as it is now: the binding source of its prepare steps.
func (r *Runner) currentStore(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec) (*unstructured.Unstructured, error) {
	source, err := r.Registrations.RestoreSubject(ctx, restore.GetNamespace(), spec.DataSetRef.Name)
	if err != nil {
		return nil, err
	}
	id := spec.identity(restore.GetNamespace())
	if source.Identity != id {
		return nil, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the DataSet protects %s, the Restore %s", source.Identity, id))
	}
	return r.Registrations.BindingSource(ctx, id.Namespace, id.APIVersion, id.Kind, id.Name, source.SubjectUID)
}

// keepPrepared decrypts a prepare step's secret outputs with the run's identity and keeps them in the Restore's
// immutable Secret of that step, which its target mounts and which goes with the target. The step declared exactly
// these outputs; one that is missing, extra or cannot be opened fails the step.
func (r *Runner) keepPrepared(ctx context.Context, restore *unstructured.Unstructured, index int, outputs []string, sealed map[string]string, identity *age.X25519Identity) error {
	if !slices.Equal(slices.Sorted(maps.Keys(sealed)), outputs) {
		return failure.Classed(failure.VerifyMismatch, fmt.Errorf("the step reported the secrets %v, not %v", slices.Sorted(maps.Keys(sealed)), outputs))
	}
	data := make(map[string][]byte, len(sealed))
	for name, s := range sealed {
		plain, err := procedure.OpenSecret(s, identity)
		if err != nil {
			return failure.Classed(failure.VerifyMismatch, fmt.Errorf("the secret %s does not open with the run's identity: %w", name, err))
		}
		data[name] = plain
	}
	if len(data) == 0 {
		return nil
	}
	uid := string(restore.GetUID())
	labels := map[string]string{api.Key("run"): uid, api.Key("target"): fmt.Sprintf("prepare-%d", index)}
	return r.ensureSecret(ctx, restore.GetNamespace(), preparedSecretName(uid, index), data, labels, []metav1.OwnerReference{owner(restore)})
}

// prepareIdentity is the run's age identity, made once per Restore and kept in the journal, where only the coordinator
// reads it; its recipient is what the prepare steps encrypt to. It goes with the Restore's target.
func (r *Runner) prepareIdentity(ctx context.Context, restore *unstructured.Unstructured) (*age.X25519Identity, error) {
	secrets := r.Kube.CoreV1().Secrets(r.Journal)
	name := prepareIdentityName(string(restore.GetUID()))
	existing, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		identity, genErr := age.GenerateX25519Identity()
		if genErr != nil {
			return nil, genErr
		}
		yes := true
		existing, err = secrets.Create(ctx, &core.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: r.Journal, Labels: map[string]string{api.Key("run"): string(restore.GetUID())}},
			Immutable:  &yes, Type: core.SecretTypeOpaque, Data: map[string][]byte{"identity": []byte(identity.String())},
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			existing, err = secrets.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return nil, err
	}
	if existing.Labels[api.Key("run")] != string(restore.GetUID()) {
		return nil, errors.New("the prepare identity belongs to another run")
	}
	return age.ParseX25519Identity(string(existing.Data["identity"]))
}
