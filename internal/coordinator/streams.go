package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A run's artifacts never lie on its run volume (internal/stream): a capture step's standard output streams to the
// capture's stream server, a Job of the seal's account beside the capture steps, and a restore, verify or into step
// reads an artifact from the fetch's stream server, which reads it from the repository. A step and its run's server
// meet in a directory of the run volume through named pipes, so every Pod of the run that mounts the run volume runs on
// the node of the server's Pod (StepJob.Beside). The server runs until the coordinator removes it with the run's
// Pods; a server that fails fails its run.

// The step label of a run's stream servers: a capture's own Job, and the fetch of a Restore, which serves once it
// fetched.
const (
	streamStep = "stream"
	fetchStep  = "fetch"
)

// streamJobName is the name of a capture's stream server's Job.
func streamJobName(backup metav1.Object) string {
	return fmt.Sprintf("yk-%.12s-stream", backup.GetUID())
}

// streams tells whether a procedure's capture steps stream an artifact: any writes one on its standard output.
func (p procedureSpec) streams() (bool, error) {
	for i, raw := range p.Actions.Capture {
		var a struct {
			Stdout *struct {
				Artifact string `json:"artifact"`
			} `json:"stdout"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return false, declaration(fmt.Errorf("capture action %d: %w", i+1, err))
		}
		if a.Stdout != nil && a.Stdout.Artifact != "" {
			return true, nil
		}
	}
	return false, nil
}

// restoreSteps is how many steps a Restore of the catalog's point may run: every action of its procedure but the
// capture's.
func restoreSteps(c enrollment.CaptureCatalog) int {
	var spec struct {
		Actions api.Actions[json.RawMessage] `json:"actions"`
	}
	if c.Procedure == nil || api.Decode(c.Procedure.Object, &spec, "spec") != nil {
		return 0
	}
	n := 0
	for phase, actions := range spec.Actions {
		if phase != "capture" {
			n += len(actions)
		}
	}
	return n
}

// ensureSealAccount gives a namespace the seal's identity, the account of its seal and capture stream Jobs.
func (r *Runner) ensureSealAccount(ctx context.Context, ns string) error {
	no := false
	_, _, err := getOrCreate(ctx, r.Kube.CoreV1().ServiceAccounts(ns), &core.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: SealAccount, Namespace: ns, Labels: map[string]string{api.Key("component"): "seal"}}, AutomountServiceAccountToken: &no,
	})
	return err
}

// captureServer starts the capture's stream server before its first step and answers why it failed, if it did: a
// server that ended before the capture did fails it, since the steps after it could not stream. An error that is not
// transient fails the run.
func (r *Runner) captureServer(ctx context.Context, backup *unstructured.Unstructured, c enrollment.CaptureCatalog, proc procedureSpec, avoid []string) error {
	ns := backup.GetNamespace()
	if err := r.ensureSealAccount(ctx, ns); err != nil {
		return err
	}
	_, _, compression, err := r.tierOf(ctx, c)
	if err != nil {
		if transient(err) {
			return err
		}
		return declaration(err)
	}
	rawCompression, err := json.Marshal(compression)
	if err != nil {
		return err
	}
	nodes, err := r.captureNodes(ctx, backup, c, proc)
	if err != nil {
		if transient(err) || isUnplaceable(err) {
			return err
		}
		// the steps' binding does not resolve: their preparation fails them with the reason
		return nil
	}
	want, err := StreamJob{
		Namespace: ns, Name: streamJobName(backup), Owner: owner(backup), PlatformImage: r.platformImageOf(backup), Broker: r.Broker,
		DataSet: c.DataSet.GetName(), Backup: backup.GetName(), Compression: rawCompression, RunVolumeClaim: runVolumeName(backup),
		// the server runs while every capture step may
		Deadline:      r.StepDeadline * time.Duration(1+len(proc.Actions.Capture)),
		Labels:        map[string]string{api.Key("run"): string(backup.GetUID()), api.Key("step"): streamStep, "app.kubernetes.io/name": SealAccount},
		RequiredNodes: nodes, AvoidNodes: avoid, Resources: r.transferResources(),
	}.Build()
	if err != nil {
		return err
	}
	job, err := r.createOrGetJob(ctx, want, backup.GetUID())
	if err != nil {
		return err
	}
	return r.serverFailure(ctx, job, streamStep)
}

// placeCaptureServer moves the capture's stream server off its node when a step found no room beside it there
// (server_placement.go): it records the node in the run's status before it removes the server, and reports whether it
// did. A failure of the class Unschedulable says that the run cannot be placed.
func (r *Runner) placeCaptureServer(ctx context.Context, backup *unstructured.Unstructured, status *RunStatus) (bool, error) {
	node, err := r.serverPlacement(ctx, backup, streamJobName(backup), streamStep, status.AvoidedNodes)
	if err != nil || node == "" {
		return false, err
	}
	status.AvoidedNodes = append(status.AvoidedNodes, node)
	status.Message = movedMessage(streamStep, node, len(status.AvoidedNodes))
	if err := r.writeStatus(ctx, backup, *status); err != nil {
		return true, err
	}
	return true, r.moveServer(ctx, backup.GetNamespace(), streamJobName(backup))
}

// serverFailure is why a run's stream server's Job ended, classed, and nil while it serves: its container's report,
// else the Job's condition.
func (r *Runner) serverFailure(ctx context.Context, job *batch.Job, container string) error {
	if finished, _ := jobDone(job); !finished {
		return nil
	}
	pods, attempts, err := r.jobAttempts(ctx, job, nil)
	if err != nil {
		return err
	}
	report, reportErr := reportOf(pods, container)
	message := failureOf(report, reportErr, "it ended before its run")
	return failure.Classed(stepClass(job, attempts, report.Class, failure.PlatformError), fmt.Errorf("the %s server: %s", container, message))
}

// streamServerOf is the labels of the Pod of the run's stream server whose node the run's step Pods run on, nil when the
// run has none: a capture's stream Job, or a Restore's fetch.
func (r *Runner) streamServerOf(ctx context.Context, run *unstructured.Unstructured) (map[string]string, error) {
	name, step := shortName(string(run.GetUID()), fetchStep), fetchStep
	if run.GetKind() == "Backup" {
		name, step = streamJobName(run), streamStep
	}
	_, err := r.Kube.BatchV1().Jobs(run.GetNamespace()).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return map[string]string{api.Key("run"): string(run.GetUID()), api.Key("step"): step}, nil
}

// removeStreamServers removes the run's stream servers, whose runs never end on their own: a capture's stream Job and a
// Restore's fetch.
func (r *Runner) removeStreamServers(ctx context.Context, run *unstructured.Unstructured) error {
	background := metav1.DeletePropagationBackground
	jobs := r.Kube.BatchV1().Jobs(run.GetNamespace())
	var errs []error
	for _, name := range []string{streamJobName(run), shortName(string(run.GetUID()), fetchStep)} {
		errs = append(errs, ignoreGone(jobs.Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &background})))
	}
	return errors.Join(errs...)
}
