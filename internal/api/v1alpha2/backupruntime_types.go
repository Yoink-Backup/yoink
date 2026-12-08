package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// The image a procedure's steps run in, pinned by digest, with the files, user and capabilities it adds to them and
// the earlier images it replaces. A BackupProcedure of the same namespace names it; a ClusterBackupRuntime serves
// every namespace.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=backupruntimes,singular=backupruntime
// +kubebuilder:metadata:annotations="backup.yoink-backup.org/condition-types=ReplacementsVerified"
// +kubebuilder:subresource:status
type BackupRuntime struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The runtime: its image pinned by digest, the files, user and capabilities it adds to the steps, and the earlier
	// images it replaces.
	// +required
	Spec BackupRuntimeSpec `json:"spec"`
	// What the coordinator found of its replacements (spec.replaces).
	// +optional
	Status ReplacementStatus `json:"status,omitempty"`
}

// BackupRuntimeList is a list of BackupRuntime objects.
//
// +kubebuilder:object:root=true
type BackupRuntimeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []BackupRuntime `json:"items"`
}

// A BackupRuntime that every namespace's procedures may name.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=clusterbackupruntimes,singular=clusterbackupruntime
// +kubebuilder:metadata:annotations="backup.yoink-backup.org/condition-types=ReplacementsVerified"
// +kubebuilder:subresource:status
type ClusterBackupRuntime struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The runtime: its image pinned by digest, the files, user and capabilities it adds to the steps, and the earlier
	// images it replaces.
	// +required
	Spec BackupRuntimeSpec `json:"spec"`
	// What the coordinator found of its replacements (spec.replaces).
	// +optional
	Status ReplacementStatus `json:"status,omitempty"`
}

// ClusterBackupRuntimeList is a list of ClusterBackupRuntime objects.
//
// +kubebuilder:object:root=true
type ClusterBackupRuntimeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []ClusterBackupRuntime `json:"items"`
}

// ---
// BackupRuntimeSpec is a part of the BackupRuntime schema.
type BackupRuntimeSpec struct {
	// Files this runtime adds to its steps, declared inline (a procedure's scripts, say): the step's container
	// mounts them read-only and executable in the directory mountPath, and the step runs only when they are mounted
	// exactly as the step froze them. They hold at most 256 KiB together.
	// +optional
	Files *BackupRuntimeFiles `json:"files,omitempty"`
	// The runtime's image: its digest, platform and the sources it is pulled from.
	// +required
	Image BackupRuntimeImage `json:"image"`
	// The user the image runs its program as, for an upstream image that keeps its program to its own user (its
	// installation directory that user's alone): every container of the runtime's steps, their seeds included, runs as
	// this user, in the step group that owns the run volume. Unset, they run as the platform's step user.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=2147483647
	// +optional
	User *int64 `json:"user,omitempty"`
	// The capabilities the image's program needs added to its container, which otherwise drops every capability: an
	// upstream program that carries a capability as a file capability (kube-apiserver's cap_net_bind_service) cannot
	// execute without it. Only NET_BIND_SERVICE, the one capability a restricted Pod may add. Every container of the
	// runtime's steps and recovery services adds them.
	// +kubebuilder:validation:MaxItems=1
	// +listType=set
	// +optional
	Capabilities []RuntimeCapability `json:"capabilities,omitempty"`
	// Earlier images of this runtime that are replaced, such as one whose tools had a defect found later: every step
	// of a point frozen with one runs this runtime's image instead, and records it. Naming its own image, the runtime
	// replaces its earlier declarations of that image (other files or path): a point frozen with one runs this
	// declaration.
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=digest
	// +optional
	Replaces []BackupRuntimeReplace `json:"replaces,omitempty"`
}

// Files this runtime adds to its steps, declared inline (a procedure's scripts, say): the step's container
// mounts them read-only and executable in the directory mountPath, and the step runs only when they are mounted
// exactly as the step froze them. They hold at most 256 KiB together.
type BackupRuntimeFiles struct {
	// Each file's name and content.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=64
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.matches('^[A-Za-z0-9_-][A-Za-z0-9._-]*$') && size(k) <= 253)`,message=`A file's name is a plain file name.`
	// +required
	Items map[string]BackupRuntimeFilesItemsValue `json:"items,omitempty"`
	// The absolute directory of the step's container the copy is mounted at, read-only.
	// +kubebuilder:validation:Pattern=`^(/(\.[-_A-Za-z0-9][-._A-Za-z0-9]*|\.\.[-._A-Za-z0-9]+|[-_A-Za-z0-9][-._A-Za-z0-9]*))+$`
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule=`!['/point', '/work', '/tmp', '/tools', '/yoink', '/run/yoink', '/bindings'].exists(r, self == r || self.startsWith(r + '/'))`,message=`A mount path is a directory of its own, outside the step runner's directories.`
	// +required
	MountPath string `json:"mountPath,omitempty"`
}

// ---
// BackupRuntimeFilesItemsValue is a part of the BackupRuntime schema.
// +kubebuilder:validation:MaxLength=262144
type BackupRuntimeFilesItemsValue string

// ---
// BackupRuntimeImage is a part of the BackupRuntime schema.
type BackupRuntimeImage struct {
	// SHA-256 of the resolved platform-specific OCI manifest.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=71
	// +required
	Digest string `json:"digest,omitempty"`
	// Linux OS, architecture and optional variant of the pinned image.
	// +kubebuilder:validation:Pattern=`^linux/[a-z0-9]+(/[a-z0-9][a-z0-9._-]*)?$`
	// +kubebuilder:validation:MaxLength=64
	// +required
	Platform string `json:"platform,omitempty"`
	// Ordered sources of identical image bytes. Offline recovery uses the retained bundle.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +kubebuilder:validation:XValidation:rule=`self.exists_one(s, has(s.recoveryBundle))`,message=`Include the retained recovery bundle exactly once.`
	// +required
	Sources []BackupRuntimeImageSource `json:"sources,omitempty"`
}

// ---
// BackupRuntimeImageSource is a part of the BackupRuntime schema.
// +kubebuilder:validation:XValidation:rule=`has(self.registry) != has(self.recoveryBundle)`,message=`Each source must identify one registry repository or the recovery bundle.`
type BackupRuntimeImageSource struct {
	// The image comes from the recovery bundle the coordinator keeps, not from a registry.
	// +kubebuilder:validation:Enum=true
	// +optional
	RecoveryBundle bool `json:"recoveryBundle,omitempty"`
	// Registry host (and optional port) and repository path. The digest is set on the image.
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*|\[[a-f0-9:]+\])(:[0-9]+)?(/[a-z0-9]+(([.]|_{1,2}|-+)[a-z0-9]+)*)+$`
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Registry string `json:"registry,omitempty"`
}

// ---
// BackupRuntimeReplace is a part of the BackupRuntime schema.
type BackupRuntimeReplace struct {
	// The replaced image's digest.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=71
	// +required
	Digest string `json:"digest,omitempty"`
	// Why it is replaced, for people.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Reason string `json:"reason,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupRuntime{}, &BackupRuntimeList{}, &ClusterBackupRuntime{}, &ClusterBackupRuntimeList{})
}

// RuntimeCapability is a capability a runtime's containers add: NET_BIND_SERVICE alone.
// +kubebuilder:validation:Enum=NET_BIND_SERVICE
type RuntimeCapability string
