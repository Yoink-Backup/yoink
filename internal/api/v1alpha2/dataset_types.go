package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// One data set of the backup platform: a subject the enrollment controller enrolled through a BackupEnrollmentPolicy
// (or one an operator registers), the procedure that backs it up, the overrides of its tier's defaults, and the status
// the platform writes (its enrollment, schedules, last backup and restore test).
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=datasets,singular=dataset
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Tier",type=string,JSONPath=`.status.enrollment.tier`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Backup",type=string,JSONPath=`.status.conditions[?(@.type=="BackupSucceeded")].reason`
// +kubebuilder:printcolumn:name="Last backup",type=date,JSONPath=`.status.lastBackup.finished`
// +kubebuilder:printcolumn:name="Restore test",type=string,JSONPath=`.status.conditions[?(@.type=="RestoreTestPassed")].reason`
// +kubebuilder:printcolumn:name="Lock",type=string,JSONPath=`.status.conditions[?(@.type=="LockCorrect")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.spec) || !has(oldSelf.spec.subjectRef) || (has(self.spec) && has(self.spec.subjectRef) && self.spec.subjectRef == oldSelf.spec.subjectRef)`,message=`A procedure-bound DataSet must retain its subject.`
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.spec) || (has(self.spec) && (has(self.spec.points) ? self.spec.points : 'Sealed') == (has(oldSelf.spec.points) ? oldSelf.spec.points : 'Sealed'))`,message=`A DataSet's points stay Sealed or External: register another DataSet instead.`
type DataSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The data set's subject and procedure, the further objects its steps bind and its overrides of the tier's
	// defaults; for an observed data set, the source its points are found at.
	// +required
	Spec DataSetSpec `json:"spec"`
	// What the platform records of the data set: its enrollment, its next and refused runs, its newest backups and
	// restores, what the repositories hold of it, and its conditions.
	// +optional
	Status *DataSetStatus `json:"status,omitempty"`
}

// DataSetList is a list of DataSet objects.
//
// +kubebuilder:object:root=true
type DataSetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []DataSet `json:"items"`
}

// ---
// DataSetSpec is a part of the DataSet schema.
// +kubebuilder:validation:XValidation:rule=`(has(self.subjectRef) == has(self.procedureRef) || (has(self.procedureRef) && has(self.points) && self.points == 'External')) && (!has(self.inputs) || has(self.subjectRef))`,message=`Bind a subject and procedure together before declaring inputs; only External points bind a procedure without a subject, for a resource no Kubernetes object stands for.`
// +kubebuilder:validation:XValidation:rule=`!has(self.subjectRef) || !(has(self.interval) || has(self.restoreTest))`,message=`A procedure-bound DataSet uses platform policy and procedure inputs.`
// +kubebuilder:validation:XValidation:rule=`has(self.procedureRef) != has(self.source)`,message=`A DataSet binds a subject and a procedure, or names the source its points are observed at, never both.`
// +kubebuilder:validation:XValidation:rule=`!has(self.source) || (has(self.points) && self.points == 'External' && !has(self.interval) && !has(self.restoreTest) && !has(self.compression) && !has(self.quota))`,message=`A source observes points someone else makes: its DataSet's points are External, and it declares no interval, restore test, compression or quota.`
type DataSetSpec struct {
	// How the seal compresses this DataSet's points, within its tier's range; the procedure's, else the tier's default,
	// when unset.
	// +optional
	Compression *Compression `json:"compression,omitempty"`
	// Further objects of the namespace that the procedure's steps bind besides the subject (captureBindings from
	// inputs.<name>), by the procedure's input names.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Inputs map[string]SubjectReference `json:"inputs,omitempty"`
	// Between two backups, whole hours that divide a day; the tier's when unset.
	// +kubebuilder:validation:Enum="1h";"2h";"3h";"4h";"6h";"8h";"12h";"24h"
	// +optional
	Interval string `json:"interval,omitempty"`
	// Whose the data set's recovery points are. Sealed: the platform's own, which it captures, seals into its locked
	// stores, copies and retains. External: someone else's, such as the snapshots a store's provider makes on its own
	// schedule. The platform never captures, copies or retains an External data set's points, they hold no lock of the
	// platform's and count as no copy of any plan, and its DataSet registers no protection of its subject.
	// +kubebuilder:validation:Enum="Sealed";"External"
	// +kubebuilder:default="Sealed"
	// +optional
	Points string `json:"points,omitempty"`
	// The procedure that runs the data set's steps, with its subject (subjectRef). A data set that is only observed
	// (source) binds none.
	// +optional
	ProcedureRef DataSetProcedureRef `json:"procedureRef,omitzero"`
	// The data set's own storage quota: the bytes the platform's repositories may hold of it, all copies at all sites.
	// It applies beside the cluster's and the namespace's quotas (BackupQuota), never instead of them: the one with
	// the least room binds, so an own quota allows nothing beyond the namespace's. No quota means no limit of its own.
	// +optional
	Quota *StorageQuota `json:"quota,omitempty"`
	// Objects of the data set's namespace besides its subject that must be Ready before its first backup: a service
	// that writes or serves the subject's data, or a seed that fills it, when the subject turns Ready before them. The
	// first backup, a scheduled one or a change test's capture, waits for each as for the subject (status
	// subjectReadySince); later backups never do.
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	// +optional
	ReadinessRefs []SubjectReference `json:"readinessRefs,omitempty"`
	// How often the restore is tested and the tables a restored copy must hold rows in; a DataSet with a subject takes
	// both from its tier and procedure instead.
	// +optional
	RestoreTest *DataSetRestoreTest `json:"restoreTest,omitempty"`
	// Where an observed data set's points are found: the platform only reads there how old the newest is, and serves
	// the data set's age and expected interval as it does a Sealed data set's. An observed data set has no procedure,
	// so nothing of it is ever tested or restored.
	// +optional
	Source *DataSetSource `json:"source,omitempty"`
	// The object the data set backs up, of a kind the procedure's subjectTypes names, in the DataSet's namespace.
	// +optional
	SubjectRef SubjectReference `json:"subjectRef,omitzero"`
}

