package coordinator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/strictjson"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BundleConfig is the cluster's recovery bundle (runtimebundle.Bundle): the stores it is kept in and how its Job runs.
// The coordinator reads it from --bundle-config, a JSON file the deployment renders.
type BundleConfig struct {
	// ToolImage is the image the bundle Job runs in, by digest: one with crane on PATH, the pull materialize-runtime
	// uses (such as the upstream crane image's debug variant); the coordinator installs the program into it.
	ToolImage string `json:"toolImage"`
	// Stores are the bundle stores, <region>/<bucket> each, one per failure domain.
	Stores []string `json:"stores"`
	// Endpoints are the object storage of each store's region, <region>=<base URL>.
	Endpoints []string `json:"endpoints"`
	PathStyle bool     `json:"pathStyle,omitempty"`
	// Drivers are the drivers of the regions whose stores another backend than S3 holds, <region>=<driver>.
	Drivers []string `json:"drivers,omitempty"`
	// AccountKeys are the azureBlob regions whose key is the storage account's instead of a client identity.
	AccountKeys []string `json:"accountKeys,omitempty"`
	// LockDays are the days a gcs region's driver locks each write for, <region>=<days>.
	LockDays []string `json:"lockDays,omitempty"`
	// Namespace is where the bundle Job runs, with its Secret (default: the journal).
	Namespace string `json:"namespace,omitempty"`
	// CredentialsSecret is the Secret in Namespace with the key that may put, get and list in every store:
	// AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY (also a Google Cloud Storage HMAC key or an Azure storage account's
	// name and key), or an Azure client identity's AZURE_TENANT_ID, AZURE_CLIENT_ID and AZURE_CLIENT_SECRET.
	CredentialsSecret string `json:"credentialsSecret"`
	// Images are further images to keep, <repository>[:tag]@sha256:<digest>, such as the platform's own; the same
	// digest again names another source.
	Images        []string `json:"images,omitempty"`
	ImagePlatform string   `json:"imagePlatform,omitempty"`
	// Every is the longest time between two runs while nothing changes (default a day); RetryAfter the time after a
	// failed run before the next (default an hour).
	Every      metav1.Duration `json:"every,omitempty"`
	RetryAfter metav1.Duration `json:"retryAfter,omitempty"`
	// RelockWithin is the bundle command's --relock-within (default a year).
	RelockWithin metav1.Duration `json:"relockWithin,omitempty"`
	// StageSize bounds the Job's scratch volume, which holds the images it pulls (default 8Gi).
	StageSize string `json:"stageSize,omitempty"`
	// Resources are the bundle container's.
	Resources *core.ResourceRequirements `json:"resources,omitempty"`
}

// condition sets the DataSet's condition RecoveryBundle: True while the bundle stores hold every image its points froze,
// False for confirmed missing images, and Unknown when an incomplete list cannot establish coverage.
func (b *Bundler) condition(ctx context.Context, key string, missing []string, incomplete bool) error {
	namespace, name, _ := strings.Cut(key, "/")
	sets := b.Platform.Resource(api.DataSets).Namespace(namespace)
	ds, err := sets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil // its points outlive it
	}
	if err != nil {
		return err
	}
	want := map[string]any{"type": "RecoveryBundle", "status": "True", "reason": "ImagesHeld",
		"message": "The recovery bundle stores hold every runtime image this data set's points froze.", "observedGeneration": ds.GetGeneration()}
	if len(missing) > 0 {
		want["status"], want["reason"] = "False", "ImagesMissing"
		want["message"] = fmt.Sprintf("The bundle report identified %d missing runtime image(s) this data set's points froze, so a restore without the "+
			"cluster's registry cannot run their steps: %s", len(missing), strings.Join(missing, ", "))
	} else if incomplete {
		want["status"], want["reason"] = "Unknown", "IncompleteBundleReport"
		want["message"] = "The bundle run reported more missing images than it could name. It could not confirm whether the stores hold all images this data set's points need."
	}
	return setDataSetCondition(ctx, b.Platform, ds, want, b.Now())
}

// LoadBundleConfig reads and checks the bundle's configuration.
func LoadBundleConfig(path string) (*BundleConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c BundleConfig
	if err := strictjson.Decode(raw, &c); err != nil {
		return nil, fmt.Errorf("the bundle configuration %s: %w", path, err)
	}
	return &c, c.Validate()
}

