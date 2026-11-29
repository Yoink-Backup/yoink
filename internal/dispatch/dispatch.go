// Package dispatch releases one frozen procedure step: it checks an approval that pins a suspended native Job and
// issues the Job its one-use ticket.
package dispatch

import (
	"context"
	"errors"
	"fmt"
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
	// GrantAudience is the audience of the token the step's grant gives it, the one projected token its tool container
	// may mount; empty when the grant gives none.
	GrantAudience string    `json:"grantAudience,omitempty"`
	Step          []byte    `json:"step"`
	Version       int       `json:"version"`
	Job           batch.Job `json:"job"`
	Journal       string    `json:"journal"`
	Ticket        string    `json:"ticket"`
	StepDigest    string    `json:"stepDigest"`
	ExpiresAt     time.Time `json:"expiresAt"`
}

func callsProcedure(c core.Container, args ...string) bool {
	command := append(slices.Clone(c.Command), c.Args...)
	return len(c.Command) > 0 && strings.HasPrefix(command[0], "/") && slices.Equal(command[1:], args)
}

// ofRestore reports whether a step belongs to a Restore (it prepares the target, restores a point or verifies the
// restored one, or restores a point into another store) rather than taking a point.
func ofRestore(step procedure.Step) bool {
	return step.Phase == "prepare" || step.Phase == "restore" || step.Phase == "verify" || step.Phase == "into"
}

// granted reports whether a step's phase reads a live credential through a grant: a capture its source, a prepare the
// store a Restore restores into, an into the existing store it writes into.
func granted(step procedure.Step) bool {
	return step.Phase == "capture" || step.Phase == "prepare" || step.Phase == "into"
}

