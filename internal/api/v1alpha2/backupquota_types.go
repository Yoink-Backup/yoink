package v1alpha2

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BackupQuota limits the bytes the platform's repositories hold: of the whole cluster's data sets, or of each
// namespace it names. It counts stored bytes, all copies at all sites, compressed and encrypted, and never the points
// the platform did not make (an External data set's). The repositories lock every object, so a quota deletes nothing:
// it warns at 80 % of its limit, is exceeded at the limit and, only with enforcement Refuse, refuses new captures and
// the enrollment of new data sets in its scope while it is exceeded. Every quota that applies to a data set applies at
// once, with a data set's own (DataSet spec.quota); the one with the least room left binds.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backupquotas,singular=backupquota
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Scope",type=string,JSONPath=`.spec.scope`
// +kubebuilder:printcolumn:name="Limit",type=string,JSONPath=`.spec.storedBytes`
// +kubebuilder:printcolumn:name="Enforcement",type=string,JSONPath=`.spec.enforcement`
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.state`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type BackupQuota struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupQuotaSpec `json:"spec"`
	// +optional
	Status *BackupQuotaStatus `json:"status,omitempty"`
}

// BackupQuotaList is a list of BackupQuota objects.
//
// +kubebuilder:object:root=true
type BackupQuotaList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []BackupQuota `json:"items"`
}

// BackupQuotaSpec is a part of the BackupQuota schema.
// +kubebuilder:validation:XValidation:rule=`self.scope == 'Namespace' || !has(self.namespaces)`,message=`Only a quota of scope Namespace names namespaces.`
type BackupQuotaSpec struct {
	// What the limit counts. Cluster: every data set of the cluster together. Namespace: the data sets of one
	// namespace, for each namespace of namespaces on its own.
	// +kubebuilder:validation:Enum="Cluster";"Namespace"
	// +required
	Scope string `json:"scope,omitempty"`
	// The namespaces a quota of scope Namespace applies to, each with the whole limit for itself; every namespace
	// when unset.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1024
	// +listType=set
	// +optional
	Namespaces   []BackupQuotaNamespace `json:"namespaces,omitempty"`
	StorageQuota `json:",inline"`
}

// BackupQuotaNamespace is a namespace's name.
// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
// +kubebuilder:validation:MaxLength=63
type BackupQuotaNamespace string

// StorageQuota is a limit of stored bytes and what happens at it.
type StorageQuota struct {
	// The limit: the bytes the platform's repositories may hold of the scope, all copies at all sites, as stored
	// (compressed and encrypted), as a quantity such as 500Gi.
	// +required
	StoredBytes resource.Quantity `json:"storedBytes"`
	// What an exceeded quota does. Warn (the default) only reports: backups go on. Refuse also refuses new captures
	// and, for a cluster's or namespace's quota, the enrollment of new data sets, until the scope is below the limit
	// again. Neither deletes anything.
	// +kubebuilder:validation:Enum="Warn";"Refuse"
	// +kubebuilder:default="Warn"
	// +optional
	Enforcement string `json:"enforcement,omitempty"`
}

// BackupQuotaStatus is what the coordinator found of the quota.
type BackupQuotaStatus struct {
	// The quota's generation the status is of.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// When the sizes the status rests on were measured: the oldest listing among the repositories.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Measured string `json:"measured,omitempty"`
	// The worst state among the quota's scopes.
	// +kubebuilder:validation:Enum="Ok";"Warning";"Exceeded"
	// +optional
	State string `json:"state,omitempty"`
	// The quota's use per scope: the cluster (no namespace), or each namespace it applies to that holds a data set.
	// +kubebuilder:validation:MaxItems=1024
	// +listType=atomic
	// +optional
	Scopes []BackupQuotaScope `json:"scopes,omitempty"`
}

// BackupQuotaScope is a quota's use in one scope.
type BackupQuotaScope struct {
	// The namespace; unset for the cluster.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// The stored bytes of the scope's data sets.
	// +required
	UsedBytes int64 `json:"usedBytes"`
	// The stored bytes expected once as much expires as is written.
	// +required
	ProjectedBytes int64 `json:"projectedBytes"`
	// How many data sets count.
	// +required
	DataSets int `json:"dataSets"`
	// Ok, Warning from 80 % of the limit or projected over it, Exceeded at the limit.
	// +kubebuilder:validation:Enum="Ok";"Warning";"Exceeded"
	// +required
	State string `json:"state,omitempty"`
	// Whether the quota refuses new captures and enrollments in the scope now.
	// +optional
	Refusing bool `json:"refusing,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupQuota{}, &BackupQuotaList{})
}