var pinnedImage = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// Validate checks that the configuration names a pinned tool image, at least one store with its region's endpoint
// and the Secret of the key.
func (c BundleConfig) Validate() error {
	if !pinnedImage.MatchString(c.ToolImage) {
		return fmt.Errorf("the bundle's toolImage %q is no image pinned by its digest", c.ToolImage)
	}
	if len(c.Stores) == 0 || c.CredentialsSecret == "" {
		return errors.New("the bundle names at least one store and its credentialsSecret")
	}
	fs := flagset.New("bundle", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	regionFlags := backend.RegionFlags(fs)
	var lockDays []string
	fs.Func("lock-days", "", func(v string) error { lockDays = append(lockDays, v); return nil })
	if err := fs.Parse(c.regionArgs()); err != nil {
		return fmt.Errorf("bundle stores: %w", err)
	}
	regions, err := regionFlags()
	if err != nil {
		return fmt.Errorf("bundle stores: %w", err)
	}
	days, err := backend.LockDays(lockDays)
	if err != nil {
		return fmt.Errorf("bundle stores: %w", err)
	}
	for _, s := range c.Stores {
		region, bucket, ok := strings.Cut(s, "/")
		if !ok || bucket == "" || strings.Contains(bucket, "/") {
			return fmt.Errorf("the bundle's store %q is no <region>/<bucket>", s)
		}
		if err := regions.Require(region); err != nil {
			return fmt.Errorf("the bundle's store %q: %w", s, err)
		}
		spec, err := regions.WriteSpec(region, bucket, days)
		if err != nil {
			return fmt.Errorf("the bundle's store %q: %w", s, err)
		}
		if !strings.HasPrefix(spec.Endpoint, "https://") {
			return fmt.Errorf("the bundle's endpoint for region %q requires HTTPS", region)
		}
		delete(days, region)
	}
	if len(days) > 0 {
		return fmt.Errorf("the bundle's lockDays name regions of no store: %v", slices.Sorted(maps.Keys(days)))
	}
	for _, i := range c.Images {
		if !pinnedImage.MatchString(i) {
			return fmt.Errorf("the bundle's image %q is no image pinned by its digest", i)
		}
	}
	_, sizeErr := c.stageLimit()
	return sizeErr
}

// regionArgs are the bundle command's flags of the stores' regions: their endpoints, drivers, account keys and lock days.
func (c BundleConfig) regionArgs() []string {
	var args []string
	for _, e := range c.Endpoints {
		args = append(args, "--region-endpoint", e)
	}
	if c.PathStyle {
		args = append(args, "--s3-path-style")
	}
	for _, d := range c.Drivers {
		args = append(args, "--driver", d)
	}
	for _, r := range c.AccountKeys {
		args = append(args, "--account-key", r)
	}
	for _, d := range c.LockDays {
		args = append(args, "--lock-days", d)
	}
	return args
}

func (c BundleConfig) stageLimit() (resource.Quantity, error) {
	if c.StageSize == "" {
		return resource.MustParse("8Gi"), nil
	}
	size, err := resource.ParseQuantity(c.StageSize)
	if err != nil {
		return resource.Quantity{}, fmt.Errorf("the bundle's stageSize: %w", err)
	}
	if size.Sign() <= 0 {
		return resource.Quantity{}, errors.New("the bundle's stageSize must be positive")
	}
	return size, nil
}

const bundleLabel = "bundle"

// BundleMetrics are the families the bundle's state sets.
type BundleMetrics struct {
	Succeeded, Missing, PointMissing *metrics.Family
}

// NewBundleMetrics registers the bundle's families.
func NewBundleMetrics(reg *metrics.Registry) BundleMetrics {
	return BundleMetrics{
		Succeeded:    reg.New("yoink_recovery_bundle_success_timestamp_seconds", "gauge", "When a recovery bundle run last succeeded."),
		Missing:      reg.New("yoink_recovery_bundle_images_missing", "gauge", "The declared runtime images the last recovery bundle run could not pull."),
		PointMissing: reg.New("yoink_recovery_bundle_point_images_missing", "gauge", "Per data set (<namespace>/<name>), the runtime images its points froze that the bundle stores lack."),
	}
}

// Bundler keeps the cluster's recovery bundle: in every pass of the leader it starts the bundle Job when the cluster's
// runtimes, the platform's image, the configuration or the images points froze changed since the last run it started,
// when the last success is older than Every, and RetryAfter after a failed run; and it records each ended run.
type Bundler struct {
	*Runner
	Config  BundleConfig
	Metrics BundleMetrics
}

// Pass moves the bundle once.
func (b *Bundler) Pass(ctx context.Context) error {
	state, err := b.state(ctx)
	if err != nil {
		return err
	}
	needed, required, err := b.pointImages(ctx)
	if err != nil {
		return err
	}
	namespace := state.JobNamespace
	if namespace == "" {
		namespace = b.jobNamespace() // journals written before the namespace was recorded
	}
	jobs := b.Kube.BatchV1().Jobs(namespace)
	if state.Job != "" && state.EndedAt == nil && !state.Starting {
		job, err := jobs.Get(ctx, state.Job, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			b.ended(&state.State, false, "the bundle Job is gone before it ended", nil)
		case err != nil:
			return err
		default:
			condition := terminalJobCondition(job)
			if condition == nil {
				return b.record(ctx, state, needed) // running
			}
			pods, err := b.Kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + job.Name})
			if err != nil {
				return err
			}
			summary, message := bundleSummary(pods.Items, condition)
			b.ended(&state.State, condition.Type == batch.JobComplete, message, summary)
		}
	}
	runtimes, input, err := b.input(ctx, required)
	if err != nil {
		return err
	}
	if state.Starting {
		if state.Input == input {
			return b.finishStart(ctx, state, runtimes, required, needed)
		}
		ready, err := b.priorBundleReady(ctx, state)
		if err != nil {
			return err
		}
		if ready {
			state.Starting = false
			return b.record(ctx, state, needed)
		}
	}
	now := b.Now()
	var due bool
	switch {
	case state.Input != input:
		due = true
	case state.Succeeded:
		due = state.SucceededAt == nil || now.Sub(state.SucceededAt.Time) >= durationOr(b.Config.Every, 24*time.Hour)
	default:
		due = state.EndedAt == nil || now.Sub(state.EndedAt.Time) >= durationOr(b.Config.RetryAfter, time.Hour)
	}
	if !due {
		return b.record(ctx, state, needed)
	}
	name := "yoink-bundle-" + strings.ToLower(rand.Text()[:20])
	state.Input, state.Job, state.StartedAt, state.EndedAt = input, name, &metav1.Time{Time: now}, nil
	state.Starting, state.JobNamespace = true, b.jobNamespace()
	if err := b.saveJournal(ctx, state); err != nil {
		return err
	}
	return b.finishStart(ctx, state, runtimes, required, needed)
}

