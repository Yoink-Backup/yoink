package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A restore step {materialize: {artifact, destination, preserveObjectKeys}} puts a versionedObjectSet of the point back:
// the platform runs it, not a procedure runtime, as a Job of the fetch account that reads the point's object index from
// the fetch's output and every object from the objects repository through the broker. Its destination is a directory
// of the Restore's run volume (work/<name>, which later steps see as /work/<name>) or a binding of the recovery target
// whose output Secret names a bucket and its writer key (target.<binding>).

// materializeAction is a materialize step of a frozen procedure.
type materializeAction struct {
	Artifact           string `json:"artifact"`
	Destination        string `json:"destination"`
	PreserveObjectKeys bool   `json:"preserveObjectKeys"`
}

var (
	workDestination   = regexp.MustCompile(`^work/([a-z0-9][a-z0-9-]*)$`)
	targetDestination = regexp.MustCompile(`^target\.([a-zA-Z][a-zA-Z0-9_-]*)$`)
)

// targetBucketKeys are the keys a target binding's Secret must hold for a materialize step to write its bucket.
var targetBucketKeys = []string{"endpoint", "region", "bucket", "access-key-id", "secret-access-key"}

// MaterializeJob describes the Job that puts one object set of a fetched point back into its destination: a directory
// of the run volume (Dir, below /work) or the bucket a target Secret names (TargetSecret, mounted read-only).
type MaterializeJob struct {
	Namespace, Name       string
	Labels                map[string]string
	Owner                 metav1.OwnerReference
	PlatformImage, Broker string
	DataSet, Point        string
	Artifact              string
	Dir                   string
	TargetSecret          string
	RunVolumeClaim        string
	Deadline              time.Duration
}

// Build returns the materialize Job.
func (m MaterializeJob) Build() (*batch.Job, error) {
	if m.Broker == "" || !digestPattern.MatchString(m.Point) || m.Artifact == "" || (m.Dir == "") == (m.TargetSecret == "") {
		return nil, errors.New("a materialize Job needs the broker, a point, its object set and one destination")
	}
	args := []string{"worker", "materialize", "--data-set", m.DataSet, "--broker", m.Broker,
		"--recovery-point", m.Point, "--artifact", m.Artifact, "--fetch-out", "/yoink/fetch"}
	mounts := []core.VolumeMount{{Name: "run", MountPath: "/yoink/fetch", SubPath: "fetch", ReadOnly: true}}
	volumes := []core.Volume{runVolume(m.RunVolumeClaim, false)}
	if m.Dir != "" {
		args = append(args, "--materialize-dir", m.Dir)
		mounts = append(mounts, core.VolumeMount{Name: "run", MountPath: "/work", SubPath: "work"})
	} else {
		args = append(args, "--target", "/yoink/target")
		mounts = append(mounts, core.VolumeMount{Name: "target", MountPath: "/yoink/target", ReadOnly: true})
		volumes = append(volumes, core.Volume{Name: "target", VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: m.TargetSecret}}})
	}
	return platformJob{
		Namespace: m.Namespace, Name: m.Name, Labels: m.Labels, Owner: m.Owner, Image: m.PlatformImage, Account: FetchAccount, Process: "materialize",
		Args: args, Mounts: mounts, Volumes: volumes, Deadline: m.Deadline, Resources: &ObjectSetTransferResources,
	}.build()
}

// materializeDestination resolves a step's destination: a run volume directory, or the Secret of a target binding.
func materializeDestination(c enrollment.CaptureCatalog, outputs targetOutputs, m materializeAction) (dir, secret string, err error) {
	if !m.PreserveObjectKeys {
		return "", "", errors.New("a materialize step preserves its objects' keys")
	}
	if w := workDestination.FindStringSubmatch(m.Destination); w != nil {
		return "/work/" + w[1], "", nil
	}
	t := targetDestination.FindStringSubmatch(m.Destination)
	if t == nil {
		return "", "", fmt.Errorf("destination %q is neither work/<name> nor target.<binding>", m.Destination)
	}
	var profile profileSpec
	if err := api.Decode(c.Profile.Object, &profile, "spec"); err != nil {
		return "", "", err
	}
	b, ok := profile.Bindings[t[1]]
	s, found := outputs.Secrets[b.From]
	if !ok || !found {
		return "", "", fmt.Errorf("binding %s names no target output Secret", t[1])
	}
	for _, k := range targetBucketKeys {
		if !slices.Contains(s.Keys, k) {
			return "", "", fmt.Errorf("binding %s's Secret lacks %s: a bucket destination needs %s", t[1], k, strings.Join(targetBucketKeys, ", "))
		}
	}
	return "", s.Name, nil
}

// materializeStep runs and observes one materialize step of a Restore, recorded as its restore step's label.
func (r *Runner) materializeStep(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, proc restoreActions, spec restoreSpec,
	outputs targetOutputs, index int, m materializeAction, status *restoreStatus) (bool, error) {
	label := fmt.Sprintf("restore-%d", index)
	switch stepState(*status, label) {
	case api.Succeeded:
		return true, nil
	case api.Failed:
		return false, failure.Classed(failure.Class(stepReasonOf(*status, label)), fmt.Errorf("%s failed", label))
	}
	if a, ok := proc.Artifacts[m.Artifact]; !ok || a.Type != "versionedObjectSet" {
		return false, failStep(status, label, failure.InvalidDeclaration, fmt.Errorf("artifact %s is no versioned object set", m.Artifact), r.Now())
	}
	dir, secret, err := materializeDestination(c, outputs, m)
	if err != nil {
		return false, failStep(status, label, failure.InvalidDeclaration, err, r.Now())
	}
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	want, err := MaterializeJob{
		Namespace: ns, Name: shortName(uid, fmt.Sprintf("r%d", index)), Owner: owner(restore), PlatformImage: r.PlatformImage, Broker: r.Broker,
		DataSet: spec.DataSetRef.Name, Point: spec.RecoveryPointRef.ID, Artifact: m.Artifact, Dir: dir, TargetSecret: secret,
		RunVolumeClaim: runVolumeName(restore), Deadline: r.StepDeadline,
		Labels: map[string]string{api.Key("run"): uid, api.Key("step"): label, "app.kubernetes.io/name": FetchAccount},
	}.Build()
	if err != nil {
		return false, err
	}
	job, err := r.createOrGetJob(ctx, want, restore.GetUID())
	if err != nil {
		return false, err
	}
	if stepState(*status, label) == "" {
		setStep(status, label, api.Running, "", r.Now())
	}
	pods, attempts, err := r.jobAttempts(ctx, job, stepAttempts(*status, label))
	if err != nil {
		return false, err
	}
	setAttempts(status, label, attempts)
	finished, failed := jobDone(job)
	if !finished {
		return false, nil
	}
	report, err := reportOf(pods, "materialize")
	var done struct {
		Objects int   `json:"objects"`
		Bytes   int64 `json:"bytes"`
	}
	if err != nil || failed || report.Error != "" || json.Unmarshal(report.Result, &done) != nil {
		class := stepClass(job, attempts, report.Class, failure.PlatformError)
		return false, failStep(status, label, class, errors.New(cmpOrError(report.Error, err, "the materialize Job failed")), r.Now())
	}
	setStep(status, label, api.Succeeded, fmt.Sprintf("%d objects, %d bytes", done.Objects, done.Bytes), r.Now())
	return true, nil
}
