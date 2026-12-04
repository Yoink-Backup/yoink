package coordinator

import (
	"cmp"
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
	"github.com/Yoink-Backup/yoink/internal/worker"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A restore step {materialize: {artifact, destination, preserveObjectKeys}} puts a versionedObjectSet of the point back:
// the platform runs it, not a procedure runtime, as a Job of the fetch account that reads the point's object index from
// the fetch's output, checks it against the capture's inventory in the point and reads every object from the objects
// repository through the broker. Its destination is a directory of the Restore's run volume (work/<name>, which later
// steps see as /work/<name>) or a binding of the recovery target whose output Secret names a bucket and its writer key
// (target.<binding>). A drill writes only a sample of the set into a target bucket and checks every other object
// without writing it, so its target needs room for the sample alone.

// materializeAction is a materialize step of a frozen procedure.
type materializeAction struct {
	Artifact           string             `json:"artifact"`
	Destination        string             `json:"destination"`
	PreserveObjectKeys bool               `json:"preserveObjectKeys"`
	WrittenInventory   string             `json:"writtenInventory"`
	Workers            int                `json:"workers"`
	KeysFrom           string             `json:"keysFrom"`
	VerifyWithin       string             `json:"verifyWithin"`
	Sample             *MaterializeSample `json:"sample"`
}

// MaterializeSample declares the bounds of a restore test's bucket sample.
type MaterializeSample struct {
	MaxObjects *int64 `json:"maxObjects"`
	MaxBytes   string `json:"maxBytes"`
}

// Bounds resolves the declared sample limits, using the drill defaults for omitted values.
func (sample *MaterializeSample) Bounds() (worker.Sample, error) {
	out := worker.DefaultSample
	if sample == nil {
		return out, nil
	}
	if sample.MaxObjects != nil {
		out.MaxObjects = int(*sample.MaxObjects)
	}
	if sample.MaxBytes != "" {
		q, err := resource.ParseQuantity(sample.MaxBytes)
		if err != nil || q.Sign() < 0 {
			return out, fmt.Errorf("the sample's maxBytes %q is no quantity of bytes", sample.MaxBytes)
		}
		out.MaxBytes = q.Value()
	}
	return out, nil
}

var (
	workDestination   = regexp.MustCompile(`^work/([a-z0-9][a-z0-9-]*)$`)
	targetDestination = regexp.MustCompile(`^target\.([a-zA-Z][a-zA-Z0-9_-]*)$`)
)

// targetBucketKeys are the keys a target binding's Secret must hold for a materialize step to write its bucket.
var targetBucketKeys = []string{"endpoint", "region", "bucket", "access-key-id", "secret-access-key"}

// MaterializeJob describes the Job that puts one object set of a fetched point back into its destination: a directory
// of the run volume (Dir, below /work) or the bucket a target Secret names (TargetSecret, mounted read-only). Inventory
// is the capture's inventory of the set in the point (/point/...), Sample a drill's sample of a target bucket and
// Written the file of /work that receives the inventory of what the Job wrote.
type MaterializeJob struct {
	Namespace, Name       string
	Labels                map[string]string
	Owner                 metav1.OwnerReference
	PlatformImage, Broker string
	DataSet, Point        string
	Artifact              string
	Inventory             string
	Dir                   string
	TargetSecret          string
	Sample                *worker.Sample
	Written               string
	ExistingEmpty         bool
	// Workers is how many objects the Job moves or checks at once, MaterializeObjectWorkers for 0.
	Workers        int
	KeysFrom       string
	Verify         *worker.Rotation
	RunVolumeClaim string
	Deadline       time.Duration
}

// MaterializeObjectWorkers is how many objects a materialize Job moves or checks at once when its step names no number:
// a drill reads every object of a set, so its time is the set's size over what the workers read together. Measured
// 2026-11-30 on 4943 objects (136 GB): 8 workers read 100 MB/s, 16 workers 150 MB/s and 32 workers 149 MB/s, the link's
// limit, so more workers only hold more memory.
const MaterializeObjectWorkers = 16

// Build returns the materialize Job.
func (m MaterializeJob) Build() (*batch.Job, error) {
	if m.Broker == "" || !digestPattern.MatchString(m.Point) || m.Artifact == "" || (m.Dir == "") == (m.TargetSecret == "") || (m.Sample != nil && m.TargetSecret == "") ||
		!strings.HasPrefix(m.Inventory, "/point/") || (m.Written != "" && !strings.HasPrefix(m.Written, "/work/")) ||
		(m.KeysFrom != "" && (m.Sample != nil || !strings.HasPrefix(m.KeysFrom, "/work/"))) {
		return nil, errors.New("a materialize Job needs the broker, a point, its object set with its inventory and one destination")
	}
	workers := cmp.Or(m.Workers, MaterializeObjectWorkers)
	resources := MaterializeResourcesFor(workers)
	args := []string{"worker", "materialize", "--data-set", m.DataSet, "--broker", m.Broker, "--object-workers", fmt.Sprint(workers),
		"--recovery-point", m.Point, "--artifact", m.Artifact, "--fetch-out", api.FetchDir, "--inventory", m.Inventory}
	mounts := []core.VolumeMount{
		{Name: "run", MountPath: api.FetchDir, SubPath: "fetch", ReadOnly: true},
		{Name: "run", MountPath: "/point", SubPath: "point", ReadOnly: true},
	}
	volumes := []core.Volume{runVolume(m.RunVolumeClaim, false)}
	if m.Dir != "" {
		args = append(args, "--materialize-dir", m.Dir)
	} else {
		args = append(args, "--target", api.TargetDir)
		mounts = append(mounts, core.VolumeMount{Name: "target", MountPath: api.TargetDir, ReadOnly: true})
		volumes = append(volumes, core.Volume{Name: "target", VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: m.TargetSecret}}})
	}
	if m.Sample != nil {
		args = append(args, "--sample", "--sample-objects", fmt.Sprint(m.Sample.MaxObjects), "--sample-bytes", fmt.Sprint(m.Sample.MaxBytes))
	}
	if m.Written != "" {
		args = append(args, "--written-inventory", m.Written)
	}
	if m.ExistingEmpty {
		args = append(args, "--existing-empty")
	}
	if m.KeysFrom != "" {
		args = append(args, "--keys-from", m.KeysFrom)
	}
	if v := m.Verify; v != nil {
		args = append(args, "--verify-slices", fmt.Sprint(v.Slices), "--verify-slot", fmt.Sprint(v.Slot), "--verify-new-after", v.NewAfter.UTC().Format(time.RFC3339))
	}
	switch {
	case m.Dir != "" || m.Written != "":
		mounts = append(mounts, core.VolumeMount{Name: "run", MountPath: "/work", SubPath: "work"})
	case m.KeysFrom != "":
		mounts = append(mounts, core.VolumeMount{Name: "run", MountPath: "/work", SubPath: "work", ReadOnly: true})
	}
	return platformJob{
		Namespace: m.Namespace, Name: m.Name, Labels: m.Labels, Owner: m.Owner, Image: m.PlatformImage, Account: FetchAccount, Process: "materialize",
		Args: args, Mounts: mounts, Volumes: volumes, Deadline: m.Deadline, Resources: &resources,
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
	outputs targetOutputs, declared PointDeclarations, index int, m materializeAction, status *restoreStatus) (bool, error) {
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
	// a drill samples a target bucket; a directory of the run volume is the input of later steps and holds the whole set
	var sample *worker.Sample
	if spec.Mode == api.ModeDrill && secret != "" && m.KeysFrom == "" {
		bounds, err := m.Sample.Bounds()
		if err != nil {
			return false, failStep(status, label, failure.InvalidDeclaration, err, r.Now())
		}
		sample = &bounds
	}
	verify, err := r.rotation(ctx, restore, spec, m)
	if err != nil {
		return false, failStep(status, label, failure.InvalidDeclaration, err, r.Now())
	}
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	want, err := MaterializeJob{
		Namespace: ns, Name: shortName(uid, fmt.Sprintf("r%d", index)), Owner: owner(restore), PlatformImage: r.platformImageOf(restore), Broker: r.Broker,
		DataSet: spec.DataSetRef.Name, Point: spec.RecoveryPointRef.ID, Artifact: m.Artifact, Inventory: proc.Artifacts[m.Artifact].Inventory,
		Dir: dir, TargetSecret: secret, Sample: sample, Written: m.WrittenInventory, Workers: ObjectWorkersFor(m.Workers, MaterializeObjectWorkers, declared.Objects, declared.ObjectBytes), KeysFrom: m.KeysFrom, Verify: verify,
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
	return r.observeMaterialize(ctx, job, label, m, status)
}

// rotation is a drill's share of the copies a step with verifyWithin reads back, from the tier's shortest restore-test
// interval: as many slots as it fits into verifyWithin, this drill's slot by the time it was asked for, and the copies
// stored since the previous drill could have read them (one interval and a day's margin before). Without verifyWithin,
// a tier or a restore-test rule it reads every copy (nil).
func (r *Runner) rotation(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, m materializeAction) (*worker.Rotation, error) {
	if spec.Mode != api.ModeDrill || m.VerifyWithin == "" {
		return nil, nil
	}
	within, err := time.ParseDuration(m.VerifyWithin)
	if err != nil || within <= 0 {
		return nil, fmt.Errorf("verifyWithin %q is no duration", m.VerifyWithin)
	}
	interval := r.restoreTestInterval(ctx, restore.GetNamespace(), spec.DataSetRef.Name)
	if interval <= 0 {
		return nil, nil
	}
	slices := int((within + interval - 1) / interval)
	if slices <= 1 {
		return nil, nil
	}
	at := restore.GetCreationTimestamp().Time
	if at.IsZero() {
		at = r.Now()
	}
	return &worker.Rotation{Slices: slices, Slot: int((at.Unix() / int64(interval/time.Second)) % int64(slices)), NewAfter: at.Add(-interval - verifyMargin)}, nil
}

// verifyMargin is how much earlier than one restore-test interval a rotating drill still reads every copy stored then:
// the time a drill takes and the clocks' skew.
const verifyMargin = 24 * time.Hour

// restoreTestInterval is the shortest restore-test interval of the data set's tier, or 0 where none is known.
func (r *Runner) restoreTestInterval(ctx context.Context, namespace, dataSet string) time.Duration {
	ds, err := r.Platform.Resource(api.DataSets).Namespace(namespace).Get(ctx, dataSet, metav1.GetOptions{})
	if err != nil {
		return 0
	}
	tier, _, _ := unstructured.NestedString(ds.Object, "status", "enrollment", "tier")
	if tier == "" {
		return 0
	}
	t, err := r.Platform.Resource(api.BackupTiers).Get(ctx, tier, metav1.GetOptions{})
	if err != nil {
		return 0
	}
	var rules struct {
		RestoreTests []tierTest `json:"restoreTests"`
	}
	if api.Decode(t.Object, &rules, "spec") != nil {
		return 0
	}
	var shortest time.Duration
	for _, rule := range rules.RestoreTests {
		if d, err := api.ParseCadence(rule.Every); err == nil && d > 0 && (shortest == 0 || d < shortest) {
			shortest = d
		}
	}
	return shortest
}

// observeMaterialize records a materialize Job's state on its step, and once it ended what it checked and wrote.
func (r *Runner) observeMaterialize(ctx context.Context, job *batch.Job, label string, m materializeAction, status *restoreStatus) (bool, error) {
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
	var done worker.Materialized
	if err != nil || failed || report.Error != "" || json.Unmarshal(report.Result, &done) != nil {
		class := stepClass(job, attempts, report.Class, failure.PlatformError)
		return false, failStep(status, label, class, errors.New(cmpOrError(report.Error, err, "the materialize Job failed")), r.Now())
	}
	set := objectSetRecord(label, m, done)
	status.ObjectSets = append(slices.DeleteFunc(status.ObjectSets, func(s RestoreObjectSet) bool { return s.Step == label }), set)
	setStep(status, label, api.Succeeded, set.message(), r.Now())
	return true, nil
}

// RestoreObjectSet is what one materialize step of a Restore did with its object set (status.objectSets): counts and
// a rate, never keys.
type RestoreObjectSet struct {
	Step            string `json:"step"`
	Artifact        string `json:"artifact"`
	Destination     string `json:"destination,omitempty"`
	VerifiedObjects int64  `json:"verifiedObjects,omitempty"`
	VerifiedBytes   int64  `json:"verifiedBytes,omitempty"`
	WrittenObjects  int64  `json:"writtenObjects,omitempty"`
	WrittenBytes    int64  `json:"writtenBytes,omitempty"`
	Sampled         bool   `json:"sampled,omitempty"`
	Chosen          bool   `json:"chosen,omitempty"`
	SkippedObjects  int64  `json:"skippedObjects,omitempty"`
	VerifyWithin    string `json:"verifyWithin,omitempty"`
	Milliseconds    int64  `json:"milliseconds,omitempty"`
	BytesPerSecond  int64  `json:"bytesPerSecond,omitempty"`
}

// objectSetRecord is a materialize step's record of what its Job reported.
func objectSetRecord(label string, m materializeAction, done worker.Materialized) RestoreObjectSet {
	set := RestoreObjectSet{Step: label, Artifact: m.Artifact, Destination: m.Destination, VerifiedObjects: int64(done.Verified), VerifiedBytes: done.VerifiedBytes,
		WrittenObjects: int64(done.Written), WrittenBytes: done.WrittenBytes, Sampled: done.Sampled, Chosen: m.KeysFrom != "", Milliseconds: done.Milliseconds}
	if done.Skipped > 0 {
		set.SkippedObjects, set.VerifyWithin = int64(done.Skipped), m.VerifyWithin
	}
	if done.Milliseconds > 0 {
		set.BytesPerSecond = done.VerifiedBytes * 1000 / done.Milliseconds
	}
	return set
}

// message is the step's message: what it checked, how fast, and what it wrote where.
func (s RestoreObjectSet) message() string {
	checked := fmt.Sprintf("checked %d objects (%s", s.VerifiedObjects, api.ByteSize(s.VerifiedBytes))
	if s.BytesPerSecond > 0 {
		checked += ", " + api.ByteSize(s.BytesPerSecond) + "/s"
	}
	if s.SkippedObjects > 0 {
		checked += fmt.Sprintf("; skipped %d already checked within %s", s.SkippedObjects, s.VerifyWithin)
	}
	if s.Sampled {
		return fmt.Sprintf("%s); wrote a sample of %d (%s) into %s and read it back", checked, s.WrittenObjects, api.ByteSize(s.WrittenBytes), s.Destination)
	}
	if s.Chosen {
		return fmt.Sprintf("%s); wrote the %d chosen (%s) into %s", checked, s.WrittenObjects, api.ByteSize(s.WrittenBytes), s.Destination)
	}
	return fmt.Sprintf("%s); wrote all of them into %s", checked, s.Destination)
}