// priorBundleReady keeps a previously started Job on its original plan when the inputs change.
func (b *Bundler) priorBundleReady(ctx context.Context, state *bundleJournal) (bool, error) {
	jobs := b.Kube.BatchV1().Jobs(state.JobNamespace)
	job, err := jobs.Get(ctx, state.Job, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := checkBundleAttempt(job, state.Input); err != nil {
		return false, err
	}
	plan, err := b.Kube.CoreV1().ConfigMaps(state.JobNamespace).Get(ctx, state.Job, metav1.GetOptions{})
	if err == nil {
		return true, checkBundlePlan(plan, job)
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	// The old plan never reached the API. Its Job cannot mount it and must
	// never receive the changed declarations. Delete only the observed UID.
	background := metav1.DeletePropagationBackground
	return false, ignoreGone(jobs.Delete(ctx, job.Name, metav1.DeleteOptions{PropagationPolicy: &background,
		Preconditions: &metav1.Preconditions{UID: &job.UID}}))
}

func (b *Bundler) finishStart(ctx context.Context, state *bundleJournal, runtimes []json.RawMessage, required []string, needed map[string][]string) error {
	if err := b.start(ctx, state.Job, state.Input, runtimes, required); err != nil {
		return err
	}
	state.Starting = false
	return b.record(ctx, state, needed)
}

func (b *Bundler) jobNamespace() string {
	if b.Config.Namespace != "" {
		return b.Config.Namespace
	}
	return b.Journal
}

func durationOr(d metav1.Duration, fallback time.Duration) time.Duration {
	if d.Duration > 0 {
		return d.Duration
	}
	return fallback
}

func (b *Bundler) ended(state *bundlestore.State, succeeded bool, message string, summary *bundlestore.Summary) {
	now := metav1.Time{Time: b.Now()}
	state.EndedAt, state.Succeeded, state.Message = &now, succeeded, message
	if summary != nil {
		state.Summary = summary
	}
	if succeeded {
		state.SucceededAt = &now
	}
}

// bundleSummary reads the ended Job's summary from its Pod's termination message, and a message for a failed one.
func bundleSummary(pods []core.Pod, condition *batch.JobCondition) (*bundlestore.Summary, string) {
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name != "bundle" || cs.State.Terminated == nil {
				continue
			}
			var s bundlestore.Summary
			if json.Unmarshal([]byte(cs.State.Terminated.Message), &s) == nil && s.Prefix != "" {
				message := ""
				if cs.State.Terminated.ExitCode != 0 {
					message = fmt.Sprintf("the bundle run ended with %d: %d declared image(s) missing, %d image(s) points need missing", cs.State.Terminated.ExitCode, s.MissingCount, s.RequiredMissingCount)
				}
				return &s, message
			}
			return nil, "the bundle run ended without a summary: " + cs.State.Terminated.Reason + " " + strconv.Itoa(int(cs.State.Terminated.ExitCode))
		}
	}
	if condition.Type == batch.JobFailed && condition.Reason != "" {
		return nil, clip(strings.TrimSpace(condition.Reason + " " + condition.Message))
	}
	return nil, "the bundle run's Pod is gone"
}

