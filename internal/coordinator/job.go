package coordinator

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/dispatch"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Paths inside a step's Pod. procedure-step reads the plan, point, work and attempt paths at fixed locations.
const (
	tokenPath = "/var/run/secrets/kubernetes.io/serviceaccount"
	toolsPath = "/tools"
	// SeedDir is where a seed container mounts the writable directory it fills.
	SeedDir      = api.SeedDir
	planPath     = api.PlanDir
	planFile     = "step.json"
	bindingsPath = "/bindings"
	// StepUser runs every container of a step; the run volume belongs to its group.
	StepUser = int64(65532)
)

var imageDigest = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// Binding is a resolved procedure binding of a step: the job-owned Secret with the granted keys, projected as files
// under /bindings/<Name>/, and the environment its format derives from them; the granted file groups, each a read-only
// directory of items of the job-owned Secret and ConfigMap; a token of the step's own account for one audience, the
// file token of TokenPath; and the claim with a frozen copy of the subject's, read-only at VolumePath.
type Binding struct {
	Name   string
	Secret string
	Keys   []string
	Env    map[string]string // variable -> key
	// ConfigMap is the job-owned copy of the granted ConfigMap items; Secret holds the secret ones beside Keys.
	ConfigMap  string
	Files      []BindingFiles
	Token      *TokenGrant
	TokenPath  string
	Volume     string
	VolumePath string
}

// BindingFiles is one granted file group: its directory and its files.
type BindingFiles struct {
	Group, Path string
	Items       []BindingFile
}

// BindingFile is one file of a group: its key in the job-owned Secret (FromSecret) or ConfigMap, its path and mode.
type BindingFile struct {
	Key, Path  string
	Mode       *int32
	FromSecret bool
}

// StepJob describes the native Job of a group of procedure steps before it exists: one Pod that claims the group's
// ticket, installs the program and then runs each step in its own init container, in order, sharing the run volume (or
// a prepare group's scratch volume) and the binding; the done container ends it. Kubernetes runs the init containers one
// after the other and stops at the first that fails.
type StepJob struct {
	Namespace, Name string
	Labels          map[string]string
	Owner           metav1.OwnerReference
	ServiceAccount  string
	// PlatformImage runs the claim, installs the program for the steps' images and ends the Pod; a repository@sha256
	// reference.
	PlatformImage string
	// PlanConfigMap holds each step's plan (PlanKey) and files (FileKey).
	PlanConfigMap   string
	Journal, Ticket string
	// RunVolumeClaim holds the steps' point, work and attempt directories; a prepare group has none and gets an empty,
	// small scratch volume for them, so it never sees the point.
	RunVolumeClaim string
	// Deadline is each step's: the Job's is the sum of its steps'.
	Deadline time.Duration
	Binding  *Binding
	Steps    []JobStep
	// RequiredNodes are the nodes the run's Pods must run on, if any: those that can attach the volume a step of the
	// run gets a frozen copy of, so that the run volume, provisioned where the run's first Pod lands, is there too.
	RequiredNodes *core.NodeSelector
	// Beside are the labels of the run's stream server's Pod, whose node the steps' Pod runs on: they meet in a
	// directory of the run volume through named pipes, which only Pods of one node share (internal/stream).
	Beside map[string]string
}

// JobStep is one frozen step of a StepJob: its init container (named after the step, such as capture-1), the image it
// runs in, its digest, its attempt directory, its resources and the files its runtime adds.
type JobStep struct {
	Container, RuntimeImage, StepDigest string
	Attempt                             string
	// Bound tells whether the step binds the Job's binding: only a step that binds mounts its credentials and their
	// environment.
	Bound     bool
	Resources core.ResourceRequirements
	// WritablePaths are the frozen step's own writable directories, each an empty directory of its container.
	WritablePaths []string
	// SeedFromImage are those of WritablePaths that start as a copy of what the step's image holds there: a seed
	// container of the step's image copies each into its empty directory before the step's container starts.
	SeedFromImage []string
	// Files are what the step's runtime adds to its image: the files of the step's plan, mounted read-only.
	Files *procedure.Files
	// User is the user the step's runtime names, which its container and seeds run as; 0 for the step user.
	User int64
	// Capabilities are the capabilities the step's runtime adds, to its container and seeds.
	Capabilities []string
}

