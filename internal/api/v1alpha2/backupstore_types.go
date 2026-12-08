package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// One bucket of a site's object storage: the driver and endpoint that reach it, the compliance lock that every object
// gets from its write, and the disposal of what is older. A BackupSite maps a store class to it. The platform refuses
// a store weaker than a compliance lock with versioning.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backupstores,singular=backupstore
type BackupStore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The bucket: the driver and endpoint that reach it, the keys that write, verify and restore it, the compliance
	// lock every object gets and the disposal of what is older.
	// +required
	Spec BackupStoreSpec `json:"spec"`
}

// BackupStoreList is a list of BackupStore objects.
//
// +kubebuilder:object:root=true
type BackupStoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []BackupStore `json:"items"`
}

// ---
// BackupStoreSpec is a part of the BackupStore schema.
// +kubebuilder:validation:XValidation:rule=`self.backend.driver == 's3' ? self.immutability.mechanism == 's3ObjectLock' : self.backend.driver == 'azureBlob' ? self.immutability.mechanism == 'azureVersionImmutability' : self.immutability.mechanism == 'gcsObjectRetention'`,message=`The immutability mechanism must be the driver's: s3ObjectLock for s3, azureVersionImmutability for azureBlob, gcsObjectRetention for gcs.`
type BackupStoreSpec struct {
	// The bindings of the identities that write, verify and restore the store; the program reads each identity's keys
	// from its key directory.
	// +required
	Access BackupStoreAccess `json:"access"`
	// Which driver reaches the bucket and where.
	// +required
	Backend BackupStoreBackend `json:"backend"`
	// Who disposes of objects once their lock has expired: the provider's lifecycle, never the platform.
	// +required
	Disposal BackupStoreDisposal `json:"disposal"`
	// The bucket's lock: versioning and a compliance-mode default retention, without legal holds.
	// +required
	Immutability BackupStoreImmutability `json:"immutability"`
}

// ---
// BackupStoreAccess is a part of the BackupStore schema.
// +kubebuilder:validation:XValidation:rule=`self.writerBindingRef != self.verifierBindingRef && self.writerBindingRef != self.restoreBindingRef`,message=`Independent verification and recovery require bindings separate from the writer.`
type BackupStoreAccess struct {
	// The binding of the key that reads the store for a restore.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	RestoreBindingRef string `json:"restoreBindingRef,omitempty"`
	// The binding of the key that reads the store to verify it (the age reader's).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	VerifierBindingRef string `json:"verifierBindingRef,omitempty"`
	// The binding of the key that writes the store (the broker's or the copier's).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	WriterBindingRef string `json:"writerBindingRef,omitempty"`
}

// ---
// BackupStoreBackend is a part of the BackupStore schema: which driver reaches the bucket and where.
// +kubebuilder:validation:XValidation:rule=`self.driver == 's3' ? has(self.region) : true`,message=`The s3 driver signs for a region: name it.`
// +kubebuilder:validation:XValidation:rule=`has(self.credential) && self.credential == 'accountKey' ? self.driver == 'azureBlob' : true`,message=`Only the azureBlob driver takes an account key.`
// +kubebuilder:validation:XValidation:rule=`has(self.addressing) ? self.driver == 's3' : true`,message=`Only the s3 driver has an addressing style.`
// +kubebuilder:validation:XValidation:rule=`has(self.region) ? self.driver == 's3' : true`,message=`Only the s3 driver takes a region.`
type BackupStoreBackend struct {
	// How the s3 driver addresses the bucket: by path or by host name.
	// +kubebuilder:validation:Enum="path";"virtualHosted"
	// +optional
	Addressing string `json:"addressing,omitempty"`
	// The key the platform's identities hold for the store: a client identity scoped to the bucket (identity, the
	// default: an Entra ID service principal or workload identity for azureBlob), or a key of the whole account
	// (accountKey, azureBlob only), which controls every container and policy of the account and is the weaker option.
	// +kubebuilder:validation:Enum="identity";"accountKey"
	// +optional
	Credential string `json:"credential,omitempty"`
	// The backend kind: s3 for S3-compatible object storage with Object Lock, azureBlob for Azure Blob Storage with
	// version-level immutability, gcs for Google Cloud Storage with Object Retention Lock.
	// +kubebuilder:validation:Enum="s3";"azureBlob";"gcs"
	// +required
	Driver string `json:"driver,omitempty"`
	// HTTPS origin of the object storage: the S3 endpoint, the storage account's blob endpoint, or Google Cloud
	// Storage's XML API endpoint. Bind and validate the
	// endpoint when resolving the store.
	// +kubebuilder:validation:Pattern=`^https://([a-zA-Z0-9.-]+|\[[a-fA-F0-9:]+\])(:[0-9]{1,5})?$`
	// +kubebuilder:validation:MaxLength=512
	// +required
	Endpoint string `json:"endpoint,omitempty"`
	// The bucket's (or Azure container's) name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ProvisionedBucketRef string `json:"provisionedBucketRef,omitempty"`
	// The region the s3 driver signs requests for.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Region string `json:"region,omitempty"`
}

// ---
// BackupStoreDisposal is a part of the BackupStore schema.
type BackupStoreDisposal struct {
	// Objects are disposed of only after their lock has expired; always true.
	// +kubebuilder:validation:Enum=true
	// +required
	AfterLockExpiry bool `json:"afterLockExpiry,omitempty"`
	// Who disposes of them: providerLifecycle, a lifecycle rule of the bucket.
	// +kubebuilder:validation:Enum="providerLifecycle"
	// +required
	Authority string `json:"authority,omitempty"`
}

// ---
// BackupStoreImmutability is a part of the BackupStore schema.
type BackupStoreImmutability struct {
	// The bucket's default retention.
	// +required
	BucketDefault BackupStoreImmutabilityBucketDefault `json:"bucketDefault"`
	// OFF: no object is under a legal hold, which the age reader checks.
	// +kubebuilder:validation:Enum="OFF"
	// +required
	LegalHold string `json:"legalHold,omitempty"`
	// The backend's lock of every new object for the bucket's days: S3 Object Lock's default retention, a container's
	// locked default policy of Azure's version-level immutability, or Google Cloud Storage's object retention, which
	// every write sets.
	// +kubebuilder:validation:Enum="s3ObjectLock";"azureVersionImmutability";"gcsObjectRetention"
	// +required
	Mechanism string `json:"mechanism,omitempty"`
	// COMPLIANCE: no key, an administrator's included, may delete a locked object or shorten its lock.
	// +kubebuilder:validation:Enum="COMPLIANCE"
	// +required
	Mode string `json:"mode,omitempty"`
	// EveryObjectVersion: the age reader checks the lock of every new object version.
	// +kubebuilder:validation:Enum="EveryObjectVersion"
	// +required
	Verify string `json:"verify,omitempty"`
	// Enabled: the bucket keeps every version of an object.
	// +kubebuilder:validation:Enum="Enabled"
	// +required
	Versioning string `json:"versioning,omitempty"`
}

// ---
// BackupStoreImmutabilityBucketDefault is a part of the BackupStore schema.
type BackupStoreImmutabilityBucketDefault struct {
	// How many days each object stays locked from its write.
	// +kubebuilder:validation:Minimum=1
	// +required
	Days int `json:"days,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupStore{}, &BackupStoreList{})
}
