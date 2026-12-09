package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ExternalPointPolicy observes the recovery points someone else makes of a kind of store, such as the snapshots a
// provider takes of every managed database: it names the stores, the procedure that lists the points and the
// credential the listing runs with. Enrollment registers one External DataSet per resource the stores name, and the
// coordinator runs the procedure's list action once per poll for all of them together.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=externalpointpolicies,singular=externalpointpolicy
// +kubebuilder:metadata:annotations="backup.yoink-backup.org/condition-types=RestoreCredentialFresh,ResourceConflict"
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule=`size(self.metadata.name) <= 63`,message=`An ExternalPointPolicy's name is at most 63 characters: it labels the policy's DataSets and Jobs.`
// +kubebuilder:printcolumn:name="Procedure",type=string,JSONPath=`.spec.procedureRef.name`
// +kubebuilder:printcolumn:name="Every",type=string,JSONPath=`.spec.pollEvery`
// +kubebuilder:printcolumn:name="Points",type=integer,JSONPath=`.status.points`
// +kubebuilder:printcolumn:name="Last listed",type=date,JSONPath=`.status.lastListed`
type ExternalPointPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec ExternalPointPolicySpec `json:"spec"`
	// +optional
	Status *ExternalPointPolicyStatus `json:"status,omitempty"`
}

// ExternalPointPolicyList is a list of ExternalPointPolicy objects.
//
// +kubebuilder:object:root=true
type ExternalPointPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []ExternalPointPolicy `json:"items"`
}

// ExternalPointPolicySpec is what an ExternalPointPolicy declares.
// +kubebuilder:validation:XValidation:rule=`has(self.subjects) || has(self.resources)`,message=`An ExternalPointPolicy observes subjects, resources or both.`
type ExternalPointPolicySpec struct {
	// The credential the list steps run with: a Secret of the platform's namespace for external points, whose keys
	// become the steps' environment variables. A read-only key is enough for listing. No data namespace holds it.
	// +optional
	Credentials *ExternalPointPolicyCredentials `json:"credentials,omitempty"`
	// Who a restore's copy may admit: a copy whose access list admits only these addresses is restricted, reachable
	// but not exposed, and passes to verify. The restore and close steps read them as $(copy.allowedAddresses): an
	// argument that is nothing else becomes one argument per address, anywhere else they are joined by commas.
	// +optional
	CopyAccess *ExternalPointPolicyCopyAccess `json:"copyAccess,omitempty"`
	// How each store's External DataSet is named.
	// +optional
	DataSetName *ExternalPointPolicyDataSetName `json:"dataSetName,omitempty"`
	// How often the points are listed.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(m|h|d)$`
	// +kubebuilder:default="15m"
	// +optional
	PollEvery string `json:"pollEvery,omitempty"`
	// The procedure of External points whose list action lists them. Its steps run in the platform's own namespace,
	// so it is a cluster procedure.
	// +required
	ProcedureRef ExternalPointPolicyProcedureRef `json:"procedureRef"`
	// What one listing covers, as the list steps read it: $(source.<name>) in a step's arguments and environment,
	// such as the project whose points to list.
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.matches('^[A-Za-z][A-Za-z0-9_-]{0,62}$'))`,message=`A source parameter's name starts with a letter and holds letters, digits, _ and -.`
	// +optional
	Source map[string]StringUpTo8192 `json:"source,omitempty"`
	// The annotation of a store that names its tier, such as yoink-backup.org/tier, for every subject that names
	// none of its own. A store that no Sealed DataSet registers gets its External DataSet's points restore-tested on
	// the externalPoints.restoreTests of the tier its annotation names; the tier of a Sealed registration always wins.
	// Without the annotation, or with an empty value, the points are observed only. A tier that does not exist is the
	// DataSet's condition TierKnown and yoink_external_tier_unknown, and no test.
	// +kubebuilder:validation:XValidation:rule=`self.matches('^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$') && (!self.contains('/') || self.indexOf('/') <= 253)`,message=`A tierAnnotation is a qualified annotation key: an optional DNS subdomain prefix of at most 253 characters and a slash, and a name of at most 63.`
	// +kubebuilder:validation:MaxLength=317
	// +optional
	TierAnnotation string `json:"tierAnnotation,omitempty"`
	// The stores whose points the policy observes, by their Kubernetes objects.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Subjects []ExternalPointPolicySubject `json:"subjects,omitempty"`
	// Resources at the points' maker that no Kubernetes object stands for, such as a database another tool manages:
	// each gets an External DataSet of the name it gives, kept like a subject's and deleted when the entry goes.
	// Reading them needs no right on any store kind. A resource whose DataSet a subject's also is gets none, and the
	// policy's condition ResourceConflict names it.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule=`self.all(i, self.exists_one(j, j.dataSet == i.dataSet))`,message=`Each resource names a DataSet of its own.`
	// +listType=atomic
	// +optional
	Resources []ExternalPointPolicyResource `json:"resources,omitempty"`
}