// Digest is the group digest of the Job's steps, which its ticket authorizes.
func (s StepJob) Digest() string {
	digests := make([]string, 0, len(s.Steps))
	for _, st := range s.Steps {
		digests = append(digests, st.StepDigest)
	}
	return dispatch.GroupDigest(digests...)
}

// PlanKey is the key of a step's document in its group's plan ConfigMap.
func PlanKey(container string) string { return container + ".json" }

// FileKey is the key of a step's runtime file in its group's plan ConfigMap, beside the step documents.
func FileKey(container, name string) string { return container + ".file." + name }

func (s StepJob) check() error {
	for _, name := range []string{s.Namespace, s.Journal} {
		if len(validation.IsDNS1123Label(name)) != 0 {
			return fmt.Errorf("invalid namespace %q", name)
		}
	}
	for _, name := range []string{s.Name, s.ServiceAccount, s.PlanConfigMap, s.Ticket} {
		if len(validation.IsDNS1123Subdomain(name)) != 0 {
			return fmt.Errorf("invalid object name %q", name)
		}
	}
	if s.RunVolumeClaim != "" && len(validation.IsDNS1123Subdomain(s.RunVolumeClaim)) != 0 {
		return fmt.Errorf("invalid object name %q", s.RunVolumeClaim)
	}
	if !imageDigest.MatchString(s.PlatformImage) {
		return errors.New("step Job needs a digest-pinned platform image")
	}
	if len(s.Steps) == 0 || len(s.Steps) > dispatch.MaxSteps {
		return fmt.Errorf("a step Job runs between 1 and %d steps", dispatch.MaxSteps)
	}
	containers := map[string]bool{}
	for _, st := range s.Steps {
		if len(validation.IsDNS1123Label(st.Container)) != 0 || containers[st.Container] || st.Container == dispatch.ClaimContainer ||
			st.Container == dispatch.InstallContainer || st.Container == dispatch.DoneContainer {
			return fmt.Errorf("invalid step container %q", st.Container)
		}
		containers[st.Container] = true
		if !imageDigest.MatchString(st.RuntimeImage) || !digestPattern.MatchString(st.StepDigest) {
			return errors.New("step Job needs digest-pinned images and step digests")
		}
		if a := st.Attempt; a == "" || strings.Contains(a, "/") || path.Clean(a) != a || a == "." || a == ".." {
			return errors.New("invalid attempt directory")
		}
	}
	if s.Deadline < time.Second || s.Owner.UID == "" {
		return errors.New("step Job needs a deadline and an owning run")
	}
	if bound := slices.ContainsFunc(s.Steps, func(st JobStep) bool { return st.Bound }); bound != (s.Binding != nil) {
		return errors.New("a step Job's binding is that of the steps that bind, and only theirs")
	}
	if b := s.Binding; b != nil {
		if !bindName.MatchString(b.Name) || (b.Secret != "" && len(validation.IsDNS1123Subdomain(b.Secret)) != 0) ||
			(b.ConfigMap != "" && len(validation.IsDNS1123Subdomain(b.ConfigMap)) != 0) || (b.Volume != "" && len(validation.IsDNS1123Subdomain(b.Volume)) != 0) {
			return errors.New("invalid step binding")
		}
		if len(b.Keys) == 0 && len(b.Files) == 0 && b.Token == nil && b.Volume == "" {
			return errors.New("a step binding gives the step something")
		}
		if len(b.Keys) > 0 && b.Secret == "" {
			return errors.New("granted keys need the binding's Secret")
		}
		if err := (Format{Env: b.Env}).Check(Granted{Keys: b.Keys}); err != nil {
			return err
		}
		if b.Token != nil && (b.Token.Audience == "" || b.Token.ExpirationSeconds < 600) {
			return errors.New("a granted token names its audience and lives at least 10 minutes")
		}
	}
	return nil
}

