package coordinator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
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
	// Namespace is where the bundle Job runs, with its Secret (default: the journal).
	Namespace string `json:"namespace,omitempty"`
	// CredentialsSecret is the Secret in Namespace whose AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY may put,
	// get and list in every store.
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
// False naming those they lack. It writes only a change, under the DataSet's resourceVersion.
func (b *Bundler) condition(ctx context.Context, key string, missing []string) error {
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
		want["message"] = fmt.Sprintf("The recovery bundle stores lack %d runtime image(s) this data set's points froze, so a restore without the "+
			"cluster's registry cannot run their steps: %s", len(missing), strings.Join(missing, ", "))
	}
	conditions, _, _ := unstructured.NestedSlice(ds.Object, "status", "conditions")
	at := -1
	for i, c := range conditions {
		if m, ok := c.(map[string]any); ok && m["type"] == "RecoveryBundle" {
			at = i
			if m["status"] == want["status"] && m["reason"] == want["reason"] && m["message"] == want["message"] {
				return nil
			}
			if m["status"] == want["status"] {
				want["lastTransitionTime"] = m["lastTransitionTime"]
			}
		}
	}
	if want["lastTransitionTime"] == nil {
		want["lastTransitionTime"] = b.Now().UTC().Format(time.RFC3339)
	}
	if at < 0 {
		conditions = append(conditions, want)
	} else {
		conditions[at] = want
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": ds.GetResourceVersion()},
		"status": map[string]any{"conditions": conditions}})
	if err != nil {
		return err
	}
	_, err = sets.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	return err
}