// ExternalPointPolicyCredentials names the list steps' credential and, apart from it, the restore and release steps'.
// +kubebuilder:validation:XValidation:rule=`!has(self.restoreSecretRef) || self.restoreSecretRef.name != self.secretRef.name`,message=`The restore credential is a Secret of its own, not the list steps'.`
// +kubebuilder:validation:XValidation:rule=`!has(self.restoreMaxAge) || has(self.restoreSecretRef)`,message=`restoreMaxAge belongs to restoreSecretRef.`
type ExternalPointPolicyCredentials struct {
	// How old the restore credential may grow before the policy's condition RestoreCredentialFresh turns False: the
	// credential is meant to be minted anew for every run or every few hours, never to lie in the cluster for good.
	// 2h when unset.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(m|h|d)$`
	// +optional
	RestoreMaxAge string `json:"restoreMaxAge,omitempty"`
	// The credential the restore and release steps run with: a second Secret of the platform's namespace for external
	// points, whose keys become those steps' environment variables. It may create and delete what the points' maker
	// holds, so it is meant to be short-lived: minted by the hosting for each run or every few hours, such as by a
	// secret generator, with an expiry at its issuer. The list and verify steps never see it. Without it the policy's
	// points are observed only.
	// +optional
	RestoreSecretRef *ExternalPointPolicySecretRef `json:"restoreSecretRef,omitempty"`
	// The list and verify steps' credential: a Secret of the platform's namespace for external points, whose keys
	// become their environment variables.
	// +required
	SecretRef ExternalPointPolicySecretRef `json:"secretRef"`
}