// DataSetSource is where an observed data set's points are found: exactly one kind of source.
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:MaxProperties=1
type DataSetSource struct {
	// The newest object under a prefix of a bucket.
	// +optional
	ObjectPrefix *DataSetSourceObjectPrefix `json:"objectPrefix,omitempty"`
}

// DataSetSourceObjectPrefix observes the objects under a prefix of a bucket: the data set's newest point is the newest
// object there. The reader lists the prefix with its own key of the named site, which the bucket's owner admits
// for listing; it reads no object.
type DataSetSourceObjectPrefix struct {
	// The bucket and how to reach it.
	// +required
	Backend ObjectBucket `json:"backend"`
	// How often a new object is expected: the data set's interval, which its age is judged against.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(m|h|d)$`
	// +required
	ExpectedEvery string `json:"expectedEvery,omitempty"`
	// The prefix the objects lie under. It may name the time's parts in UTC: %Y the year, %m the month, %d the day,
	// %H the hour, and %% a percent sign. The reader lists the prefix of the current time and, where that holds no
	// object, the one of the period before (the hour, day, month or year, whichever is the finest part named).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:Pattern=`^([^%]|%[YmdH%])+$`
	// +required
	Prefix string `json:"prefix,omitempty"`
	// The BackupSite whose key the reader lists the bucket with, and the location the data set's series carry.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	SiteRef string `json:"siteRef,omitempty"`
}

// ObjectBucket is a bucket of an object storage that is no repository of the platform's: which driver reaches it and
// where.
// +kubebuilder:validation:XValidation:rule=`self.driver == 's3' ? has(self.region) : true`,message=`The s3 driver signs for a region: name it.`
// +kubebuilder:validation:XValidation:rule=`has(self.credential) && self.credential == 'accountKey' ? self.driver == 'azureBlob' : true`,message=`Only the azureBlob driver takes an account key.`
// +kubebuilder:validation:XValidation:rule=`has(self.addressing) ? self.driver == 's3' : true`,message=`Only the s3 driver has an addressing style.`
type ObjectBucket struct {
	// How the s3 driver addresses the bucket: by path or by host name.
	// +kubebuilder:validation:Enum="path";"virtualHosted"
	// +optional
	Addressing string `json:"addressing,omitempty"`
	// The bucket (or container).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Bucket string `json:"bucket,omitempty"`
	// The key the reader holds for the bucket: a client identity (identity, the default), or a key of the whole
	// account (accountKey, azureBlob only).
	// +kubebuilder:validation:Enum="identity";"accountKey"
	// +optional
	Credential string `json:"credential,omitempty"`
	// The backend kind: s3, azureBlob or gcs.
	// +kubebuilder:validation:Enum="s3";"azureBlob";"gcs"
	// +required
	Driver string `json:"driver,omitempty"`
	// HTTPS origin of the object storage.
	// +kubebuilder:validation:Pattern=`^https://([a-zA-Z0-9.-]+|\[[a-fA-F0-9:]+\])(:[0-9]{1,5})?$`
	// +kubebuilder:validation:MaxLength=512
	// +required
	Endpoint string `json:"endpoint,omitempty"`
	// The region the s3 driver signs requests for.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Region string `json:"region,omitempty"`
}

