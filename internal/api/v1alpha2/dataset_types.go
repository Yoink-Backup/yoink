package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// One data set of the backup platform, named after its store: the overrides of its tier's defaults, which the
// consumer's chart renders, and the status the controller writes (its schedules, its last backup and restore
// test).
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=datasets,singular=dataset
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Tier",type=string,JSONPath=`.status.tier`
// +kubebuilder:printcolumn:name="Interval",type=string,JSONPath=`.status.interval`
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

	// +required
	Spec DataSetSpec `json:"spec"`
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
// +kubebuilder:validation:XValidation:rule=`has(self.subjectRef) == has(self.procedureRef) && (!has(self.inputs) || has(self.subjectRef))`,message=`Bind a subject and procedure together before declaring inputs.`
// +kubebuilder:validation:XValidation:rule=`!has(self.subjectRef) || !(has(self.interval) || has(self.restoreTest))`,message=`A procedure-bound DataSet uses platform policy and procedure inputs.`
type DataSetSpec struct {
	// How the seal compresses this DataSet's points, within its tier's range; the procedure's, else the tier's default,
	// when unset.
	// +optional
	Compression *Compression `json:"compression,omitempty"`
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
	// +required
	ProcedureRef DataSetProcedureRef `json:"procedureRef"`
	// +optional
	RestoreTest *DataSetRestoreTest `json:"restoreTest,omitempty"`
	// +required
	SubjectRef SubjectReference `json:"subjectRef"`
}

// ---
// SubjectReference is a part of the DataSet schema.
type SubjectReference struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	APIVersion string `json:"apiVersion,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// DataSetProcedureRef is a part of the DataSet schema.
type DataSetProcedureRef struct {
	// +kubebuilder:validation:Enum="BackupProcedure";"ClusterBackupProcedure"
	// +required
	Kind string `json:"kind,omitempty"`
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
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []Condition `json:"conditions,omitempty"`
	// Registration decisions from the enrollment controller. Execution checks the current policy and grants.
	// +optional
	Enrollment *DataSetEnrollment `json:"enrollment,omitempty"`
	// +optional
	Interval string `json:"interval,omitempty"`
	// +optional
	Kind string `json:"kind,omitempty"`
	// The data set's newest backup Job as the controller saw it; never data, keys or tool output.
	// +optional
	LastBackup *DataSetLastBackup `json:"lastBackup,omitempty"`
	// The data set's newest restore-test Job as the controller saw it; never data, keys or tool output.
	// +optional
	LastRestoreTest *DataSetLastRestoreTest `json:"lastRestoreTest,omitempty"`
	// What the age reader found of the data set in each location; no object key.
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
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	RestoreTestSchedule string `json:"restoreTestSchedule,omitempty"`
	// +optional
	Schedule string `json:"schedule,omitempty"`
	// A backup slot held up by an unfinished earlier run of the data set (blockedBy, a Backup): the current slot
	// while its Backup waits (waitingSlot), or the newest slot that passed without one (skippedSlot).
	// +optional
	SkippedSlot *DataSetSkippedSlot `json:"skippedSlot,omitempty"`
	// What the data set's store serves and keeps beside it, for a kind whose store keeps restore copies, as the
	// platform reads it from what the store declares and requests, never from a status the store's provisioner
	// writes. Database names only.
	// +optional
	Store *DataSetStore `json:"store,omitempty"`
	// +optional
	Tier string `json:"tier,omitempty"`
	// A backup slot held up by an unfinished earlier run of the data set (blockedBy, a Backup): the current slot
	// while its Backup waits (waitingSlot), or the newest slot that passed without one (skippedSlot).
	// +optional
	WaitingSlot *DataSetSkippedSlot `json:"waitingSlot,omitempty"`
}

// ---
// Condition is a part of the DataSet schema.
type Condition struct {
	// +kubebuilder:validation:Format=date-time
	// +required
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
	// +kubebuilder:validation:MaxLength=32768
	// +required
	Message string `json:"message,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Reason string `json:"reason,omitempty"`
	// +kubebuilder:validation:Enum="True";"False";"Unknown"
	// +required
	Status string `json:"status,omitempty"`
	// +kubebuilder:validation:MaxLength=316
	// +required
	Type string `json:"type,omitempty"`
}