// LoadBundleConfig reads and checks the bundle's configuration.
func LoadBundleConfig(path string) (*BundleConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c BundleConfig
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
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
	regions := map[string]bool{}
	for _, e := range c.Endpoints {
		region, base, ok := strings.Cut(e, "=")
		if !ok || region == "" || !strings.HasPrefix(base, "https://") {
			return fmt.Errorf("the bundle's endpoint %q is no <region>=https://<host>", e)
		}
		regions[region] = true
	}
	for _, s := range c.Stores {
		region, bucket, ok := strings.Cut(s, "/")
		if !ok || bucket == "" || strings.Contains(bucket, "/") || !regions[region] {
			return fmt.Errorf("the bundle's store %q is no <region>/<bucket> of a region its endpoints name", s)
		}
	}
	for _, i := range c.Images {
		if !pinnedImage.MatchString(i) {
			return fmt.Errorf("the bundle's image %q is no image pinned by its digest", i)
		}
	}
	if c.StageSize != "" {
		if _, err := resource.ParseQuantity(c.StageSize); err != nil {
			return fmt.Errorf("the bundle's stageSize: %w", err)
		}
	}
	return nil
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
	jobs := b.Kube.BatchV1().Jobs(b.jobNamespace())
	if state.Job != "" && state.EndedAt == nil {
		job, err := jobs.Get(ctx, state.Job, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			b.ended(&state, false, "the bundle Job is gone before it ended", nil)
		case err != nil:
			return err
		case job.Status.Succeeded > 0 || job.Status.Failed > 0:
			summary, message := b.summary(ctx, job)
			b.ended(&state, job.Status.Succeeded > 0, message, summary)
		default:
			return b.record(ctx, state, needed) // running
		}
	}
	runtimes, input, err := b.input(ctx, required)
	if err != nil {
		return err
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
	name := fmt.Sprintf("yoink-bundle-%s-%d", input[7:17], now.Unix())
	if err := b.start(ctx, name, runtimes, required); err != nil {
		return err
	}
	state.Input, state.Job, state.StartedAt, state.EndedAt = input, name, &metav1.Time{Time: now}, nil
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

// summary reads the ended Job's summary from its Pod's termination message, and a message for a failed one.
func (b *Bundler) summary(ctx context.Context, job *batch.Job) (*bundlestore.Summary, string) {
	pods, err := b.Kube.CoreV1().Pods(b.jobNamespace()).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + job.Name})
	if err != nil {
		return nil, err.Error()
	}
	for _, pod := range pods.Items {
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
	return nil, "the bundle run's Pod is gone"
}

// pointImages are the images each data set's succeeded points froze (Backup.status.runtimeImages) that the last
// summary names as lacking, and every image any of them froze, as --require arguments.
func (b *Bundler) pointImages(ctx context.Context) (map[string][]string, []string, error) {
	list, err := b.Platform.Resource(Backups).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}
	byDataSet := map[string][]string{}
	var required []string
	for _, item := range list.Items {
		var s RunStatus
		if err := api.Decode(item.Object, &s, "status"); err != nil || s.Phase != PhaseSucceeded {
			continue
		}
		var spec struct {
			DataSetRef struct {
				Name string `json:"name"`
			} `json:"dataSetRef"`
		}
		_ = api.Decode(item.Object, &spec, "spec")
		key := item.GetNamespace() + "/" + spec.DataSetRef.Name
		for _, image := range s.RuntimeImages {
			r := image.Digest + "=" + image.Platform
			if !slices.Contains(required, r) {
				required = append(required, r)
			}
			if !slices.Contains(byDataSet[key], r) {
				byDataSet[key] = append(byDataSet[key], r)
			}
		}
	}
	slices.Sort(required)
	return byDataSet, required, nil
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
func (b *Bundler) start(ctx context.Context, name string, runtimes []json.RawMessage, required []string) error {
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
	for _, e := range b.Config.Endpoints {
		args = append(args, "--s3-endpoint", e)
	}
	if b.Config.PathStyle {
		args = append(args, "--s3-path-style")
	}
	for _, i := range b.Config.Images {
		args = append(args, "--image", i)
	}
	if b.Config.ImagePlatform != "" {
		args = append(args, "--image-platform", b.Config.ImagePlatform)
	}
	for _, r := range required {
		args = append(args, "--require", r)
	}
	stage := resource.MustParse("8Gi")
	if b.Config.StageSize != "" {
		if stage, err = resource.ParseQuantity(b.Config.StageSize); err != nil {
			return fmt.Errorf("the bundle's stageSize: %w", err)
		}
	}
	resources := core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("100m"), core.ResourceMemory: resource.MustParse("128Mi")},
		Limits:   core.ResourceList{core.ResourceMemory: resource.MustParse("1Gi")},
	}
	if b.Config.Resources != nil {
		resources = *b.Config.Resources
	}
	yes, no := true, false
	user, backoff, deadline, ttl := int64(65532), int32(0), int64(3600), int32(7*24*3600)
	restricted := restrictedContainer()
	secret := func(key string) core.EnvVar {
		return core.EnvVar{Name: key, ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{
			LocalObjectReference: core.LocalObjectReference{Name: b.Config.CredentialsSecret}, Key: key}}}
	}
	job := &batch.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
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
						Env:             []core.EnvVar{{Name: "HOME", Value: "/stage"}, secret("AWS_ACCESS_KEY_ID"), secret("AWS_SECRET_ACCESS_KEY")},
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
	created, err := b.Kube.BatchV1().Jobs(namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	// the Job's runtimes go with it (its TTL); its Pod waits for them to mount
	owner := metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: created.Name, UID: created.UID}
	if _, err := b.Kube.CoreV1().ConfigMaps(namespace).Create(ctx, &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels, OwnerReferences: []metav1.OwnerReference{owner}},
		Data:       map[string]string{"runtimes.json": string(raw)},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

func (b *Bundler) state(ctx context.Context) (bundlestore.State, error) {
	var s bundlestore.State
	cm, err := b.Kube.CoreV1().ConfigMaps(b.Journal).Get(ctx, bundlestore.StateName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if raw := cm.Data["state.json"]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &s) // an unreadable state starts afresh
	}
	return s, nil
}

// record writes the state with the images each data set's points need that the last summary names as lacking, and
// sets the metrics from it.
func (b *Bundler) record(ctx context.Context, s bundlestore.State, needed map[string][]string) error {
	s.Needed = map[string][]string{}
	lacking := []string{}
	if s.Summary != nil {
		lacking = s.Summary.RequiredMissing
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
		values[key], labelSets[key] = float64(len(missing)), map[string]string{"dataset": key}
		if len(missing) > 0 {
			s.Needed[key] = missing
		}
	}
	b.Metrics.PointMissing.Replace(values, labelSets)
	if s.Summary != nil {
		for key := range needed {
			if err := b.condition(ctx, key, s.Needed[key]); err != nil {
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
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	cms := b.Kube.CoreV1().ConfigMaps(b.Journal)
	cm, err := cms.Get(ctx, bundlestore.StateName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cms.Create(ctx, &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: bundlestore.StateName, Namespace: b.Journal},
			Data: map[string]string{"state.json": string(raw)}}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if cm.Data["state.json"] == string(raw) {
		return nil
	}
	cm.Data = map[string]string{"state.json": string(raw)}
	_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
	return err
}
