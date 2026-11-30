package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// ClusterBackupGrant is a part of the ClusterBackupGrant schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=clusterbackupgrants,singular=clusterbackupgrant
type ClusterBackupGrant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec ClusterBackupGrantSpec `json:"spec"`
}

// ClusterBackupGrantList is a list of ClusterBackupGrant objects.
//
// +kubebuilder:object:root=true
type ClusterBackupGrantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []ClusterBackupGrant `json:"items"`
}

// ---
// ClusterBackupGrantSpec is a part of the ClusterBackupGrant schema.
// +kubebuilder:validation:XValidation:rule=`self.subjects.all(s, !has(s.keys) || s.keys.all(k, k != '.' && k != '..'))`,message=`A granted key must name a file.`
// +kubebuilder:validation:XValidation:rule=`self.subjects.all(s, has(s.secret) == has(s.keys))`,message=`A granted Secret names its keys, and keys belong to a granted Secret.`
// +kubebuilder:validation:XValidation:rule=`self.subjects.all(s, has(s.secret) || has(s.files) || has(s.serviceAccountToken) || has(s.apiServerToken) || has(s.volumeSnapshot))`,message=`A grant gives a step at least one source.`
// +kubebuilder:validation:XValidation:rule=`self.subjects.all(s, !has(s.files) || s.files.all(g, s.files[g].all(f, has(f.secret) != has(f.configMap))))`,message=`A file source is one Secret or one ConfigMap.`
// +kubebuilder:validation:XValidation:rule=`self.subjects.all(s, !has(s.apiServerToken) || (s.apiVersion == 'v1' && s.kind == 'ServiceAccount'))`,message=`An API server token is granted for a ServiceAccount alone.`
type ClusterBackupGrantSpec struct {
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Description string `json:"description,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=apiVersion
	// +listMapKey=kind
	// +required
	Subjects []ClusterBackupGrantSubject `json:"subjects,omitempty"`
}

// ---
// ClusterBackupGrantSubject is a part of the ClusterBackupGrant schema.
type ClusterBackupGrantSubject struct {
	// A short-lived token of the subject, a ServiceAccount of the DataSet's namespace, for the API server itself: the one
	// way a step signs in to the cluster, for a procedure whose store is the cluster's own state. The coordinator requests
	// it per step, bound to a Secret of the step's Job and expiring with the step, only for an account whose annotation
	// yoink-backup.org/api-server-token names this grant and that the platform lets it request tokens of. The step gets
	// the keys token and ca.crt.
	// +optional
	APIServerToken *ClusterBackupGrantSubjectAPIServerToken `json:"apiServerToken,omitempty"`
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?v[0-9]+((alpha|beta)[0-9]+)?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	APIVersion string `json:"apiVersion,omitempty"`
	// Groups of read-only files, each from named Secrets and ConfigMaps of the DataSet's namespace.
	// +kubebuilder:validation:MaxProperties=8
	// +optional
	Files map[string]GrantFiles `json:"files,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +optional
	Keys []KeyName `json:"keys,omitempty"`
	// +kubebuilder:validation:Pattern=`^[A-Z][A-Za-z0-9]*$`
	// +kubebuilder:validation:MaxLength=128
	// +required
	Kind string `json:"kind,omitempty"`
	// The Secret in the DataSet's namespace: the string field nameFrom of the subject, followed by suffix.
	// +optional
	Secret *ClusterBackupGrantSubjectSecret `json:"secret,omitempty"`
	// A projected token of the step's own account for this audience alone, which a store's own authentication
	// reviews; the coordinator refuses the API server's audiences.
	// +optional
	ServiceAccountToken *ClusterBackupGrantSubjectServiceAccountToken `json:"serviceAccountToken,omitempty"`
	// A frozen, read-only copy of the subject's claim prefix + <claim.nameFrom> + suffix, taken as a VolumeSnapshot
	// of snapshotClassName when the step is prepared and restored into a claim of its own.
	// +optional
	VolumeSnapshot *ClusterBackupGrantSubjectVolumeSnapshot `json:"volumeSnapshot,omitempty"`
}