// Registration decisions from the enrollment controller. Execution checks the current policy and grants.
type DataSetEnrollment struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	BindingRef string `json:"bindingRef,omitempty"`
	// +required
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Policy string `json:"policy,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=80
	// +required
	State string `json:"state,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	SubjectUID string `json:"subjectUID,omitempty"`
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
	// +kubebuilder:validation:Format=date-time
	// +optional
	Finished string `json:"finished,omitempty"`
	// +required
	Job string `json:"job,omitempty"`
	// +kubebuilder:validation:Enum="Running";"Succeeded";"Failed"
	// +required
	Phase string `json:"phase,omitempty"`
	// the backup's run, as in the bucket
	// +optional
	Run string `json:"run,omitempty"`
	// the backup's payload in bytes
	// +optional
	Size int64 `json:"size,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +optional
	Started string `json:"started,omitempty"`
}

// The data set's newest restore-test Job as the controller saw it; never data, keys or tool output.
type DataSetLastRestoreTest struct {
	// the backup it restored
	// +optional
	Backup string `json:"backup,omitempty"`
	// the checks that failed
	// +optional
	Failed string `json:"failed,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +optional
	Finished string `json:"finished,omitempty"`
	// +required
	Job string `json:"job,omitempty"`
	// +kubebuilder:validation:Enum="Running";"Succeeded";"Failed"
	// +required
	Phase string `json:"phase,omitempty"`
	// the restore test's run, as in its record
	// +optional
	Run string `json:"run,omitempty"`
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
	// +kubebuilder:validation:Pattern=`^[0-9]{8}t[0-9]{6}z$`
	// +required
	Run string `json:"run,omitempty"`
	// +kubebuilder:validation:Enum="Visible";"MissingParts";"Unverified"
	// +required
	State string `json:"state,omitempty"`
}

// When the next scheduled run is due and the tier rule that decides it: the tier, its cadence as the tier names
// it and, for a restore test, the rule's number in the tier's restoreTests (from 1) and the points it selects.
type DataSetNextBackup struct {
	// +kubebuilder:validation:Format=date-time
	// +required
	At string `json:"at,omitempty"`
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=16
	// +required
	Every string `json:"every,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +optional
	Rule int `json:"rule,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Select string `json:"select,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Tier string `json:"tier,omitempty"`
}

// A backup slot held up by an unfinished earlier run of the data set (blockedBy, a Backup): the current slot
// while its Backup waits (waitingSlot), or the newest slot that passed without one (skippedSlot).
type DataSetSkippedSlot struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	BlockedBy string `json:"blockedBy,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +required
	Slot string `json:"slot,omitempty"`
}

// What the data set's store serves and keeps beside it, for a kind whose store keeps restore copies, as the
// platform reads it from what the store declares and requests, never from a status the store's provisioner
// writes. Database names only.
type DataSetStore struct {
	// The restore copies the store keeps beside its declared database.
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=database
	// +optional
	Copies []DataSetStoreCopy `json:"copies,omitempty"`
	// the database the store declares
	// +optional
	Declared string `json:"declared,omitempty"`
	// The release of a copy the store follows, until a later one.
	// +optional
	Release *DataSetStoreRelease `json:"release,omitempty"`
	// the database the store serves: the declared one, a copy, or unknown while the store does not say (its Synced
	// condition is not True)
	// +optional
	Served string `json:"served,omitempty"`
}

// ---
// DataSetStoreCopy is a part of the DataSet schema.
type DataSetStoreCopy struct {
	// the restore's request, from the copy's name
	// +kubebuilder:validation:Format=date-time
	// +optional
	Created string `json:"created,omitempty"`
	// +required
	Database string `json:"database,omitempty"`
	// its database and the store's user's privilege on it exist
	// +optional
	Ready bool `json:"ready,omitempty"`
}

// The release of a copy the store follows, until a later one.
type DataSetStoreRelease struct {
	// +required
	Database string `json:"database,omitempty"`
	// +kubebuilder:validation:Enum="Adopting";"Deleting";"Released"
	// +required
	State string `json:"state,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &DataSet{}, &DataSetList{})
}
