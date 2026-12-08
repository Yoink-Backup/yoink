package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// The right, for at most a day, to restore named data sets of another cluster's repositories into stores of this
// cluster: a person creates it with their own identity when this cluster succeeds the other in a switchover. It names
// the other cluster's repositories, a Secret of the platform's namespace with a reader credential for them, a Secret
// with the decryption keys of the mapped namespaces only, and each pair of the other cluster's data set and this
// cluster's data set it may restore into. A Restore into a data set's store names it (spec.import); the broker serves
// that Restore's reads of the other cluster's point with the import's credential and keys until it expires, and
// refuses every read after that, for a pair it does not list, and once it is gone.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=clusterbackupimports,singular=clusterbackupimport
// +kubebuilder:metadata:annotations="backup.yoink-backup.org/condition-types=Ready"
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.sourceCluster`
// +kubebuilder:printcolumn:name="Expires",type=string,JSONPath=`.spec.expires`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ClusterBackupImport struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec ClusterBackupImportSpec `json:"spec"`
	// +optional
	Status *ClusterBackupImportStatus `json:"status,omitempty"`
}

// ClusterBackupImportList is a list of ClusterBackupImport objects.
//
// +kubebuilder:object:root=true
type ClusterBackupImportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []ClusterBackupImport `json:"items"`
}

// ClusterBackupImportSpec names the other cluster's repositories, the Secrets that read and decrypt them, the pairs of
// data sets it serves and when it expires.
// +kubebuilder:validation:XValidation:rule=`self == oldSelf`,message=`An import does not change once it is made; make a new one.`
type ClusterBackupImportSpec struct {
	// The other cluster, as its repositories name it: the first path element of its points' keys.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	SourceCluster string `json:"sourceCluster,omitempty"`
	// The other cluster's repositories, read in this order: the first that holds a point serves it.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +required
	Repositories []ClusterBackupImportRepository `json:"repositories,omitempty"`
	// A Secret of the platform's namespace with the keys access_key and secret_key: a reader credential for the
	// repositories, issued for this import, which never writes or deletes.
	// +required
	CredentialsRef ClusterBackupImportSecretRef `json:"credentialsRef"`
	// A Secret of the platform's namespace whose keys are the other cluster's namespaces of the mapped data sets and
	// whose values are each namespace's decryption key (an age identity), and no other namespace's.
	// +required
	KeysRef ClusterBackupImportSecretRef `json:"keysRef"`
	// Each pair of the other cluster's data set and this cluster's data set a Restore may restore into through the
	// import, each as <namespace>/<name>.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +listType=atomic
	// +required
	DataSets []ClusterBackupImportDataSet `json:"dataSets,omitempty"`
	// When the import ends: at most a day after it was created. After it, the broker serves no read through it.
	// +kubebuilder:validation:Format=date-time
	// +required
	Expires string `json:"expires,omitempty"`
}

// ClusterBackupImportRepository is one of the other cluster's repositories, as yoink --offline restore takes it.
type ClusterBackupImportRepository struct {
	// The site the repository belongs to, a name for messages.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Site string `json:"site,omitempty"`
	// The backups' repository, <region>/<bucket>: its region signs the requests.
	// +kubebuilder:validation:Pattern=`^[a-z0-9][-a-z0-9]*/[a-z0-9][-.a-z0-9]*[a-z0-9]$`
	// +kubebuilder:validation:MaxLength=128
	// +required
	Bucket string `json:"bucket,omitempty"`
	// The objects repository of the same region, <region>/<bucket>: where the objects that points reference lie.
	// +kubebuilder:validation:Pattern=`^[a-z0-9][-a-z0-9]*/[a-z0-9][-.a-z0-9]*[a-z0-9]$`
	// +kubebuilder:validation:MaxLength=128
	// +optional
	ObjectBucket string `json:"objectBucket,omitempty"`
	// The object storage's S3 endpoint, an HTTPS base URL.
	// +kubebuilder:validation:Pattern=`^https://[^/?#\s]+/?$`
	// +kubebuilder:validation:MaxLength=512
	// +required
	Endpoint string `json:"endpoint,omitempty"`
	// Address buckets by path (<endpoint>/<bucket>) instead of by host name (<bucket>.<host>).
	// +optional
	PathStyle bool `json:"pathStyle,omitempty"`
}

// ClusterBackupImportSecretRef names a Secret of the platform's namespace.
type ClusterBackupImportSecretRef struct {
	// The Secret's name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ClusterBackupImportDataSet is one pair of data sets: the other cluster's and this cluster's, each <namespace>/<name>.
type ClusterBackupImportDataSet struct {
	// The other cluster's data set, <namespace>/<name>.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=317
	// +required
	From string `json:"from,omitempty"`
	// This cluster's data set it may restore into, <namespace>/<name>.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=317
	// +required
	To string `json:"to,omitempty"`
}

// ClusterBackupImportStatus is what the coordinator found of the import: Ready while it serves, Expired once it ended.
type ClusterBackupImportStatus struct {
	// Ready while the import serves; Expired once it ended.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []Condition `json:"conditions,omitempty"`
	// The import's generation the status is of.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &ClusterBackupImport{}, &ClusterBackupImportList{})
}