// pointImages are the images each data set's succeeded points froze (Backup.status.runtimeImages) that the last
// summary names as lacking, and every image any of them froze, as --require arguments.
func (b *Bundler) pointImages(ctx context.Context) (map[string][]string, []string, error) {
	list, err := b.Platform.Resource(Backups).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}
	pins := map[string]map[string]struct{}{}
	for _, item := range list.Items {
		var s RunStatus
		if err := api.Decode(item.Object, &s, "status"); err != nil || s.Phase != PhaseSucceeded || len(s.RuntimeImages) == 0 {
			continue
		}
		var spec struct {
			DataSetRef struct {
				Name string `json:"name"`
			} `json:"dataSetRef"`
		}
		_ = api.Decode(item.Object, &spec, "spec")
		key := item.GetNamespace() + "/" + spec.DataSetRef.Name
		if pins[key] == nil {
			pins[key] = map[string]struct{}{}
		}
		for _, image := range s.RuntimeImages {
			pins[key][image.Digest+"="+image.Platform] = struct{}{}
		}
	}
	byDataSet := make(map[string][]string, len(pins))
	required := map[string]struct{}{}
	for key, images := range pins {
		byDataSet[key] = slices.Sorted(maps.Keys(images))
		maps.Copy(required, images)
	}
	return byDataSet, slices.Sorted(maps.Keys(required)), nil
}

// input lists the cluster's runtimes and digests what a bundle run depends on: every runtime's image (digest,
// platform, sources and the digests it replaces), the platform's image, the configuration and the required images.
func (b *Bundler) input(ctx context.Context, required []string) ([]json.RawMessage, string, error) {
	var runtimes []json.RawMessage
	var images []string
	for _, gvr := range []string{"clusterbackupruntimes", "backupruntimes"} {
		list, err := b.Platform.Resource(api.DataSets.GroupVersion().WithResource(gvr)).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, "", err
		}
		for _, item := range list.Items {
			var spec struct {
				Image    json.RawMessage `json:"image"`
				Replaces json.RawMessage `json:"replaces"`
			}
			if err := api.Decode(item.Object, &spec, "spec"); err != nil {
				continue
			}
			images = append(images, string(spec.Image)+string(spec.Replaces))
			// only what the bundle command reads: the declaration's kind, name and image
			raw, err := json.Marshal(map[string]any{"apiVersion": item.GetAPIVersion(), "kind": item.GetKind(),
				"metadata": map[string]any{"name": item.GetName(), "namespace": item.GetNamespace()},
				"spec":     map[string]json.RawMessage{"image": spec.Image}})
			if err != nil {
				return nil, "", err
			}
			runtimes = append(runtimes, raw)
		}
	}
	slices.Sort(images)
	config, err := json.Marshal(b.Config)
	if err != nil {
		return nil, "", err
	}
	h := sha256.New()
	for _, part := range [][]string{images, required, {b.PlatformImage, string(config)}} {
		for _, p := range part {
			fmt.Fprintf(h, "%d:%s\n", len(p), p)
		}
		h.Write([]byte{0})
	}
	return runtimes, fmt.Sprintf("sha256:%x", h.Sum(nil)), nil
}