// ---
// GrantFile is a part of the ClusterBackupGrant schema.
type GrantFile struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ConfigMap string `json:"configMap,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +required
	Items []GrantFileItem `json:"items,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Secret string `json:"secret,omitempty"`
}

// ---
// GrantFileItem is a part of the ClusterBackupGrant schema.
type GrantFileItem struct {
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Key string `json:"key,omitempty"`
	// 0400 to 0555: readable, never writable
	// +kubebuilder:validation:Minimum=256
	// +kubebuilder:validation:Maximum=365
	// +optional
	Mode int `json:"mode,omitempty"`
	// +kubebuilder:validation:Pattern=`^(\.[-_a-zA-Z0-9][-._a-zA-Z0-9]*|\.\.[-._a-zA-Z0-9]+|[-_a-zA-Z0-9][-._a-zA-Z0-9]*)(/(\.[-_a-zA-Z0-9][-._a-zA-Z0-9]*|\.\.[-._a-zA-Z0-9]+|[-_a-zA-Z0-9][-._a-zA-Z0-9]*))*$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +required
	Path string `json:"path,omitempty"`
}

// ---
// GrantFiles is a part of the ClusterBackupGrant schema.
// +kubebuilder:validation:MinItems=1
// +kubebuilder:validation:MaxItems=32
// +listType=atomic
type GrantFiles []GrantFile

// ---
// KeyName is a part of the ClusterBackupGrant schema.
// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=253
type KeyName string

// The Secret in the DataSet's namespace: the string field nameFrom of the subject, followed by suffix.
type ClusterBackupGrantSubjectSecret struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9]*(\.[A-Za-z][A-Za-z0-9]*)*$`
	// +kubebuilder:validation:MaxLength=256
	// +required
	NameFrom string `json:"nameFrom,omitempty"`
	// +kubebuilder:validation:Pattern=`^[-.a-z0-9]+$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Suffix string `json:"suffix,omitempty"`
}

// A projected token of the step's own account for this audience alone, which a store's own authentication
// reviews; the coordinator refuses the API server's audiences.
type ClusterBackupGrantSubjectServiceAccountToken struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Audience string `json:"audience,omitempty"`
	// +kubebuilder:validation:Minimum=600
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=600
	// +optional
	ExpirationSeconds int `json:"expirationSeconds,omitempty"`
}

// ClusterBackupGrantSubjectAPIServerToken is a short-lived token of the subject ServiceAccount for the API server.
type ClusterBackupGrantSubjectAPIServerToken struct {
	// At most how long the token lives; it expires with the step's deadline before that.
	// +kubebuilder:validation:Minimum=600
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=3600
	// +optional
	ExpirationSeconds int `json:"expirationSeconds,omitempty"`
}

// A frozen, read-only copy of the subject's claim prefix + <claim.nameFrom> + suffix, taken as a VolumeSnapshot
// of snapshotClassName when the step is prepared and restored into a claim of its own.
type ClusterBackupGrantSubjectVolumeSnapshot struct {
	// +required
	Claim ClusterBackupGrantSubjectVolumeSnapshotClaim `json:"claim"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	SnapshotClassName string `json:"snapshotClassName,omitempty"`
}

// ---
// ClusterBackupGrantSubjectVolumeSnapshotClaim is a part of the ClusterBackupGrant schema.
type ClusterBackupGrantSubjectVolumeSnapshotClaim struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9]*(\.[A-Za-z][A-Za-z0-9]*)*$`
	// +kubebuilder:validation:MaxLength=256
	// +required
	NameFrom string `json:"nameFrom,omitempty"`
	// +kubebuilder:validation:Pattern=`^[-.a-z0-9]+$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Prefix string `json:"prefix,omitempty"`
	// +kubebuilder:validation:Pattern=`^[-.a-z0-9]+$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Suffix string `json:"suffix,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &ClusterBackupGrant{}, &ClusterBackupGrantList{})
}