// ExternalPointPolicySecretRef names a Secret of the platform's namespace for external points.
type ExternalPointPolicySecretRef struct {
	// The Secret's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ExternalPointPolicyDataSetName names a store's External DataSet after the store.
type ExternalPointPolicyDataSetName struct {
	// What follows the store's name, so the DataSet stands beside the store's Sealed one.
	// +kubebuilder:validation:Pattern=`^-[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:default="-external"
	// +optional
	Suffix string `json:"suffix,omitempty"`
}

// ExternalPointPolicyProcedureRef names the procedure of External points.
type ExternalPointPolicyProcedureRef struct {
	// ClusterBackupProcedure, the one kind a policy names.
	// +kubebuilder:validation:Enum="ClusterBackupProcedure"
	// +required
	Kind string `json:"kind,omitempty"`
	// The ClusterBackupProcedure's name; it declares the list, restore, verify and release actions.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ExternalPointPolicySubject selects stores of one kind and says where each names the resource its points belong to.
// +kubebuilder:validation:XValidation:rule=`(has(self.scope) && self.scope == 'Cluster') == (has(self.dataSetNamespace) || has(self.dataSetNamespaceFrom))`,message=`A cluster-scoped store, and only one, says which namespace its DataSet goes to.`
// +kubebuilder:validation:XValidation:rule=`!(has(self.dataSetNamespace) && has(self.dataSetNamespaceFrom))`,message=`Name the DataSet's namespace, or the store's field that holds it, not both.`
type ExternalPointPolicySubject struct {
	// The store kind's API version.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	APIVersion string `json:"apiVersion,omitempty"`
	// The namespace of a cluster-scoped store's DataSet.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	DataSetNamespace string `json:"dataSetNamespace,omitempty"`
	// The field of a cluster-scoped store that holds the namespace of its DataSet.
	// +optional
	DataSetNamespaceFrom ExternalPointsPath `json:"dataSetNamespaceFrom,omitempty"`
	// The store's kind.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	Kind string `json:"kind,omitempty"`
	// Selects only stores with these labels, as a Kubernetes label selector.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	LabelSelector string `json:"labelSelector,omitempty"`
	// Marks a store that names a resource it does not own, such as one that only reads another store's database: it
	// gets no DataSet, and the resource's points belong to the store that owns it.
	// +optional
	NotOwnerWhen *ProcedureExternalPointsMatch `json:"notOwnerWhen,omitempty"`
	// The field of the store that holds the resource its points belong to at their maker's, as a point's resource
	// names it. A store that does not say yet gets its DataSet once it does.
	// +required
	ResourceIDFrom ExternalPointsPath `json:"resourceIDFrom,omitempty"`
	// A regular expression (RE2) with exactly one capture group, for a store that names its resource with more than
	// the points do, such as "<region>/<id>" where a point's resource is the bare ID: the group's match within the
	// value at resourceIDFrom is the resource. A value it does not match names no resource yet. A pattern that does not
	// compile or has other than one group fails the policy. Unset, the whole value is the resource.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	ResourceIDPattern string `json:"resourceIDPattern,omitempty"`
	// Whether the kind is Namespaced or Cluster-scoped; a Cluster store names its DataSet's namespace.
	// +kubebuilder:validation:Enum="Namespaced";"Cluster"
	// +kubebuilder:default="Namespaced"
	// +optional
	Scope string `json:"scope,omitempty"`
	// The annotation of these stores that names their tier, in place of the policy's tierAnnotation.
	// +kubebuilder:validation:XValidation:rule=`self.matches('^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$') && (!self.contains('/') || self.indexOf('/') <= 253)`,message=`A tierAnnotation is a qualified annotation key: an optional DNS subdomain prefix of at most 253 characters and a slash, and a name of at most 63.`
	// +kubebuilder:validation:MaxLength=317
	// +optional
	TierAnnotation string `json:"tierAnnotation,omitempty"`
}

// ExternalPointPolicyCopyAccess names the addresses a restore's copy may admit.
type ExternalPointPolicyCopyAccess struct {
	// CIDRs, each at most a /24 of IPv4 or a /56 of IPv6: never every address.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=64
	// +kubebuilder:validation:XValidation:rule=`self.all(c, isCIDR(c) && (cidr(c).ip().family() == 4 ? cidr(c).prefixLength() >= 24 : cidr(c).prefixLength() >= 56))`,message=`An allowed address is a CIDR of at most a /24 of IPv4 or a /56 of IPv6.`
	// +listType=set
	// +required
	AllowedAddresses []string `json:"allowedAddresses,omitempty"`
	// How long the coordinator's listing may show a copy admitting addresses beyond these before the coordinator
	// ends the copy's restore and releases the copy; 1m when unset. It reads each copy's access list where the
	// procedure's externalPoints.copies.restricted says, every 30 seconds while a copy is not dealt with.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,4}(s|m)$`
	// +optional
	ReleaseExposedAfter string `json:"releaseExposedAfter,omitempty"`
}

// ExternalPointPolicyResource is a resource at the points' maker that no Kubernetes object stands for.
type ExternalPointPolicyResource struct {
	// The resource as its points name it (a listed point's resource).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ResourceID string `json:"resourceID,omitempty"`
	// The External DataSet of the resource, by its own name: no suffix is added.
	// +required
	DataSet ExternalPointPolicyResourceDataSet `json:"dataSet"`
	// The tier whose externalPoints.restoreTests test the resource's points, as a store's tierAnnotation names one;
	// observed only when unset.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Tier string `json:"tier,omitempty"`
}

// ExternalPointPolicyResourceDataSet names a resource's External DataSet.
type ExternalPointPolicyResourceDataSet struct {
	// The DataSet's namespace.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Namespace string `json:"namespace,omitempty"`
	// The DataSet's name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ExternalPointPolicyStatus is what the coordinator saw of the policy's newest listing.
type ExternalPointPolicyStatus struct {
	// RestoreCredentialFresh: whether the restore credential changed within restoreMaxAge. False names a credential
	// that looks long-lived, or one that is missing. ResourceConflict: True while a resource names a DataSet a subject's
	// store also has; the resource then gets none.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []Condition `json:"conditions,omitempty"`
	// When the points were last listed with success.
	// +kubebuilder:validation:Format=date-time
	// +optional
	LastListed string `json:"lastListed,omitempty"`
	// Why the newest listing failed; unset after one that succeeded.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	ListError string `json:"listError,omitempty"`
	// The newest poll the coordinator started a list Job for: the poll's time, a multiple of pollEvery.
	// +kubebuilder:validation:Format=date-time
	// +optional
	LastPoll string `json:"lastPoll,omitempty"`
	// The policy's generation the status is of.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// How many points the newest successful listing holds, of all resources.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Points int64 `json:"points,omitempty"`
	// How many points the newest successful listing holds that name no resource, such as those of a store their maker
	// deleted: they belong to no data set and are not among points.
	// +kubebuilder:validation:Minimum=0
	// +optional
	UnattributedPoints int64 `json:"unattributedPoints,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &ExternalPointPolicy{}, &ExternalPointPolicyList{})
}