// start creates the bundle Job: the program, installed into the tool image, publishes the bundle of the runtimes it is
// given (a ConfigMap of the Job's own) and checks the required images, and writes its summary as its termination
// message.
func (b *Bundler) start(ctx context.Context, name, input string, runtimes []json.RawMessage, required []string) error {
	raw, err := json.Marshal(runtimes)
	if err != nil {
		return err
	}
	labels := map[string]string{api.Key(bundleLabel): "true", "app.kubernetes.io/name": "yoink-recovery-bundle"}
	namespace := b.jobNamespace()
	args := []string{"bundle", "--cluster", b.Cluster, "--runtimes", "/plan/runtimes.json", "--stage-in", "/stage",
		"--summary", "/dev/termination-log", "--relock-within", durationOr(b.Config.RelockWithin, 365*24*time.Hour).String()}
	for _, s := range b.Config.Stores {
		args = append(args, "--bucket", s)
	}
	args = append(args, b.Config.regionArgs()...)
	for _, i := range b.Config.Images {
		args = append(args, "--image", i)
	}
	if b.Config.ImagePlatform != "" {
		args = append(args, "--image-platform", b.Config.ImagePlatform)
	}
	for _, r := range required {
		args = append(args, "--require", r)
	}
	stage, err := b.Config.stageLimit()
	if err != nil {
		return err
	}
	resources := core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("100m"), core.ResourceMemory: resource.MustParse("128Mi")},
		Limits:   core.ResourceList{core.ResourceMemory: resource.MustParse("1Gi")},
	}
	if b.Config.Resources != nil {
		resources = *b.Config.Resources
	}
	yes, no := true, false
	user, backoff, deadline, ttl := int64(65532), int32(0), int64(3600), finishedJobTTL
	restricted := restrictedContainer()
	// the key the Secret holds, of two parts or a client identity: the command reads whichever is there
	env := []core.EnvVar{{Name: "HOME", Value: "/stage"}}
	for _, key := range []string{s3.EnvAccessKey, s3.EnvSecretKey, backend.EnvTenant, backend.EnvClient, backend.EnvClientSecret} {
		env = append(env, core.EnvVar{Name: key, ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{
			LocalObjectReference: core.LocalObjectReference{Name: b.Config.CredentialsSecret}, Key: key, Optional: &yes}}})
	}
	job := &batch.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels, Annotations: map[string]string{api.Key("bundle-input"): input}},
		Spec: batch.JobSpec{
			BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline, TTLSecondsAfterFinished: &ttl,
			Template: core.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: core.PodSpec{
					RestartPolicy: core.RestartPolicyNever, AutomountServiceAccountToken: &no, EnableServiceLinks: &no,
					SecurityContext: &core.PodSecurityContext{
						RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user, FSGroup: &user,
						SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: []core.Container{{
						Name: "install", Image: b.PlatformImage, Command: []string{"/yoink"}, Args: []string{"install", "/tools/yoink"},
						SecurityContext: restricted, Resources: installResources,
						VolumeMounts: []core.VolumeMount{{Name: "tools", MountPath: "/tools"}},
					}},
					Containers: []core.Container{{
						Name: "bundle", Image: b.Config.ToolImage, Command: []string{"/tools/yoink"}, Args: args,
						Env:             env,
						SecurityContext: restricted, Resources: resources,
						VolumeMounts: []core.VolumeMount{
							{Name: "tools", MountPath: "/tools", ReadOnly: true},
							{Name: "plan", MountPath: "/plan", ReadOnly: true},
							{Name: "stage", MountPath: "/stage"},
						},
					}},
					Volumes: []core.Volume{
						{Name: "tools", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
						{Name: "plan", VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: name}}}},
						{Name: "stage", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{SizeLimit: &stage}}},
					},
				},
			},
		},
	}
	jobs := b.Kube.BatchV1().Jobs(namespace)
	job.Spec.Template.Spec.PriorityClassName = b.WorkloadPriorityClassName
	created, err := jobs.Create(ctx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		created, err = jobs.Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			err = checkBundleAttempt(created, input)
		}
	}
	if err != nil {
		return err
	}
	// the Job's runtimes go with it (its TTL); its Pod waits for them to mount
	owner := metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: created.Name, UID: created.UID}
	plans := b.Kube.CoreV1().ConfigMaps(namespace)
	_, err = plans.Create(ctx, &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels, OwnerReferences: []metav1.OwnerReference{owner}},
		Data:       map[string]string{"runtimes.json": string(raw)},
	}, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	plan, err := plans.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	return checkBundlePlan(plan, created)
}