// ---
// SubjectReference is a part of the DataSet schema.
type SubjectReference struct {
	// The object's API group and version, such as apps/v1.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	APIVersion string `json:"apiVersion,omitempty"`
	// The object's kind.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	Kind string `json:"kind,omitempty"`
	// The object's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// DataSetProcedureRef is a part of the DataSet schema.
type DataSetProcedureRef struct {
	// BackupProcedure, a procedure of the DataSet's namespace, or ClusterBackupProcedure.
	// +kubebuilder:validation:Enum="BackupProcedure";"ClusterBackupProcedure"
	// +required
	Kind string `json:"kind,omitempty"`
	// The procedure's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// DataSetRestoreTest is a part of the DataSet schema.
type DataSetRestoreTest struct {
	// How often the restore is tested, daily or weekly; the tier's when unset.
	// +kubebuilder:validation:Enum="24h";"168h"
	// +optional
	Interval string `json:"interval,omitempty"`
	// Tables (schema.table, lower case) that a restored copy must hold rows in.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	RequireTables []DataSetRestoreTestRequireTable `json:"requireTables,omitempty"`
}

// ---
// DataSetRestoreTestRequireTable is a part of the DataSet schema.
// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_]{0,62}\.[a-z_][a-z0-9_]{0,62}$`
type DataSetRestoreTestRequireTable string

// ---
// DataSetStatus is a part of the DataSet schema.
type DataSetStatus struct {
	// The data set's conditions, Ready among them.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []Condition `json:"conditions,omitempty"`
	// Registration decisions from the enrollment controller. Execution checks the current policy and grants.
	// +optional
	Enrollment *DataSetEnrollment `json:"enrollment,omitempty"`
	// What the platform observes of an External data set's points, which someone else makes: where they lie, how many
	// there are, how old the newest is and what their maker's schedule says. Never a lock or a copy of the platform's.
	// +optional
	External *DataSetExternal `json:"external,omitempty"`
	// The data set's newest backup Job as the controller saw it; never data, keys or tool output.
	// +optional
	LastBackup *DataSetLastBackup `json:"lastBackup,omitempty"`
	// What the reader found of the data set in each location; no object key.
	// +listType=map
	// +listMapKey=name
	// +optional
	Locations []DataSetLocation `json:"locations,omitempty"`
	// When the next scheduled run is due and the tier rule that decides it: the tier, its cadence as the tier names
	// it and, for a restore test, the rule's number in the tier's restoreTests (from 1) and the points it selects.
	// +optional
	NextBackup *DataSetNextBackup `json:"nextBackup,omitempty"`
	// When the next scheduled run is due and the tier rule that decides it: the tier, its cadence as the tier names
	// it and, for a restore test, the rule's number in the tier's restoreTests (from 1) and the points it selects.
	// +optional
	NextRestoreTest *DataSetNextBackup `json:"nextRestoreTest,omitempty"`
	// True while the coordinator starts no scheduled backup or restore test (--periodic-runs=false): only a request or
	// a change test starts one, so no next run is due. Unset otherwise.
	// +optional
	OnDemand bool `json:"onDemand,omitempty"`
	// The generation the status is of.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// How often each selection of the tier's restore-test rules is tested at each site they name, the shortest cadence
	// of each, where they select more than the newest point or name a site; unset otherwise.
	// +kubebuilder:validation:MaxItems=96
	// +listType=atomic
	// +optional
	RestoreTestCadences []DataSetRestoreTestCadence `json:"restoreTestCadences,omitempty"`
	// The selections of the tier's restore-test rules that cannot be tested now, and why.
	// +kubebuilder:validation:MaxItems=96
	// +listType=atomic
	// +optional
	UnavailableRestoreTests []DataSetUnavailableRestoreTest `json:"unavailableRestoreTests,omitempty"`
	// The newest scheduled backup the platform refused to start, such as under an exceeded quota that refuses
	// captures, until one starts again.
	// +optional
	RefusedBackup *DataSetRefusedRun `json:"refusedBackup,omitempty"`
	// The newest scheduled restore test the cluster's admission refused to create, until one is admitted again.
	// +optional
	RefusedRestoreTest *DataSetRefusedRun `json:"refusedRestoreTest,omitempty"`
	// The newest finished restores of the data set, oldest first: restore tests and restores a person asked for,
	// with who asked or which tier rule, the point, how it ended, how long it took and how old the data was. Beside
	// the newest 10 it keeps the newest restore test, of each selection and site, and the newest restore of a person when they are older. They
	// stay when their Restores are deleted; the journal keeps the full records.
	// +kubebuilder:validation:MaxItems=110
	// +listType=atomic
	// +optional
	Restores []DataSetRestore `json:"restores,omitempty"`
	// A backup slot held up by an unfinished earlier run of the data set (blockedBy, a Backup): the current slot
	// while its Backup waits (waitingSlot), or the newest slot that passed without one (skippedSlot).
	// +optional
	SkippedSlot *DataSetSkippedSlot `json:"skippedSlot,omitempty"`
	// What the repositories hold of the data set and the quota that binds it, as the coordinator reads them from the
	// reader's measurements.
	// +optional
	Storage *DataSetStorage `json:"storage,omitempty"`
	// When the coordinator first saw the subject report Ready (its Ready condition's lastTransitionTime, else when it
	// saw it). Once set it stays: from then on a scheduled backup never waits for the subject, so one of a subject that
	// is not Ready fails as any backup does. Without it only the first slot waits, ending as SubjectNotReady when it
	// passes first.
	// +kubebuilder:validation:Format=date-time
	// +optional
	SubjectReadySince string `json:"subjectReadySince,omitempty"`
	// A backup slot held up by an unfinished earlier run of the data set (blockedBy, a Backup): the current slot
	// while its Backup waits (waitingSlot), or the newest slot that passed without one (skippedSlot).
	// +optional
	WaitingSlot *DataSetSkippedSlot `json:"waitingSlot,omitempty"`
}

// ---
// Condition is a part of the DataSet schema.
type Condition struct {
	// When the condition's status last changed.
	// +kubebuilder:validation:Format=date-time
	// +required
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
	// What the condition says, in words for people.
	// +kubebuilder:validation:MaxLength=32768
	// +required
	Message string `json:"message,omitempty"`
	// The generation the status is of.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Why the condition has its status, in a form for programs to match.
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Reason string `json:"reason,omitempty"`
	// Whether the condition holds: True, False or Unknown.
	// +kubebuilder:validation:Enum="True";"False";"Unknown"
	// +required
	Status string `json:"status,omitempty"`
	// What the condition is about, such as Ready.
	// +kubebuilder:validation:MaxLength=316
	// +required
	Type string `json:"type,omitempty"`
}

// Registration decisions from the enrollment controller. Execution checks the current policy and grants.
type DataSetEnrollment struct {
	// The binding the policy's subject entry names.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	BindingRef string `json:"bindingRef,omitempty"`
	// The generation the status is of.
	// +required
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The BackupEnrollmentPolicy that registered the data set.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Policy string `json:"policy,omitempty"`
	// The enrollment's decision: Registered when exactly one policy selects the subject and registers it, otherwise
	// why not, such as Unmatched, Ambiguous, Disabled, NameConflict or SubjectReplaced.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=80
	// +required
	State string `json:"state,omitempty"`
	// The UID of the subject as the enrollment found it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	SubjectUID string `json:"subjectUID,omitempty"`
	// The tier the policy or an annotation assigned.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Tier string `json:"tier,omitempty"`
}

// The data set's newest backup Job as the controller saw it; never data, keys or tool output.
type DataSetLastBackup struct {
	// the step the backup failed at
	// +optional
	Failed string `json:"failed,omitempty"`
	// When it ended.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Finished string `json:"finished,omitempty"`
	// The backup Job's name.
	// +required
	Job string `json:"job,omitempty"`
	// Whether the backup runs, succeeded or failed.
	// +kubebuilder:validation:Enum="Running";"Succeeded";"Failed"
	// +required
	Phase string `json:"phase,omitempty"`
	// the backup's run, as in the bucket
	// +optional
	Run string `json:"run,omitempty"`
	// the backup's payload in bytes
	// +optional
	Size int64 `json:"size,omitempty"`
	// When it started.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Started string `json:"started,omitempty"`
}

// ---
// DataSetLocation is a part of the DataSet schema.
type DataSetLocation struct {
	// Presence of the newest published run's required parts in this site's current listing.
	// +optional
	LatestPoint *DataSetLocationLatestPoint `json:"latestPoint,omitempty"`
	// kind (shorter, longer, mode, legal_hold) => objects whose lock is not their repository's
	// +optional
	LockWrong map[string]int64 `json:"lockWrong,omitempty"`
	// the region
	// +required
	Name string `json:"name,omitempty"`
	// when its newest complete backup was stored
	// +kubebuilder:validation:Format=date-time
	// +optional
	Newest string `json:"newest,omitempty"`
	// that backup's run
	// +optional
	Run string `json:"run,omitempty"`
}

// Presence of the newest published run's required parts in this site's current listing.
type DataSetLocationLatestPoint struct {
	// The run, by its time in UTC as yyyymmddthhmmssz.
	// +kubebuilder:validation:Pattern=`^[0-9]{8}t[0-9]{6}z$`
	// +required
	Run string `json:"run,omitempty"`
	// How the run's copy stands in the listing. Visible: the listing holds every part its manifest names, at its
	// size, and every part of each object it references. MissingParts: the manifest names a part the listing lacks or
	// holds at another size. Unverified: the manifest could not be read, or how many parts a referenced object has is
	// unknown or disputed.
	// +kubebuilder:validation:Enum="Visible";"MissingParts";"Unverified"
	// +required
	State string `json:"state,omitempty"`
}

// When the next scheduled run is due and the tier rule that decides it: the tier, its cadence as the tier names
// it and, for a restore test, the rule's number in the tier's restoreTests (from 1) and the points it selects.
type DataSetNextBackup struct {
	// When the run is due.
	// +kubebuilder:validation:Format=date-time
	// +required
	At string `json:"at,omitempty"`
	// The cadence as the tier names it.
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=16
	// +required
	Every string `json:"every,omitempty"`
	// A restore test's rule: its number in the tier's restoreTests, from 1.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Rule int `json:"rule,omitempty"`
	// A restore test's rule: the points it selects, such as latest.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Select string `json:"select,omitempty"`
	// A restore test's rule: the site whose copy it reads, where it names one.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Site string `json:"site,omitempty"`
	// The tier whose rule decides it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Tier string `json:"tier,omitempty"`
}

// A backup slot held up by an unfinished earlier run of the data set (blockedBy, a Backup): the current slot
// while its Backup waits (waitingSlot), or the newest slot that passed without one (skippedSlot).
type DataSetSkippedSlot struct {
	// The Backup whose unfinished run holds the slot up.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	BlockedBy string `json:"blockedBy,omitempty"`
	// The slot's time.
	// +kubebuilder:validation:Format=date-time
	// +required
	Slot string `json:"slot,omitempty"`
}

// DataSetRefusedRun is a scheduled run that was refused: its slot, its tier rule (from 1) for a restore test, why in
// the platform's failure class and the refusal's own message.
type DataSetRefusedRun struct {
	// The slot the refused run was due at.
	// +kubebuilder:validation:Format=date-time
	// +required
	Slot string `json:"slot,omitempty"`
	// A restore test's rule: its number in the tier's restoreTests, from 1.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Rule int `json:"rule,omitempty"`
	// Why it was refused, as a class of yoink's failure catalog, such as StorageQuotaExceeded.
	// +kubebuilder:validation:MaxLength=128
	// +required
	Class string `json:"class,omitempty"`
	// The refusal's own message.
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Message string `json:"message,omitempty"`
}

// DataSetExternal is what the platform observes of an External data set's points.
type DataSetExternal struct {
	// When the points were last listed with success.
	// +kubebuilder:validation:Format=date-time
	// +optional
	LastListed string `json:"lastListed,omitempty"`
	// Why the newest listing failed, in the listing's own words without an object key; unset after one that
	// succeeded. What the status shows is the last successful listing's meanwhile.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	ListError string `json:"listError,omitempty"`
	// When the newest point was made.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Newest string `json:"newest,omitempty"`
	// The newest ready point's name at its maker's, which a tier's restore test of the latest point restores.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	NewestPoint string `json:"newestPoint,omitempty"`
	// When the oldest point was made.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Oldest string `json:"oldest,omitempty"`
	// How many points the listing holds.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Points int64 `json:"points,omitempty"`
	// How many points two listings in a row lacked before the time their maker said they expire.
	// +kubebuilder:validation:Minimum=0
	// +optional
	RemovedEarly int64 `json:"removedEarly,omitempty"`
	// When a listing last detected an increase in the early removal count.
	// +kubebuilder:validation:Format=date-time
	// +optional
	LastRemovedEarly string `json:"lastRemovedEarly,omitempty"`
	// What the points belong to at their maker's.
	// +optional
	Resource *DataSetExternalResource `json:"resource,omitempty"`
	// The copies restores of the data set's points made that are not dealt with: not released, and reachable
	// publicly, not released after a release was due, or left by a Restore that was deleted before it ended. They
	// come from the journal's ledger of copies, so they stay when their Restores are deleted, until a release or a close is
	// recorded or a person confirms that the copy is gone (the DataSet's annotation
	// yoink-backup.org/external-copies-gone, which names the copies).
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	OpenCopies []DataSetExternalCopy `json:"openCopies,omitempty"`
	// The schedule the points' maker follows, as it reports it; the platform never sets it.
	// +optional
	Schedule *DataSetExternalSchedule `json:"schedule,omitempty"`
	// The bytes the points' maker reports for the listed points together. They count toward no quota.
	// +kubebuilder:validation:Minimum=0
	// +optional
	StoredBytes int64 `json:"storedBytes,omitempty"`
}

// DataSetExternalResource is what an External data set's points belong to at their maker's.
type DataSetExternalResource struct {
	// The maker's name of the resource the points are of.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ID string `json:"id,omitempty"`
	// Where the points lie, as their maker says: its region, or the site of an observed bucket.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Location string `json:"location,omitempty"`
}

// DataSetExternalSchedule is the schedule an External data set's points are made on, as their maker reports it.
type DataSetExternalSchedule struct {
	// Whether the maker's schedule is switched off.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
	// Between two points.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(m|h|d)$`
	// +optional
	Every string `json:"every,omitempty"`
	// How long the maker keeps a point.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(m|h|d)$`
	// +optional
	Retention string `json:"retention,omitempty"`
}

// DataSetStorage is what the repositories hold of a data set and the quotas that apply to it.
type DataSetStorage struct {
	// When the sizes were measured: the oldest listing among the data set's repositories.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Measured string `json:"measured,omitempty"`
	// The bytes the platform's repositories hold of the data set, all copies at all sites, as stored (compressed and
	// encrypted). Places of class External do not count.
	// +required
	StoredBytes int64 `json:"storedBytes"`
	// The bytes the data set's newest complete point captured, before compression and encryption.
	// +optional
	LogicalBytes int64 `json:"logicalBytes,omitempty"`
	// The stored bytes expected once as much expires as is written.
	// +required
	ProjectedBytes int64 `json:"projectedBytes"`
	// The bytes per place: a site and one of its repositories.
	// +kubebuilder:validation:MaxItems=256
	// +listType=atomic
	// +optional
	Locations []DataSetStorageLocation `json:"locations,omitempty"`
	// The quotas that apply to the data set, per level its most restrictive, the cluster's first; none when it is
	// unlimited.
	// +kubebuilder:validation:MaxItems=3
	// +listType=map
	// +listMapKey=level
	// +optional
	Quotas []DataSetStorageQuota `json:"quotas,omitempty"`
	// Why the platform refuses the data set's new captures now: the exceeded quotas whose enforcement is Refuse.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	CaptureRefused string `json:"captureRefused,omitempty"`
}

// DataSetStorageLocation is what one place holds of a data set.
type DataSetStorageLocation struct {
	// The site, or for class External where the points' maker says they lie.
	// +required
	Name string `json:"name,omitempty"`
	// The repository: the BackupStore's name. Unset for class External.
	// +optional
	Repository string `json:"repository,omitempty"`
	// Whose the bytes are. Sealed: the platform's own repositories', which quotas count. External: points the
	// platform observes but did not make, which count toward no quota.
	// +kubebuilder:validation:Enum="Sealed";"External"
	// +kubebuilder:default="Sealed"
	// +optional
	Class string `json:"class,omitempty"`
	// The bytes the place holds of the data set, as stored.
	// +required
	StoredBytes int64 `json:"storedBytes"`
	// The bytes the data set's newest complete point there captured.
	// +optional
	LogicalBytes int64 `json:"logicalBytes,omitempty"`
	// The stored bytes expected there once as much expires as is written.
	// +optional
	ProjectedBytes int64 `json:"projectedBytes,omitempty"`
	// When the place was listed.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Measured string `json:"measured,omitempty"`
}

// DataSetStorageQuota is one quota that applies to a data set, with its scope's use.
type DataSetStorageQuota struct {
	// Whose quota it is: the cluster's, a namespace's (both BackupQuotas) or the data set's own (spec.quota).
	// +kubebuilder:validation:Enum="Cluster";"Namespace";"DataSet"
	// +required
	Level string `json:"level,omitempty"`
	// The BackupQuota's name; unset for the data set's own quota.
	// +optional
	Name string `json:"name,omitempty"`
	// The quota's limit in stored bytes.
	// +required
	LimitBytes int64 `json:"limitBytes"`
	// The stored bytes of the quota's scope: the cluster's, the namespace's or the data set's.
	// +required
	UsedBytes int64 `json:"usedBytes"`
	// The scope's stored bytes expected once as much expires as is written.
	// +required
	ProjectedBytes int64 `json:"projectedBytes"`
	// The quota's enforcement: Warn only reports, Refuse also refuses new captures while the quota is exceeded.
	// +kubebuilder:validation:Enum="Warn";"Refuse"
	// +required
	Enforcement string `json:"enforcement,omitempty"`
	// Where the scope's stored bytes stand against the limit: Ok, Warning once at most a fifth of it is left, or
	// Exceeded at the limit.
	// +kubebuilder:validation:Enum="Ok";"Warning";"Exceeded"
	// +required
	State string `json:"state,omitempty"`
	// Whether this quota binds: it has the least room left among those that apply.
	// +optional
	Binding bool `json:"binding,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &DataSet{}, &DataSetList{})
}

// DataSetExternalCopy is a copy a restore of an external point made that is not dealt with.
type DataSetExternalCopy struct {
	// The name the platform gave the copy.
	// +kubebuilder:validation:MaxLength=63
	// +required
	CopyName string `json:"copyName"`
	// When the restore finished; unset while it runs, or when its Restore was deleted before it ended.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Finished string `json:"finished,omitempty"`
	// The copy's name at its maker's, when the restore reported it or a listing found it.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	ID string `json:"id,omitempty"`
	// Since when the copy counts as reachable publicly; unset for a copy shown reachable only privately.
	// +kubebuilder:validation:Format=date-time
	// +optional
	PublicSince string `json:"publicSince,omitempty"`
	// Since when a step's state showed the copy reachable publicly, while no later one showed it private.
	// +kubebuilder:validation:Format=date-time
	// +optional
	ExposedSince string `json:"exposedSince,omitempty"`
	// True while the copy's access list admits only the policy's allowed addresses.
	// +optional
	Restricted bool `json:"restricted,omitempty"`
	// When the policy's listing last showed the copy, and the copy's ID there.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Observed string `json:"observed,omitempty"`
	// The copy's ID in that listing.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	ObservedID string `json:"observedID,omitempty"`
	// Since when the policy's listing shows the copy admitting addresses beyond the allowed ones.
	// +kubebuilder:validation:Format=date-time
	// +optional
	ObservedExposedSince string `json:"observedExposedSince,omitempty"`
	// How long the listing showed it so in stretches a later listing ended.
	// +optional
	ObservedExposedSeconds int64 `json:"observedExposedSeconds,omitempty"`
	// When the newest reading of the copy by the procedure's access action ended.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Accessed string `json:"accessed,omitempty"`
	// Why that reading told nothing of the copy, which counts as exposed; unset for a reading of the copy.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	AccessUnknown string `json:"accessUnknown,omitempty"`
	// The Restore's name.
	// +kubebuilder:validation:MaxLength=253
	// +required
	Restore string `json:"restore"`
	// The Restore's UID.
	// +kubebuilder:validation:MaxLength=64
	// +required
	UID string `json:"uid"`
	// Why the copy may still exist at the points' maker.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Unreleased string `json:"unreleased,omitempty"`
}

// DataSetRestore is one finished restore of the data set: a restore test, a restore a person asked for or a
// replacement check.
type DataSetRestore struct {
	// "replacement" for a replacement check: a restore test of an older point with the procedure that replaces its frozen
	// one, whose series carry type="replacement", apart from the restore tests'. "olderPoint" for a restore test a person
	// asked for whose point was not the newest one at the request, which has no series.
	// +kubebuilder:validation:Enum="replacement";"olderPoint"
	// +optional
	Check string `json:"check,omitempty"`
	// Its outcome's class: Verified or RestoredNothing for a restore test that succeeded, Stopped, or the failure's
	// class in the failure catalog. Unset for a restore shown by a version that did not write it.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Class string `json:"class,omitempty"`
	// The copy the restore made: a separate copy's new store, or an external point's copy at its maker's.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Copy string `json:"copy,omitempty"`
	// How old the restored data was when the restore was requested, from the point's time.
	// +optional
	DataAgeSeconds *int64 `json:"dataAgeSeconds,omitempty"`
	// How long an external point's copy admitted addresses beyond the allowed ones, all stretches summed.
	// +optional
	ExposedSeconds *int64 `json:"exposedSeconds,omitempty"`
	// When it ended.
	// +kubebuilder:validation:Format=date-time
	// +required
	Finished string `json:"finished"`
	// drill, beside or into.
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Mode string `json:"mode,omitempty"`
	// How it ended: Succeeded, Failed or Stopped.
	// +kubebuilder:validation:MaxLength=32
	// +required
	Phase string `json:"phase"`
	// The point restored: its ID, or an external point's name at its maker's.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Point string `json:"point,omitempty"`
	// Why the person asked for it.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Reason string `json:"reason,omitempty"`
	// When a release removed an external point's copy.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Released string `json:"released,omitempty"`
	// The person who asked for it; unset for a tier's restore test.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	RequestedBy string `json:"requestedBy,omitempty"`
	// The Restore's name.
	// +kubebuilder:validation:MaxLength=253
	// +required
	Restore string `json:"restore"`
	// How long it took, from its request to its end.
	// +optional
	Seconds *int64 `json:"seconds,omitempty"`
	// What a scheduled restore test selected, where that was more than the newest point: latest, oldest or random;
	// several where they came to the same point.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=32
	// +listType=atomic
	// +optional
	Selects []string `json:"selects,omitempty"`
	// The site whose copy a scheduled restore test read, where its rule names one.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Site string `json:"site,omitempty"`
	// The tier whose recovery targets it is held to: the rule's of a scheduled restore test, else the data set's.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Tier string `json:"tier,omitempty"`
	// Why an external point's copy may still exist at the points' maker.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Unreleased string `json:"unreleased,omitempty"`
}

// DataSetRestoreTestCadence is how often the tier's rules test one selection of a data set's points.
type DataSetRestoreTestCadence struct {
	// The rules' cadence as the tier names it.
	// +kubebuilder:validation:MaxLength=16
	// +required
	Every string `json:"every,omitempty"`
	// The selection: latest, oldest or random.
	// +kubebuilder:validation:MaxLength=32
	// +required
	Select string `json:"select,omitempty"`
	// The site whose copy is tested, where the rules name one.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Site string `json:"site,omitempty"`
	// The tier.
	// +kubebuilder:validation:MaxLength=253
	// +required
	Tier string `json:"tier,omitempty"`
}

// DataSetUnavailableRestoreTest is a selection of a tier's restore-test rule that cannot be tested now.
type DataSetUnavailableRestoreTest struct {
	// Why, in words.
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Message string `json:"message,omitempty"`
	// NoEligiblePoint, PickFailed or UnsupportedSelection.
	// +kubebuilder:validation:MaxLength=32
	// +required
	Reason string `json:"reason,omitempty"`
	// The tier's rule, from 1.
	// +required
	Rule int64 `json:"rule,omitempty"`
	// The selection.
	// +kubebuilder:validation:MaxLength=32
	// +required
	Select string `json:"select,omitempty"`
	// The site whose copy the rule tests, where it names one.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Site string `json:"site,omitempty"`
}