// Validate checks that the approval pins an isolated, suspended native Job that runs exactly the frozen step.
func (a *Approval) Validate(step procedure.Step) error {
	if a.RestoreRequest != nil {
		if err := a.checkRequestSource(step); err != nil {
			return err
		}
	}
	if (step.Phase != "capture" && len(a.CaptureInputs) > 0) || (!granted(step) && a.GrantSecret != nil) {
		return errors.New("only capture approvals bind live inputs, and only capture, prepare and into approvals a granted Secret")
	}
	if ofRestore(step) != (a.Identity != nil) {
		return errors.New("a Restore's step's approval names its point's data set identity, and only one")
	}
	j := &a.Job
	if a.Version != 1 || a.Cluster == "" || a.SubjectUID == "" || step.Version != 2 || j.APIVersion != "batch/v1" || j.Kind != "Job" || j.UID == "" ||
		len(validation.IsDNS1123Label(j.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(j.Name)) != 0 ||
		len(validation.IsDNS1123Label(a.Journal)) != 0 || len(validation.IsDNS1123Subdomain(a.Ticket)) != 0 ||
		!digestPattern.MatchString(a.StepDigest) || a.ExpiresAt.IsZero() || j.DeletionTimestamp != nil ||
		j.Spec.Suspend == nil || !*j.Spec.Suspend || j.Annotations[api.Key("dispatch-approval")] != "" {
		return errors.New("expected an admitted suspended Job and a one-use step approval")
	}
	p := j.Spec.Template.Spec
	if p.RestartPolicy != core.RestartPolicyNever || p.AutomountServiceAccountToken == nil || *p.AutomountServiceAccountToken ||
		p.ServiceAccountName == "" || len(p.Containers) != 1 || len(p.InitContainers) == 0 ||
		j.Spec.ActiveDeadlineSeconds == nil || *j.Spec.ActiveDeadlineSeconds <= 0 {
		return errors.New("expected an isolated native step with a claim init container and a Job deadline")
	}
	// Only the foreground claim init container needs the projected identity.
	others := p
	others.Containers = append(slices.Clone(p.Containers), p.InitContainers[1:]...)
	if a.GrantAudience != "" && !granted(step) {
		return errors.New("only capture and prepare steps are granted a token")
	}
	if ExposesClaimCredentials(others, a.GrantAudience) || grantedTokenInInit(p, a.GrantAudience) {
		return errors.New("only the claim init container may mount a service account token, and the tool container its granted one")
	}
	if err := a.checkCopyMounts(p); err != nil {
		return err
	}
	if !callsProcedure(p.InitContainers[0], "procedure-claim", "--journal", a.Journal, "--ticket", a.Ticket, "--digest", a.StepDigest) ||
		p.InitContainers[0].RestartPolicy != nil || !callsProcedure(p.Containers[0], "procedure-step", "--digest", a.StepDigest) {
		return errors.New("claim and worker must run the approved step")
	}
	if !strings.HasSuffix(p.Containers[0].Image, "@"+step.RuntimeDigest) {
		return errors.New("native Job image differs from the frozen runtime")
	}
	// the runtime's tools, each copied out of the image the frozen step pins, and no other
	var tools []core.Container
	for _, c := range p.InitContainers {
		if strings.HasPrefix(c.Name, "tool-") {
			tools = append(tools, c)
		}
	}
	if len(tools) != len(step.Tools) {
		return errors.New("the Job's tools differ from the frozen runtime's")
	}
	for i, t := range step.Tools {
		if tools[i].Name != "tool-"+t.Name || !strings.HasSuffix(tools[i].Image, "@"+t.Digest) {
			return fmt.Errorf("the Job's tool %s differs from the frozen runtime's", t.Name)
		}
	}
	if step.Resources != nil {
		declared, err := step.Resources.Requirements()
		if err != nil {
			return err
		}
		if !equality.Semantic.DeepEqual(p.Containers[0].Resources, declared) {
			return errors.New("the step container's resources differ from the frozen procedure's")
		}
	}
	for _, c := range append(slices.Clone(p.InitContainers), p.Containers...) {
		_, digest, ok := strings.Cut(c.Image, "@")
		if !ok || !digestPattern.MatchString(digest) {
			return errors.New("dispatch requires digest-pinned container images")
		}
	}
	return nil
}

func (a *Approval) Release(ctx context.Context, client kubernetes.Interface, pin string, step procedure.Step, resolve func(context.Context, string, string) (enrollment.RestoreSource, error), now func() time.Time) error {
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
	if !suspended || marker != "" || job.Status.StartTime != nil || job.Status.Active != 0 || job.Status.Failed != 0 || job.Status.Succeeded != 0 {
		return errors.New("refusing to authorize an already released or previously started Job")
	}
	if !now().Before(a.ExpiresAt) {
		return errors.New("step approval expired")
	}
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
	if err := a.checkGrantSecret(ctx, client, step); err != nil {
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

// ExposesClaimCredentials reports whether a container other than the foreground claim mounts the projected token.
// A projection authenticates the Pod's per-attempt service account. A tool must never inherit that identity, even when
// it mounts a volume under another path. The one exception is the token a step's grant gives it (audience, never the
// API server's): a volume of that token alone, which only the Pod's containers mount, and read-only.
func ExposesClaimCredentials(spec core.PodSpec, audience string) bool {
	tokenVolumes, grantedVolumes := map[string]bool{}, map[string]bool{}
	for _, v := range spec.Volumes {
		if v.Projected == nil || !slices.ContainsFunc(v.Projected.Sources, func(s core.VolumeProjection) bool { return s.ServiceAccountToken != nil }) {
			continue
		}
		if s := v.Projected.Sources; audience != "" && len(s) == 1 && s[0].ServiceAccountToken.Audience == audience {
			grantedVolumes[v.Name] = true
			continue
		}
		tokenVolumes[v.Name] = true
	}
	hasToken := func(m core.VolumeMount) bool { return tokenVolumes[m.Name] || grantedVolumes[m.Name] }
	for _, c := range spec.Containers {
		if slices.ContainsFunc(c.VolumeMounts, func(m core.VolumeMount) bool { return tokenVolumes[m.Name] || grantedVolumes[m.Name] && !m.ReadOnly }) {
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
		// the granted token is the tool's alone, never an init container's
		if slices.ContainsFunc(c.VolumeMounts, func(m core.VolumeMount) bool { return grantedVolumes[m.Name] }) {
			return true
		}
	}
	return false
}

var digestPattern = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