func checkBundlePlan(plan *core.ConfigMap, job *batch.Job) error {
	for _, owner := range plan.OwnerReferences {
		if owner.APIVersion == "batch/v1" && owner.Kind == "Job" && owner.Name == job.Name && owner.UID == job.UID {
			return nil
		}
	}
	return fmt.Errorf("bundle plan %s/%s belongs to a different Job", plan.Namespace, plan.Name)
}

func checkBundleAttempt(job *batch.Job, input string) error {
	if job.Annotations[api.Key("bundle-input")] != input || job.Labels[api.Key(bundleLabel)] != "true" {
		return fmt.Errorf("existing Job %s/%s does not match the journaled bundle attempt", job.Namespace, job.Name)
	}
	return nil
}

// bundleJournal keeps the resource version read for this pass so a stale writer
// cannot overwrite another coordinator's reservation.
type bundleJournal struct {
	bundlestore.State
	cm *core.ConfigMap
}

func (b *Bundler) state(ctx context.Context) (*bundleJournal, error) {
	s := new(bundleJournal)
	cm, err := b.Kube.CoreV1().ConfigMaps(b.Journal).Get(ctx, bundlestore.StateName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	s.cm = cm
	if raw := cm.Data["state.json"]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &s.State) // an unreadable state starts afresh
	}
	return s, nil
}

// record writes the state with the images each data set's points need that the last summary names as lacking, and
// sets the metrics from it.
func (b *Bundler) record(ctx context.Context, s *bundleJournal, needed map[string][]string) error {
	s.Needed = map[string][]string{}
	var lacking []string
	incomplete := false
	if s.Summary != nil {
		lacking = s.Summary.RequiredMissing
		incomplete = s.Summary.RequiredMissingCount > len(lacking)
	}
	values, labelSets := map[string]float64{}, map[string]map[string]string{}
	for key, images := range needed {
		var missing []string
		for _, image := range images {
			if slices.Contains(lacking, image) {
				missing = append(missing, image)
			}
		}
		// the data set as every per-data-set series names it: <namespace>/<name>, never a label "namespace", which the
		// scrape's own target label would shadow
		if !incomplete || len(missing) > 0 {
			values[key], labelSets[key] = float64(len(missing)), map[string]string{"dataset": key}
		}
		if len(missing) > 0 {
			s.Needed[key] = missing
		}
	}
	b.Metrics.PointMissing.Replace(values, labelSets)
	if s.Summary != nil {
		for key := range needed {
			if err := b.condition(ctx, key, s.Needed[key], incomplete); err != nil {
				b.Log.Error("the recovery bundle's condition of a data set", "dataSet", key, "error", err)
			}
		}
	}
	if s.SucceededAt != nil {
		b.Metrics.Succeeded.Set(nil, float64(s.SucceededAt.Unix()))
	}
	if s.Summary != nil {
		b.Metrics.Missing.Set(nil, float64(s.Summary.MissingCount))
	}
	return b.saveJournal(ctx, s)
}

func (b *Bundler) saveJournal(ctx context.Context, s *bundleJournal) error {
	raw, err := json.Marshal(s.State)
	if err != nil {
		return err
	}
	cms := b.Kube.CoreV1().ConfigMaps(b.Journal)
	if s.cm == nil {
		s.cm, err = cms.Create(ctx, &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: bundlestore.StateName, Namespace: b.Journal},
			Data: map[string]string{"state.json": string(raw)}}, metav1.CreateOptions{})
		return err
	}
	if s.cm.Data["state.json"] == string(raw) {
		return nil
	}
	if s.cm.Data == nil {
		s.cm.Data = make(map[string]string)
	}
	s.cm.Data["state.json"] = string(raw)
	s.cm, err = cms.Update(ctx, s.cm, metav1.UpdateOptions{})
	return err
}
