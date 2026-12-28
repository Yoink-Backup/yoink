// Package dispatch releases a group of frozen procedure steps: it checks an approval that pins a suspended native Job,
// whose init containers run the steps in order, and issues the Job its one-use ticket.
package dispatch

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	coord "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	equality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

// The protected coordinator freezes the API-admitted Job after authorizing the
// source, runtime, plan mounts and target. The caller pins the entire approval
// independently. A Job name or an annotation on a live Job cannot grant a ticket.
// ApprovalLifetime is how long a step's approval lasts: from the approval, or, for a Job its approval released whose
// Pod could not start in time (no node had room), from the Pod's start, so that a scheduling delay never fails the
// claim. The Job's own deadline still bounds how long a released step can wait.
const ApprovalLifetime = 10 * time.Minute

type Approval struct {
	GrantSecret *PinnedObject `json:"grantSecret,omitempty"`
	// GrantConfigMap and GrantVolume are the step Job's copy of its granted ConfigMap files and of its granted claim.
	GrantConfigMap *PinnedObject      `json:"grantConfigMap,omitempty"`
	GrantVolume    *PinnedObject      `json:"grantVolume,omitempty"`
	Cluster        string             `json:"cluster"`
	SubjectUID     string             `json:"subjectUID"`
	RestoreRequest *api.StoredRestore `json:"restoreRequest,omitempty"`
	// Identity is the data set identity of the point a restore or verify step restores: its release needs the current
	// DataSet to be of it, whichever registration took the point. A capture has none and needs its own registration.
	Identity      *enrollment.Identity           `json:"identity,omitempty"`
	CaptureInputs map[string]enrollment.InputPin `json:"captureInputs,omitempty"`
	// GrantAudience is the audience of the token the steps' grant gives them, the one projected token their step
	// containers may mount; empty when the grant gives none.
	GrantAudience string `json:"grantAudience,omitempty"`
	// Steps are the frozen steps the Job runs, in order, each in its own init container.
	Steps   []ApprovedStep `json:"steps"`
	Version int            `json:"version"`
	Job     batch.Job      `json:"job"`
	Journal string         `json:"journal"`
	Ticket  string         `json:"ticket"`
	// StepDigest is the steps' GroupDigest, which the ticket and the claim name.
	StepDigest string    `json:"stepDigest"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// ApprovedStep is one frozen step of a Job: the init container that runs it, its document and the document's digest.
type ApprovedStep struct {
	Container  string `json:"container"`
	Step       []byte `json:"step"`
	StepDigest string `json:"stepDigest"`
}

// MaxSteps is the most steps one Job runs.
const MaxSteps = 32

// GroupDigest is the digest of a group of frozen steps, by their digests in order: what a Job's ticket authorizes.
func GroupDigest(digests ...string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("yoink-step-group\n"+strings.Join(digests, "\n"))))
}

// Inspect validates the approval's frozen steps and returns them in order.
func (a *Approval) Inspect() ([]procedure.Step, error) {
	if len(a.Steps) == 0 || len(a.Steps) > MaxSteps {
		return nil, fmt.Errorf("an approval names between 1 and %d steps", MaxSteps)
	}
	steps := make([]procedure.Step, 0, len(a.Steps))
	digests := make([]string, 0, len(a.Steps))
	seen := map[string]bool{}
	for _, s := range a.Steps {
		if len(validation.IsDNS1123Label(s.Container)) != 0 || seen[s.Container] || PlatformContainer(s.Container) {
			return nil, fmt.Errorf("invalid step container %q", s.Container)
		}
		seen[s.Container] = true
		step, err := procedure.Inspect(s.Step, s.StepDigest)
		if err != nil {
			return nil, err
		}
		steps = append(steps, step)
		digests = append(digests, s.StepDigest)
	}
	if a.StepDigest != GroupDigest(digests...) {
		return nil, errors.New("the approval's digest is not its steps'")
	}
	return steps, nil
}

// The platform's containers of a step Job, beside one per step: the claim, the program's install and the container
// that ends the Pod.
const (
	ClaimContainer   = "claim"
	InstallContainer = "install"
	DoneContainer    = "done"
)

// SeedContainer names the container that seeds writable directory k of a step's container from the step's image.
func SeedContainer(step string, k int) string { return fmt.Sprintf("%s-seed-%d", step, k) }

// PlatformContainer reports whether a step Job's container is the platform's own (the claim, the install, the end), not
// a step's.
func PlatformContainer(name string) bool {
	return name == ClaimContainer || name == InstallContainer || name == DoneContainer
}

func callsProcedure(c core.Container, args ...string) bool {
	command := append(slices.Clone(c.Command), c.Args...)
	return len(c.Command) > 0 && strings.HasPrefix(command[0], "/") && slices.Equal(command[1:], args)
}

// runsStep reports whether a container runs a frozen step: the program's procedure-step, the only container of a step
// Job that may receive the steps' credentials.
func runsStep(c core.Container) bool {
	command := append(slices.Clone(c.Command), c.Args...)
	return len(c.Command) > 0 && strings.HasPrefix(command[0], "/") && len(command) > 1 && command[1] == "procedure-step"
}

// ofRestore reports whether a step belongs to a Restore (it prepares the target, restores a point or verifies the
// restored one, or restores a point into another store) rather than taking a point.
func ofRestore(step procedure.Step) bool {
	return step.Phase == "prepare" || step.Phase == "restore" || step.Phase == "verify" || step.Phase == "into" || step.Phase == "recover"
}

// granted reports whether a step's phase reads a live credential through a grant: a capture its source, a prepare the
// store a Restore restores into, an into the existing store it writes into.
func granted(step procedure.Step) bool {
	return step.Phase == "capture" || step.Phase == "prepare" || step.Phase == "into" || step.Phase == "recover"
}

// sameContext reports whether every step shares the first one's phase, data set, point and run, and every step that
// binds the same binding and grant: what one Pod and one ticket may run together. A step that binds nothing receives
// no credential, so it runs beside any binding.
func sameContext(steps []procedure.Step) bool {
	first, binding := steps[0], bindingStep(steps)
	for _, s := range steps {
		if s.Phase != first.Phase || s.DataSetNamespace != first.DataSetNamespace || s.DataSetName != first.DataSetName || s.DataSetUID != first.DataSetUID ||
			s.DataSetGeneration != first.DataSetGeneration || s.RecoveryPointID != first.RecoveryPointID || s.RunID != first.RunID {
			return false
		}
		if s.Binding == "" && !reflect.DeepEqual(s.Grant, procedure.Grant{}) ||
			s.Binding != "" && (s.Binding != binding.Binding || !reflect.DeepEqual(s.Grant, binding.Grant)) {
			return false
		}
	}
	return true
}

// bindingStep is the first of the steps that binds, whose binding and grant are every binding step's (sameContext);
// the first step when none binds.
func bindingStep(steps []procedure.Step) procedure.Step {
	for _, s := range steps {
		if s.Binding != "" {
			return s
		}
	}
	return steps[0]
}

// Validate checks that the approval pins an isolated, suspended native Job that runs exactly the frozen steps, each in
// its own init container in order, and ends with the platform's done container.
func (a *Approval) Validate(steps []procedure.Step) error {
	if len(steps) == 0 || len(steps) != len(a.Steps) || !sameContext(steps) {
		return errors.New("an approval's steps share one phase, data set, run and grant")
	}
	step := steps[0]
	if a.RestoreRequest != nil {
		for _, s := range steps {
			if err := a.checkRequestSource(s); err != nil {
				return err
			}
		}
	}
	if (step.Phase != "capture" && len(a.CaptureInputs) > 0) || (!granted(step) && a.GrantSecret != nil) {
		return errors.New("only capture approvals bind live inputs, and only capture, prepare and into approvals a granted Secret")
	}
	if ofRestore(step) != (a.Identity != nil) {
		return errors.New("a Restore's step's approval names its point's data set identity, and only one")
	}
	j := &a.Job
	if a.Version != 1 || a.Cluster == "" || a.SubjectUID == "" || slices.ContainsFunc(steps, func(s procedure.Step) bool { return s.Version != 2 }) ||
		j.APIVersion != "batch/v1" || j.Kind != "Job" || j.UID == "" ||
		len(validation.IsDNS1123Label(j.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(j.Name)) != 0 ||
		len(validation.IsDNS1123Label(a.Journal)) != 0 || len(validation.IsDNS1123Subdomain(a.Ticket)) != 0 ||
		!digestPattern.MatchString(a.StepDigest) || a.ExpiresAt.IsZero() || j.DeletionTimestamp != nil ||
		j.Spec.Suspend == nil || !*j.Spec.Suspend || j.Annotations[api.Key("dispatch-approval")] != "" {
		return errors.New("expected an admitted suspended Job and a one-use step approval")
	}
	digests := make([]string, 0, len(a.Steps))
	for _, s := range a.Steps {
		digests = append(digests, s.StepDigest)
	}
	if a.StepDigest != GroupDigest(digests...) {
		return errors.New("the approval's digest is not its steps'")
	}
	p := j.Spec.Template.Spec
	if p.RestartPolicy != core.RestartPolicyNever || p.AutomountServiceAccountToken == nil || *p.AutomountServiceAccountToken ||
		p.ServiceAccountName == "" || len(p.Containers) != 1 || len(p.InitContainers) == 0 ||
		j.Spec.ActiveDeadlineSeconds == nil || *j.Spec.ActiveDeadlineSeconds <= 0 {
		return errors.New("expected an isolated native step with a claim init container and a Job deadline")
	}
	if a.GrantAudience != "" && !granted(step) {
		return errors.New("only capture and prepare steps are granted a token")
	}
	if ExposesClaimCredentials(p, a.GrantAudience) || tokenBeyondClaim(p, a.GrantAudience) {
		return errors.New("only the claim init container may mount a service account token, and the step containers their granted one")
	}
	if err := a.checkCopyMounts(p); err != nil {
		return err
	}
	if err := credentialsApart(p); err != nil {
		return err
	}
	if !callsProcedure(p.InitContainers[0], "procedure-claim", "--journal", a.Journal, "--ticket", a.Ticket, "--digest", a.StepDigest) ||
		p.InitContainers[0].RestartPolicy != nil {
		return errors.New("the claim must claim the approved steps")
	}
	if done := p.Containers[0]; done.Name != DoneContainer || !callsProcedure(done, "procedure-done") || len(done.VolumeMounts) != 0 || len(done.Env) != 0 || len(done.EnvFrom) != 0 {
		return errors.New("the Pod ends with the platform's done container alone")
	}
	if err := a.checkSteps(p.InitContainers[1:], steps); err != nil {
		return err
	}
	for _, c := range append(slices.Clone(p.InitContainers), p.Containers...) {
		_, digest, ok := strings.Cut(c.Image, "@")
		if !ok || !digestPattern.MatchString(digest) {
			return errors.New("dispatch requires digest-pinned container images")
		}
	}
	return nil
}

// checkSteps holds the init containers after the claim to the program's install, then each frozen step's own
// container, in order, and nothing else.
func (a *Approval) checkSteps(inits []core.Container, steps []procedure.Step) error {
	if len(inits) == 0 || inits[0].Name != InstallContainer || runsStep(inits[0]) || inits[0].RestartPolicy != nil {
		return errors.New("the program's install follows the claim")
	}
	rest := inits[1:]
	credentials := credentialVolumes(a.Job.Spec.Template.Spec)
	for i, step := range steps {
		approved := a.Steps[i]
		if len(rest) == 0 {
			return fmt.Errorf("the Job runs no step %s", approved.Container)
		}
		var seeds []core.Container
		for k, p := range step.WritablePaths {
			if !slices.Contains(step.SeedFromImage, p) {
				continue
			}
			if len(rest) == 0 {
				return fmt.Errorf("the Job seeds no directory %s of %s", p, approved.Container)
			}
			seed := rest[0]
			rest = rest[1:]
			if seed.Name != SeedContainer(approved.Container, k) || seed.RestartPolicy != nil || !callsProcedure(seed, "seed-path", p, api.SeedDir) ||
				!strings.HasSuffix(seed.Image, "@"+step.RuntimeDigest) || len(seed.Env) != 0 || len(seed.EnvFrom) != 0 || len(seed.VolumeMounts) != 2 {
				return fmt.Errorf("the seed of %s's directory %s must copy it out of the step's image alone", approved.Container, p)
			}
			if !runsAs(seed, step.User) {
				return fmt.Errorf("the seed of %s's directory %s must run as the step's runtime's user", approved.Container, p)
			}
			if !addsExactly(seed, step.Capabilities) {
				return fmt.Errorf("the seed of %s's directory %s must add its runtime's capabilities alone", approved.Container, p)
			}
			seeds = append(seeds, seed)
		}
		if len(rest) == 0 {
			return fmt.Errorf("the Job runs no step %s", approved.Container)
		}
		c := rest[0]
		rest = rest[1:]
		if err := seededInto(seeds, c, step); err != nil {
			return err
		}
		if c.Name != approved.Container || c.RestartPolicy != nil || !callsProcedure(c, "procedure-step", "--digest", approved.StepDigest) {
			return fmt.Errorf("the step container %s must run its approved step", approved.Container)
		}
		if step.Binding == "" && receivesCredentials(c, credentials) {
			return fmt.Errorf("the step container %s binds nothing, so it receives no credential", approved.Container)
		}
		if !strings.HasSuffix(c.Image, "@"+step.RuntimeDigest) {
			return fmt.Errorf("the image of %s differs from the frozen runtime", approved.Container)
		}
		if !runsAs(c, step.User) {
			return fmt.Errorf("the step container %s must run as its runtime's user", approved.Container)
		}
		if !addsExactly(c, step.Capabilities) {
			return fmt.Errorf("the step container %s must add its runtime's capabilities alone", approved.Container)
		}
		if step.Resources != nil {
			declared, err := step.Resources.Requirements()
			if err != nil {
				return err
			}
			if !equality.Semantic.DeepEqual(c.Resources, declared) {
				return fmt.Errorf("the resources of %s differ from the frozen procedure's", approved.Container)
			}
		}
	}
	if len(rest) != 0 {
		return errors.New("the Job runs an init container that no approved step declares")
	}
	return nil
}

// credentialVolumes are the Pod's volumes that carry credentials: Secrets, projections of a Secret, a token or a
// granted ConfigMap, and claims mounted read-only (a granted volume's copy).
func credentialVolumes(p core.PodSpec) map[string]bool {
	out := map[string]bool{}
	for _, v := range p.Volumes {
		switch {
		case v.Secret != nil:
			out[v.Name] = true
		case v.Projected != nil:
			out[v.Name] = slices.ContainsFunc(v.Projected.Sources, func(s core.VolumeProjection) bool {
				return s.Secret != nil || s.ServiceAccountToken != nil || s.ConfigMap != nil && s.ConfigMap.Name != "kube-root-ca.crt"
			})
		case v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ReadOnly:
			out[v.Name] = true
		}
	}
	return out
}

// credentialsApart refuses a credential mounted at or below, or above, a directory that more than one container of
// the Pod mounts (the run volume's /work and /point, /tmp, the program): a step without the binding could read it
// there. A binding goes into its step's container as variables or a mount of its own.
func credentialsApart(p core.PodSpec) error {
	credentials := credentialVolumes(p)
	users := map[string]int{}
	containers := append(slices.Clone(p.InitContainers), p.Containers...)
	for _, c := range containers {
		seen := map[string]bool{}
		for _, m := range c.VolumeMounts {
			if !seen[m.Name] {
				seen[m.Name], users[m.Name] = true, users[m.Name]+1
			}
		}
	}
	var shared []string
	for _, c := range containers {
		for _, m := range c.VolumeMounts {
			if users[m.Name] > 1 && !credentials[m.Name] {
				shared = append(shared, path.Clean(m.MountPath))
			}
		}
	}
	for _, c := range containers {
		for _, m := range c.VolumeMounts {
			if !credentials[m.Name] {
				continue
			}
			at := path.Clean(m.MountPath)
			for _, s := range shared {
				if at == s || strings.HasPrefix(at, s+"/") || strings.HasPrefix(s, at+"/") {
					return fmt.Errorf("the container %s mounts the credential %s at %s, beside the shared directory %s", c.Name, m.Name, at, s)
				}
			}
		}
	}
	return nil
}

// receivesCredentials reports whether a container mounts a credential volume or takes a variable from a Secret.
func receivesCredentials(c core.Container, credentials map[string]bool) bool {
	return slices.ContainsFunc(c.VolumeMounts, func(m core.VolumeMount) bool { return credentials[m.Name] }) ||
		slices.ContainsFunc(c.Env, func(e core.EnvVar) bool { return e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil }) ||
		slices.ContainsFunc(c.EnvFrom, func(e core.EnvFromSource) bool { return e.SecretRef != nil })
}

// seededInto holds each seed container to the program, read-only, and the one writable directory the step's container
// mounts at the seeded path.
func seededInto(seeds []core.Container, step core.Container, frozen procedure.Step) error {
	mountedAt := map[string]string{}
	for _, m := range step.VolumeMounts {
		mountedAt[m.Name] = m.MountPath
	}
	for _, seed := range seeds {
		target := seed.Args[len(seed.Args)-2]
		for _, m := range seed.VolumeMounts {
			switch {
			case m.MountPath == api.SeedDir && !m.ReadOnly && m.SubPath == "" && mountedAt[m.Name] == target && slices.Contains(frozen.WritablePaths, target):
			case m.Name == "tools" && m.ReadOnly:
			default:
				return fmt.Errorf("the seed container %s mounts %s at %s", seed.Name, m.Name, m.MountPath)
			}
		}
	}
	return nil
}

// Unreleased says whether job is still as a step's Job is built: suspended, with no release recorded and no sign that
// it ever started. Such a Job has run nothing.
func Unreleased(job *batch.Job) bool {
	return job.Spec.Suspend != nil && *job.Spec.Suspend && job.Annotations[api.Key("dispatch-approval")] == "" &&
		job.Status.StartTime == nil && job.Status.Active == 0 && job.Status.Failed == 0 && job.Status.Succeeded == 0
}

// Release issues the ticket of the approved steps and releases their Job.
func (a *Approval) Release(ctx context.Context, client kubernetes.Interface, pin string, steps []procedure.Step, resolve func(context.Context, string, string) (enrollment.RestoreSource, error), now func() time.Time) error {
	jobs := client.BatchV1().Jobs(a.Job.Namespace)
	job, err := jobs.Get(ctx, a.Job.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	spec := job.Spec.DeepCopy()
	spec.Suspend = a.Job.Spec.Suspend
	if job.UID != a.Job.UID || job.ResourceVersion == "" || job.DeletionTimestamp != nil || !equality.Semantic.DeepEqual(*spec, a.Job.Spec) {
		return errors.New("current Job no longer matches the authorized Job")
	}
	marker := job.Annotations[api.Key("dispatch-approval")]
	suspended := job.Spec.Suspend != nil && *job.Spec.Suspend
	grant := map[string]string{
		api.Key("dispatch-approval"): pin, api.Key("step-digest"): a.StepDigest, api.Key("job-uid"): string(job.UID),
		api.Key("account"):    "system:serviceaccount:" + job.Namespace + ":" + job.Spec.Template.Spec.ServiceAccountName,
		api.Key("expires-at"): a.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	if a.GrantAudience != "" {
		// the claim checks its Pod against it: the one token beside its own the Pod may project
		grant[api.Key("token-audience")] = a.GrantAudience
	}
	leases := client.CoordinationV1().Leases(a.Journal)
	lease, err := leases.Get(ctx, a.Ticket, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	missingTicket := apierrors.IsNotFound(err)
	if !missingTicket {
		if lease.DeletionTimestamp != nil {
			return errors.New("step ticket is being deleted")
		}
		for k, v := range grant {
			if lease.Annotations[k] != v {
				return errors.New("step ticket belongs to another approval")
			}
		}
		if !suspended && marker == pin {
			return nil // The prior release succeeded, including after an uncertain API response.
		}
		if lease.Spec.HolderIdentity != nil || lease.Spec.AcquireTime != nil {
			return errors.New("step ticket already consumed")
		}
	}
	if !Unreleased(job) {
		return errors.New("refusing to authorize an already released or previously started Job")
	}
	if !now().Before(a.ExpiresAt) {
		return errors.New("step approval expired")
	}
	if len(steps) == 0 {
		return errors.New("an approval releases at least one step")
	}
	step := steps[0]
	source, checkErr := resolve(ctx, step.DataSetNamespace, step.DataSetName)
	if checkErr != nil {
		return fmt.Errorf("check current DataSet registration: %w", checkErr)
	}
	if ofRestore(step) {
		// a point of an earlier registration restores into the recreated store of its identity
		if source.Cluster != a.Cluster || a.Identity == nil || source.Identity != *a.Identity {
			return errors.New("the current DataSet protects another store than the point's")
		}
	} else if source.Cluster != a.Cluster || string(source.DataSetUID) != step.DataSetUID || source.DataSetGeneration != step.DataSetGeneration || string(source.SubjectUID) != a.SubjectUID {
		return errors.New("current DataSet or subject differs from the step approval")
	}
	if err := a.checkGrantSecret(ctx, client, bindingStep(steps)); err != nil {
		return err
	}
	if err := a.checkGrantCopies(ctx, client); err != nil {
		return err
	}
	if missingTicket {
		ticket := &coord.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: a.Journal, Name: a.Ticket, Annotations: grant}}
		if run := job.Labels[api.Key("run")]; run != "" {
			// the coordinator collects a run's tickets with its other journal records
			ticket.Labels = map[string]string{api.Key("run"): run}
		}
		_, err = leases.Create(ctx, ticket, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("issue step ticket: %w", err)
		}
	}
	if !now().Before(a.ExpiresAt) {
		return errors.New("step approval expired before Job release")
	}
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Annotations[api.Key("dispatch-approval")] = pin
	release := false
	job.Spec.Suspend = &release
	// The Job's resourceVersion prevents releasing a replacement or a changed
	// template. A retry reconciles only the original ticket and never resets it.
	_, err = jobs.Update(ctx, job, metav1.UpdateOptions{})
	return err
}

// ExposesClaimCredentials reports whether a container other than a plain init container (the claim) mounts the
// projected token. A projection authenticates the Pod's per-attempt service account. A step must never inherit that
// identity, even when it mounts a volume under another path. The one exception is the token a step's grant gives it
// (audience, never the API server's): a volume of that token alone, which only the step containers mount, read-only.
func ExposesClaimCredentials(spec core.PodSpec, audience string) bool {
	tokenVolumes, grantedVolumes := tokenVolumes(spec, audience)
	hasToken := func(m core.VolumeMount) bool { return tokenVolumes[m.Name] || grantedVolumes[m.Name] }
	for _, c := range spec.Containers {
		if slices.ContainsFunc(c.VolumeMounts, hasToken) {
			return true
		}
	}
	for _, c := range spec.EphemeralContainers {
		if slices.ContainsFunc(c.VolumeMounts, hasToken) {
			return true
		}
	}
	for _, c := range spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == core.ContainerRestartPolicyAlways && slices.ContainsFunc(c.VolumeMounts, hasToken) {
			return true
		}
		step := runsStep(c)
		// the granted token is the step containers' alone, read-only, and the account's never theirs
		if slices.ContainsFunc(c.VolumeMounts, func(m core.VolumeMount) bool {
			return grantedVolumes[m.Name] && (!step || !m.ReadOnly) || tokenVolumes[m.Name] && step
		}) {
			return true
		}
	}
	return false
}

// tokenVolumes are the Pod's volumes that project a service account token: those of the account's own, and those of the
// token a grant gives for audience alone.
func tokenVolumes(spec core.PodSpec, audience string) (account, grantedToken map[string]bool) {
	account, grantedToken = map[string]bool{}, map[string]bool{}
	for _, v := range spec.Volumes {
		if v.Projected == nil || !slices.ContainsFunc(v.Projected.Sources, func(s core.VolumeProjection) bool { return s.ServiceAccountToken != nil }) {
			continue
		}
		if s := v.Projected.Sources; audience != "" && len(s) == 1 && s[0].ServiceAccountToken.Audience == audience {
			grantedToken[v.Name] = true
			continue
		}
		account[v.Name] = true
	}
	return account, grantedToken
}

// tokenBeyondClaim reports whether an init container after the claim mounts the account's token, any projected token
// but the one a grant gives for audience: only the claim authenticates as the Pod.
func tokenBeyondClaim(spec core.PodSpec, audience string) bool {
	account, _ := tokenVolumes(spec, audience)
	for i, c := range spec.InitContainers {
		if i > 0 && slices.ContainsFunc(c.VolumeMounts, func(m core.VolumeMount) bool { return account[m.Name] }) {
			return true
		}
	}
	return false
}

var digestPattern = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

// runsAs reports whether c runs as user, the user a step's runtime names, or as the Pod's step user for none (0).
func runsAs(c core.Container, user int64) bool {
	var set *int64
	if c.SecurityContext != nil {
		set = c.SecurityContext.RunAsUser
	}
	if user == 0 {
		return set == nil
	}
	return set != nil && *set == user
}

// addsExactly reports whether c adds exactly the capabilities a step's runtime names, none for none.
func addsExactly(c core.Container, capabilities []string) bool {
	var added []string
	if c.SecurityContext != nil && c.SecurityContext.Capabilities != nil {
		for _, a := range c.SecurityContext.Capabilities.Add {
			added = append(added, string(a))
		}
	}
	return slices.Equal(slices.Sorted(slices.Values(added)), slices.Sorted(slices.Values(capabilities)))
}