var (
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// bindName is a procedure's binding name, used as the binding's directory under /bindings.
	bindName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,62}$`)
)

// Build returns the suspended Job. Only the first init container holds a token, and only to claim its ticket; the
// steps run without any Kubernetes identity.
func (s StepJob) Build() (*batch.Job, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	yes, no := true, false
	user := StepUser
	deadline := int64(s.Deadline/time.Second) * int64(len(s.Steps))
	expiry := int64(600)
	backoff := int32(0)
	restricted := restrictedContainer()
	volumes := []core.Volume{
		{Name: "token", VolumeSource: core.VolumeSource{Projected: &core.ProjectedVolumeSource{Sources: []core.VolumeProjection{
			{ServiceAccountToken: &core.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: &expiry}},
			{ConfigMap: &core.ConfigMapProjection{LocalObjectReference: core.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []core.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}},
			{DownwardAPI: &core.DownwardAPIProjection{Items: []core.DownwardAPIVolumeFile{{Path: "namespace", FieldRef: &core.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}}},
		}}}},
		{Name: "tools", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
		{Name: "tmp", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
		s.runVolume(),
	}
	shared := []core.VolumeMount{
		{Name: "tools", MountPath: toolsPath, ReadOnly: true},
		{Name: "tmp", MountPath: "/tmp"},
		{Name: "run", MountPath: "/point", SubPath: "point"},
		{Name: "run", MountPath: "/work", SubPath: "work"},
	}
	if s.RunVolumeClaim != "" {
		// where a step asks the run's stream server for its artifact's stream
		shared = append(shared, core.VolumeMount{Name: "run", MountPath: api.StreamDir, SubPath: streamSubPath})
	}
	// the binding's mounts and environment, which only the steps that bind receive
	var bound []core.VolumeMount
	var env []core.EnvVar
	if b := s.Binding; b != nil {
		items := make([]core.KeyToPath, 0, len(b.Keys))
		for _, k := range slices.Sorted(slices.Values(b.Keys)) {
			items = append(items, core.KeyToPath{Key: k, Path: k})
		}
		if len(items) > 0 {
			volumes = append(volumes, core.Volume{Name: "binding", VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: b.Secret, Items: items, Optional: &no}}})
			bound = append(bound, core.VolumeMount{Name: "binding", MountPath: path.Join(bindingsPath, b.Name), ReadOnly: true})
		}
		for _, name := range slices.Sorted(maps.Keys(b.Env)) {
			env = append(env, core.EnvVar{Name: name, ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{
				LocalObjectReference: core.LocalObjectReference{Name: b.Secret}, Key: b.Env[name], Optional: &no,
			}}})
		}
		for i, group := range b.Files {
			volume := fmt.Sprintf("binding-files-%d", i)
			volumes = append(volumes, core.Volume{Name: volume, VolumeSource: core.VolumeSource{Projected: filesProjection(b, group)}})
			bound = append(bound, core.VolumeMount{Name: volume, MountPath: group.Path, ReadOnly: true})
		}
		if t := b.Token; t != nil {
			expiry := t.ExpirationSeconds
			volumes = append(volumes, core.Volume{Name: "binding-token", VolumeSource: core.VolumeSource{Projected: &core.ProjectedVolumeSource{Sources: []core.VolumeProjection{
				{ServiceAccountToken: &core.ServiceAccountTokenProjection{Audience: t.Audience, ExpirationSeconds: &expiry, Path: "token"}},
			}}}})
			bound = append(bound, core.VolumeMount{Name: "binding-token", MountPath: b.TokenPath, ReadOnly: true})
		}
		if b.Volume != "" {
			volumes = append(volumes, core.Volume{Name: "binding-volume", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: b.Volume, ReadOnly: true}}})
			bound = append(bound, core.VolumeMount{Name: "binding-volume", MountPath: b.VolumePath, ReadOnly: true})
		}
	}
	inits := []core.Container{
		{
			Name: dispatch.ClaimContainer, Image: s.PlatformImage, Command: []string{"/yoink"},
			Args:            []string{"procedure-claim", "--journal", s.Journal, "--ticket", s.Ticket, "--digest", s.Digest()},
			SecurityContext: restricted, Resources: CheckResources,
			// a refused claim's reason, its error's line, reaches the step's attempt through the termination message
			TerminationMessagePolicy: core.TerminationMessageFallbackToLogsOnError,
			VolumeMounts:             []core.VolumeMount{{Name: "token", MountPath: tokenPath, ReadOnly: true}},
		},
		{
			Name: dispatch.InstallContainer, Image: s.PlatformImage, Command: []string{"/yoink"}, Args: []string{"install", toolsPath + "/yoink"},
			SecurityContext: restricted, Resources: installResources, TerminationMessagePolicy: core.TerminationMessageFallbackToLogsOnError,
			VolumeMounts: []core.VolumeMount{{Name: "tools", MountPath: toolsPath}},
		},
	}
	for i, st := range s.Steps {
		plan := fmt.Sprintf("plan-%d", i)
		volumes = append(volumes, core.Volume{Name: plan, VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{
			LocalObjectReference: core.LocalObjectReference{Name: s.PlanConfigMap}, Items: []core.KeyToPath{{Key: PlanKey(st.Container), Path: planFile}},
		}}})
		mounts := slices.Clone(shared)
		var stepEnv []core.EnvVar
		if st.Bound {
			mounts, stepEnv = append(mounts, bound...), slices.Clone(env)
		}
		mounts = append(mounts,
			core.VolumeMount{Name: plan, MountPath: planPath, ReadOnly: true},
			core.VolumeMount{Name: "run", MountPath: api.AttemptDir, SubPath: "attempts/" + st.Attempt})
		for k, p := range st.WritablePaths {
			volume := fmt.Sprintf("writable-%d-%d", i, k)
			volumes = append(volumes, core.Volume{Name: volume, VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}})
			mounts = append(mounts, core.VolumeMount{Name: volume, MountPath: p})
			if slices.Contains(st.SeedFromImage, p) {
				inits = append(inits, core.Container{
					Name: dispatch.SeedContainer(st.Container, k), Image: st.RuntimeImage, Command: []string{toolsPath + "/yoink"},
					Args: []string{"seed-path", p, SeedDir}, SecurityContext: ContainerSecurity(st.User, st.Capabilities), Resources: installResources,
					VolumeMounts: []core.VolumeMount{{Name: "tools", MountPath: toolsPath, ReadOnly: true}, {Name: volume, MountPath: SeedDir}},
				})
			}
		}
		if f := st.Files; f != nil {
			mode := int32(0o555)
			items := make([]core.KeyToPath, 0, len(f.Items))
			for _, name := range slices.Sorted(maps.Keys(f.Items)) {
				items = append(items, core.KeyToPath{Key: FileKey(st.Container, name), Path: name})
			}
			volume := fmt.Sprintf("files-%d", i)
			volumes = append(volumes, core.Volume{Name: volume, VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{
				LocalObjectReference: core.LocalObjectReference{Name: s.PlanConfigMap}, Items: items, DefaultMode: &mode,
			}}})
			mounts = append(mounts, core.VolumeMount{Name: volume, MountPath: f.MountPath, ReadOnly: true})
		}
		inits = append(inits, core.Container{
			Name: st.Container, Image: st.RuntimeImage, Command: []string{toolsPath + "/yoink"},
			Args: []string{"procedure-step", "--digest", st.StepDigest}, Env: stepEnv, VolumeMounts: mounts,
			SecurityContext: ContainerSecurity(st.User, st.Capabilities), Resources: st.Resources,
			TerminationMessagePath: core.TerminationMessagePathDefault, TerminationMessagePolicy: core.TerminationMessageReadFile,
		})
	}
	labels := accountLabels(s.Labels, s.ServiceAccount)
	return &batch.Job{
		TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: s.Namespace, Name: s.Name, Labels: labels, OwnerReferences: []metav1.OwnerReference{s.Owner},
		},
		Spec: batch.JobSpec{
			Suspend: &yes, BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline,
			Template: core.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(labels)},
				Spec: core.PodSpec{
					RestartPolicy: core.RestartPolicyNever, ServiceAccountName: s.ServiceAccount, AutomountServiceAccountToken: &no,
					EnableServiceLinks: &no, Affinity: besideServer(requireNodes(s.RequiredNodes), s.Beside),
					SecurityContext: &core.PodSecurityContext{
						RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user, FSGroup: &user,
						SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: inits,
					// the steps ran in the init containers; this one only ends the Pod, and its requests count beside
					// the largest step's, not the sum of the steps'
					Containers: []core.Container{{
						Name: dispatch.DoneContainer, Image: s.PlatformImage, Command: []string{"/yoink"}, Args: []string{"procedure-done"},
						SecurityContext: restricted, Resources: CheckResources,
					}},
					Volumes: volumes,
				},
			},
		},
	}, nil
}

// scratchLimit bounds the scratch volume of a step without a run volume: a prepare step's key material.
// installResources bound a step's install init container: the copy of the platform's program into its tool image.
// Writing the file fills the page cache, which counts against the container's memory, so the limit must exceed the
// program's size with room to grow.
var installResources = core.ResourceRequirements{
	Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("10m"), core.ResourceMemory: resource.MustParse("64Mi")},
	Limits:   core.ResourceList{core.ResourceMemory: resource.MustParse("256Mi")},
}

var scratchLimit = resource.MustParse("16Mi")

// runVolume is the volume of the step's point, work and attempt directories: the run volume, or a scratch volume.
func (s StepJob) runVolume() core.Volume {
	if s.RunVolumeClaim == "" {
		return core.Volume{Name: "run", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{Medium: core.StorageMediumMemory, SizeLimit: &scratchLimit}}}
	}
	return core.Volume{Name: "run", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: s.RunVolumeClaim}}}
}

// filesProjection is a file group's volume: its items of the job-owned Secret and ConfigMap at their paths, readable by
// the step's group (0440) unless an item says otherwise.
func filesProjection(b *Binding, group BindingFiles) *core.ProjectedVolumeSource {
	no := false
	mode := int32(0o440)
	var secretItems, configItems []core.KeyToPath
	for _, f := range group.Items {
		item := core.KeyToPath{Key: f.Key, Path: f.Path, Mode: f.Mode}
		if f.FromSecret {
			secretItems = append(secretItems, item)
		} else {
			configItems = append(configItems, item)
		}
	}
	p := &core.ProjectedVolumeSource{DefaultMode: &mode}
	if len(secretItems) > 0 {
		p.Sources = append(p.Sources, core.VolumeProjection{Secret: &core.SecretProjection{LocalObjectReference: core.LocalObjectReference{Name: b.Secret}, Items: secretItems, Optional: &no}})
	}
	if len(configItems) > 0 {
		p.Sources = append(p.Sources, core.VolumeProjection{ConfigMap: &core.ConfigMapProjection{LocalObjectReference: core.LocalObjectReference{Name: b.ConfigMap}, Items: configItems, Optional: &no}})
	}
	return p
}

// SealAccount is the per-namespace identity of seal Jobs, the only account the broker lets write procedure points.
const SealAccount = "yoink-seal"

// brokerToken is where platform Jobs find their token for the broker's audience, as legacy workers do.
const brokerToken = "/var/run/secrets/backup-broker"

// AccountLabel is the Pod label that names the reserved account a Pod of the coordinator runs as. Network policies that
// cannot select a Pod by its ServiceAccount (AdminNetworkPolicy, NetworkPolicy) select it by this label, which the
// admission policy yoink-coordinator-identities reserves to Pods of that account.
const AccountLabel = "app.kubernetes.io/name"

// accountLabels are labels with AccountLabel set to account, whatever they held.
func accountLabels(labels map[string]string, account string) map[string]string {
	out := maps.Clone(labels)
	if out == nil {
		out = map[string]string{}
	}
	out[AccountLabel] = account
	return out
}

// platformJob is a Job that runs the platform's program alone in a DataSet's namespace, with a token for the broker
// only: the seal that writes a point, and the fetch that restores one.
type platformJob struct {
	Namespace, Name         string
	Labels                  map[string]string
	Owner                   metav1.OwnerReference
	Image, Account, Process string
	Args                    []string
	Mounts                  []core.VolumeMount
	Volumes                 []core.Volume
	Deadline                time.Duration
	// Resources bound its container; TransferResources when unset
	Resources *core.ResourceRequirements
	// Server, when set, is a stream server that runs once the process succeeded, in a container of the Pod named
	// after its first argument (the process then runs as an init container), with the same token and mounts and
	// ServerMounts beside them, until the coordinator removes the Job.
	Server       []string
	ServerName   string
	ServerMounts []core.VolumeMount
}

func (p platformJob) build() (*batch.Job, error) {
	if !imageDigest.MatchString(p.Image) || p.Deadline < time.Second || p.Owner.UID == "" {
		return nil, errors.New("a platform Job needs a pinned image, a deadline and an owning run")
	}
	yes, no := true, false
	user := StepUser
	deadline := int64(p.Deadline / time.Second)
	expiry := int64(3600)
	backoff := int32(0)
	volumes := append([]core.Volume{{Name: "token", VolumeSource: core.VolumeSource{Projected: &core.ProjectedVolumeSource{Sources: []core.VolumeProjection{
		{ServiceAccountToken: &core.ServiceAccountTokenProjection{Audience: "backup-broker", ExpirationSeconds: &expiry, Path: "token"}},
	}}}}}, p.Volumes...)
	mounts := append([]core.VolumeMount{{Name: "token", MountPath: brokerToken, ReadOnly: true}}, p.Mounts...)
	resources := TransferResources
	if p.Resources != nil {
		resources = *p.Resources
	}
	process := core.Container{
		Name: p.Process, Image: p.Image, Command: []string{"/yoink"}, Args: p.Args,
		SecurityContext:        restrictedContainer(),
		Resources:              resources,
		VolumeMounts:           mounts,
		TerminationMessagePath: core.TerminationMessagePathDefault, TerminationMessagePolicy: core.TerminationMessageReadFile,
	}
	var inits []core.Container
	containers := []core.Container{process}
	if p.Server != nil {
		inits = containers
		containers = []core.Container{{
			Name: p.ServerName, Image: p.Image, Command: []string{"/yoink"}, Args: p.Server,
			SecurityContext: restrictedContainer(), Resources: resources, VolumeMounts: append(slices.Clone(mounts), p.ServerMounts...),
			TerminationMessagePath: core.TerminationMessagePathDefault, TerminationMessagePolicy: core.TerminationMessageReadFile,
		}}
	}
	return &batch.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name, Labels: accountLabels(p.Labels, p.Account), OwnerReferences: []metav1.OwnerReference{p.Owner}},
		Spec: batch.JobSpec{
			BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline,
			Template: core.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: accountLabels(p.Labels, p.Account)},
				Spec: core.PodSpec{
					RestartPolicy: core.RestartPolicyNever, ServiceAccountName: p.Account, AutomountServiceAccountToken: &no, EnableServiceLinks: &no,
					SecurityContext: &core.PodSecurityContext{
						RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user, FSGroup: &user,
						SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: inits,
					Containers:     containers,
					Volumes:        volumes,
				},
			},
		},
	}, nil
}

// The sizes of the containers the coordinator starts in a DataSet's namespace. Each requests CPU and memory and limits
// memory: a namespace whose ResourceQuota bounds limits.memory admits no Pod without that limit. None limits CPU, which
// throttles a container even when its node has CPU to spare; where a namespace's quota bounds limits.cpu, a step's
// declared resources, the coordinator's --transfer-cpu or the namespace's LimitRange gives each container one.
var (
	// DefaultStepResources size a procedure step's runtime container (a capture, restore or verify command).
	DefaultStepResources = core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("100m"), core.ResourceMemory: resource.MustParse("256Mi")},
		Limits:   core.ResourceList{core.ResourceMemory: resource.MustParse("2Gi")},
	}
	// TransferResources size the platform's seal, stream and fetch workers, which stream a point between the run
	// volume and the broker, unless the coordinator names others (Runner.TransferResources): each holds its point's chunk
	// index, so a data set of many chunks needs more memory, and a restore stream's server spends about 10 ms of CPU on
	// each MB it serves, so a CPU limit would bound the stream's rate to about 100 MB/s for each CPU.
	TransferResources = core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("100m"), core.ResourceMemory: resource.MustParse("128Mi")},
		Limits:   core.ResourceList{core.ResourceMemory: resource.MustParse("512Mi")},
	}
	// CheckResources size the platform's small init containers: a step's claim and a target's isolation check.
	CheckResources = core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("10m"), core.ResourceMemory: resource.MustParse("32Mi")},
		Limits:   core.ResourceList{core.ResourceMemory: resource.MustParse("64Mi")},
	}
	// ServiceResources size a Restore's private target service (a ClusterRecoveryService's or RecoveryService's server).
	ServiceResources = core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("100m"), core.ResourceMemory: resource.MustParse("256Mi")},
		Limits:   core.ResourceList{core.ResourceMemory: resource.MustParse("2Gi")},
	}
)

// restrictedContainer is the security context of every container the coordinator starts: no privilege, a read-only root
// and no capability.
func restrictedContainer() *core.SecurityContext { return ContainerSecurity(0, nil) }

// ContainerSecurity is the security context of every container the platform starts: no privilege escalation, a
// read-only root file system, no root and every capability dropped; with the user a step's runtime names (0: the
// Pod's step user) and the capabilities a runtime adds back (NET_BIND_SERVICE alone). Every test that runs a
// procedure's container outside a cluster runs it with this context (the offline replay's engine), so an image that
// cannot run under it fails there first.
func ContainerSecurity(user int64, capabilities []string) *core.SecurityContext {
	yes, no := true, false
	c := &core.SecurityContext{
		AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes, RunAsNonRoot: &yes,
		Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}},
	}
	if user != 0 {
		c.RunAsUser = &user
	}
	for _, name := range capabilities {
		c.Capabilities.Add = append(c.Capabilities.Add, core.Capability(name))
	}
	return c
}

func runVolume(claim string, readOnly bool) core.Volume {
	return core.Volume{Name: "run", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: readOnly}}}
}

// SealJob describes the Job that seals a captured point, with the run volume's point read-only.
type SealJob struct {
	Namespace, Name       string
	Labels                map[string]string
	Owner                 metav1.OwnerReference
	PlatformImage, Broker string
	DataSet, Backup       string
	Tier                  string
	Interval              time.Duration
	SealConfigMap         string
	RunVolumeClaim        string
	Deadline              time.Duration
	// Resources bound the seal's container; TransferResources when nil
	Resources *core.ResourceRequirements
}

// Build returns the seal Job.
func (s SealJob) Build() (*batch.Job, error) {
	if s.Broker == "" || s.Backup == "" {
		return nil, errors.New("a seal Job needs the broker and its Backup")
	}
	args := []string{"worker", "seal", "--data-set", s.DataSet, "--tier", s.Tier, "--interval", s.Interval.String(),
		"--backup", s.Backup, "--broker", s.Broker, "--point", "/point", "--seal", api.SealDir, "--records", api.StreamRecordDir}
	return platformJob{
		Namespace: s.Namespace, Name: s.Name, Labels: s.Labels, Owner: s.Owner, Image: s.PlatformImage, Account: SealAccount, Process: "seal",
		Args: args,
		Mounts: []core.VolumeMount{{Name: "seal", MountPath: api.SealDir, ReadOnly: true}, {Name: "run", MountPath: "/point", SubPath: "point", ReadOnly: true},
			{Name: "run", MountPath: api.StreamRecordDir, SubPath: streamRecordSubPath, ReadOnly: true}},
		Resources: s.Resources,
		Volumes: []core.Volume{
			{Name: "seal", VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: s.SealConfigMap}}}},
			runVolume(s.RunVolumeClaim, true),
		},
		Deadline: s.Deadline,
	}.build()
}

// FetchJob describes the Job that fetches a sealed point for a Restore: its init container writes the files a capture
// step wrote into /point itself onto the Restore's run volume, and its container then serves the point's artifacts to
// the Restore's steps (worker.ServeRestore).
type FetchJob struct {
	Namespace, Name       string
	Labels                map[string]string
	Owner                 metav1.OwnerReference
	PlatformImage, Broker string
	DataSet, Point        string
	// Site is the site whose copy of the point the fetch and its server read, where the Restore's schedule names one.
	Site           string
	RunVolumeClaim string
	Deadline       time.Duration
	// VerifyArtifacts has the fetch read and check every chunk of the point's artifacts before its steps start, for a
	// Restore that writes a store people use.
	VerifyArtifacts bool
	// Resources bound the fetch's and its server's containers; TransferResources when nil
	Resources *core.ResourceRequirements
}

// Build returns the fetch Job.
func (f FetchJob) Build() (*batch.Job, error) {
	if f.Broker == "" || !digestPattern.MatchString(f.Point) {
		return nil, errors.New("a fetch Job needs the broker and a point")
	}
	args := []string{"worker", "fetch", "--data-set", f.DataSet, "--broker", f.Broker,
		"--recovery-point", f.Point, "--point", "/point", "--fetch-out", api.FetchDir}
	if f.VerifyArtifacts {
		args = append(args, "--verify-artifacts")
	}
	// the point's artifacts stream to the steps from the repository, never from the run volume
	server := []string{"worker", "serve", "--data-set", f.DataSet, "--broker", f.Broker, "--recovery-point", f.Point, "--streams", api.StreamDir}
	if f.Site != "" {
		args, server = append(args, "--site", f.Site), append(server, "--site", f.Site)
	}
	return platformJob{
		Namespace: f.Namespace, Name: f.Name, Labels: f.Labels, Owner: f.Owner, Image: f.PlatformImage, Account: FetchAccount, Process: "fetch",
		Args:       args,
		Mounts:     []core.VolumeMount{{Name: "run", MountPath: "/point", SubPath: "point"}, {Name: "run", MountPath: api.FetchDir, SubPath: "fetch"}},
		Volumes:    []core.Volume{runVolume(f.RunVolumeClaim, false)},
		Server:     server,
		ServerName: "serve", ServerMounts: []core.VolumeMount{{Name: "run", MountPath: api.StreamDir, SubPath: streamSubPath}},
		Deadline: f.Deadline, Resources: f.Resources,
	}.build()
}

// besideServer adds to an affinity that the Pod runs on the node of the Pod with these labels, the run's stream server.
func besideServer(a *core.Affinity, labels map[string]string) *core.Affinity {
	if len(labels) == 0 {
		return a
	}
	if a == nil {
		a = &core.Affinity{}
	}
	a.PodAffinity = &core.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []core.PodAffinityTerm{{
		LabelSelector: &metav1.LabelSelector{MatchLabels: maps.Clone(labels)}, TopologyKey: core.LabelHostname,
	}}}
	return a
}

// The run volume's directories of a run's streams: where its steps and its stream server meet, and where a capture's
// stream server keeps its records for the seal, which no step mounts.
const (
	streamSubPath       = "streams"
	streamRecordSubPath = "stream-records"
)

// StreamJob describes the Job of a capture's stream server, which stores each capture step's standard output while the
// step writes it (worker.ServeCapture) and runs until the coordinator removes it once the capture ended.
type StreamJob struct {
	Namespace, Name       string
	Labels                map[string]string
	Owner                 metav1.OwnerReference
	PlatformImage, Broker string
	DataSet, Backup       string
	Compression           []byte
	RunVolumeClaim        string
	Deadline              time.Duration
	// RequiredNodes are the nodes the run's Pods must run on, if any (StepJob.RequiredNodes).
	RequiredNodes *core.NodeSelector
	// AvoidNodes are the nodes the server moved off, where it may not run again (server_placement.go).
	AvoidNodes []string
	// Resources bound the server's container; TransferResources when nil
	Resources *core.ResourceRequirements
}

// Build returns the stream server's Job.
func (s StreamJob) Build() (*batch.Job, error) {
	if s.Broker == "" || s.Backup == "" || len(s.Compression) == 0 {
		return nil, errors.New("a stream Job needs the broker, its Backup and its compression")
	}
	job, err := platformJob{
		Namespace: s.Namespace, Name: s.Name, Labels: s.Labels, Owner: s.Owner, Image: s.PlatformImage, Account: SealAccount, Process: "stream",
		Args: []string{"worker", "stream", "--data-set", s.DataSet, "--backup", s.Backup, "--broker", s.Broker,
			"--streams", api.StreamDir, "--records", api.StreamRecordDir, "--compression", string(s.Compression)},
		Mounts: []core.VolumeMount{{Name: "run", MountPath: api.StreamDir, SubPath: streamSubPath},
			{Name: "run", MountPath: api.StreamRecordDir, SubPath: streamRecordSubPath}},
		Volumes:  []core.Volume{runVolume(s.RunVolumeClaim, false)},
		Deadline: s.Deadline, Resources: s.Resources,
	}.build()
	if err != nil {
		return nil, err
	}
	job.Spec.Template.Spec.Affinity = requireNodes(avoidNodes(s.RequiredNodes, s.AvoidNodes))
	return job, nil
}

// requireNodes is an affinity that requires these nodes, or none.
func requireNodes(nodes *core.NodeSelector) *core.Affinity {
	if nodes == nil {
		return nil
	}
	return &core.Affinity{NodeAffinity: &core.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: nodes.DeepCopy()}}
}

// terminalJobCondition returns the controller's recorded outcome once the Job has ended.
func terminalJobCondition(job *batch.Job) *batch.JobCondition {
	for i := range job.Status.Conditions {
		c := &job.Status.Conditions[i]
		if c.Status == core.ConditionTrue && (c.Type == batch.JobComplete || c.Type == batch.JobFailed) {
			return c
		}
	}
	return nil
}

// jobEnded reports whether a Job ended, and whether it succeeded.
func jobEnded(job *batch.Job) (done, ok bool) {
	condition := terminalJobCondition(job)
	return condition != nil, condition != nil && condition.Type == batch.JobComplete
}
