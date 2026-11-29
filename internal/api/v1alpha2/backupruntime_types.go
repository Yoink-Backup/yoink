package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// BackupRuntime is a part of the BackupRuntime schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=backupruntimes,singular=backupruntime
type BackupRuntime struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupRuntimeSpec `json:"spec"`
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

// ---
// ClusterBackupRuntime is a part of the ClusterBackupRuntime schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=clusterbackupruntimes,singular=clusterbackupruntime
type ClusterBackupRuntime struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupRuntimeSpec `json:"spec"`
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
// +kubebuilder:validation:XValidation:rule=`!has(self.replaces) || self.replaces.all(r, r.digest != self.image.digest)`,message=`A runtime cannot replace its own image.`
type BackupRuntimeSpec struct {
	// Files this runtime adds to its steps, declared inline (a procedure's scripts, say): the step's container
	// mounts them read-only and executable in the directory mountPath, and the step runs only when they are mounted
	// exactly as the step froze them. They hold at most 256 KiB together.
	// +optional
	Files *BackupRuntimeFiles `json:"files,omitempty"`
	// +required
	Image BackupRuntimeImage `json:"image"`
	// The PATH a step's command is found on and runs with, which replaces the image's own: list the image's
	// directories and the tools' (/opt/python/bin, say) in the order to search. Absent, the image's PATH applies.
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Path []BackupRuntimePathItem `json:"path,omitempty"`
	// Earlier images of this runtime that are replaced, such as one whose tools had a defect found later: every step
	// of a point frozen with one runs this runtime's image instead, and records it.
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=digest
	// +optional
	Replaces []BackupRuntimeReplace `json:"replaces,omitempty"`
	// Directories of other images this runtime adds to its steps, such as an interpreter from its project's own
	// image beside the target's upstream image: before a step starts, the platform's program copies each tool's
	// directory `from` out of the tool's image into an empty directory, which the step's container mounts read-only
	// at `mountPath`. The copy runs on the image's C library and system libraries, so a tool works only when its
	// image is built on the same libc and distribution release as this runtime's image (python:<version>-slim-trixie
	// beside an image of Debian trixie, say); pin both by digest and move them together. A runtime that replaces an
	// earlier image brings its tools to that image's points.
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=name
	// +optional
	Tools []BackupRuntimeTool `json:"tools,omitempty"`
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
// BackupRuntimePathItem is a part of the BackupRuntime schema.
// +kubebuilder:validation:Pattern=`^(/(\.[-_A-Za-z0-9][-._A-Za-z0-9]*|\.\.[-._A-Za-z0-9]+|[-_A-Za-z0-9][-._A-Za-z0-9]*))+$`
// +kubebuilder:validation:MaxLength=512
type BackupRuntimePathItem string

// ---
// BackupRuntimeReplace is a part of the BackupRuntime schema.
type BackupRuntimeReplace struct {
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=71
	// +required
	Digest string `json:"digest,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Reason string `json:"reason,omitempty"`
}

// ---
// BackupRuntimeTool is a part of the BackupRuntime schema.
type BackupRuntimeTool struct {
	// The absolute directory of the tool's image to copy, such as /usr/local.
	// +kubebuilder:validation:Pattern=`^(/(\.[-_A-Za-z0-9][-._A-Za-z0-9]*|\.\.[-._A-Za-z0-9]+|[-_A-Za-z0-9][-._A-Za-z0-9]*))+$`
	// +kubebuilder:validation:MaxLength=512
	// +required
	From string `json:"from,omitempty"`
	// +required
	Image BackupRuntimeImage `json:"image"`
	// The absolute directory of the step's container the copy is mounted at, read-only.
	// +kubebuilder:validation:Pattern=`^(/(\.[-_A-Za-z0-9][-._A-Za-z0-9]*|\.\.[-._A-Za-z0-9]+|[-_A-Za-z0-9][-._A-Za-z0-9]*))+$`
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule=`!['/point', '/work', '/tmp', '/tools', '/yoink', '/run/yoink', '/bindings'].exists(r, self == r || self.startsWith(r + '/'))`,message=`A mount path is a directory of its own, outside the step runner's directories.`
	// +required
	MountPath string `json:"mountPath,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=32
	// +required
	Name string `json:"name,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupRuntime{}, &BackupRuntimeList{}, &ClusterBackupRuntime{}, &ClusterBackupRuntimeList{})
}
