package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// A request to restore a recovery point of a data set of this namespace, in one mode: drill, into a throwaway target
// that reaches nothing, which it verifies and removes; beside, into a new copy next to the live data; into, into
// another existing, empty store of the namespace after a final point of the data set, or with spec.import a point of
// another cluster's data set into this data set's own store; recover, over the data set's own store after a final
// point and a drill of the chosen point. The coordinator's scheduler creates the drills of the tier's restore tests;
// a person creates the others with their own token, so that the cluster's access rules decide and its audit log names
// them. Its status shows the restore's steps and its outcome.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=restores,singular=restore
// +kubebuilder:metadata:annotations="backup.yoink-backup.org/condition-types=Succeeded"
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Data set",type=string,JSONPath=`.spec.dataSetRef.name`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Backup",type=string,JSONPath=`.status.backup`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Restore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec RestoreSpec `json:"spec"`
	// +optional
	Status *RestoreStatus `json:"status,omitempty"`
}

// RestoreList is a list of Restore objects.
//
// +kubebuilder:object:root=true
type RestoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []Restore `json:"items"`
}

// ---
// RestoreSpec is a part of the Restore schema.
// +kubebuilder:validation:XValidation:rule=`(has(self.dataSetRef) ? has(oldSelf.dataSetRef) && self.dataSetRef == oldSelf.dataSetRef : !has(oldSelf.dataSetRef)) && (has(self.authorization) ? has(oldSelf.authorization) && self.authorization == oldSelf.authorization : !has(oldSelf.authorization)) && (has(self.recoveryPointRef) ? has(oldSelf.recoveryPointRef) && self.recoveryPointRef == oldSelf.recoveryPointRef : !has(oldSelf.recoveryPointRef)) && (has(self.target) ? has(oldSelf.target) && self.target == oldSelf.target : !has(oldSelf.target)) && (has(self.dataSet) ? has(oldSelf.dataSet) && self.dataSet == oldSelf.dataSet : !has(oldSelf.dataSet)) && (has(self.kind) ? has(oldSelf.kind) && self.kind == oldSelf.kind : !has(oldSelf.kind)) && (has(self.mode) ? has(oldSelf.mode) && self.mode == oldSelf.mode : !has(oldSelf.mode)) && (has(self.requestedBy) ? has(oldSelf.requestedBy) && self.requestedBy == oldSelf.requestedBy : !has(oldSelf.requestedBy)) && (has(self.reason) ? has(oldSelf.reason) && self.reason == oldSelf.reason : !has(oldSelf.reason)) && (has(self.from) ? has(oldSelf.from) && self.from == oldSelf.from : !has(oldSelf.from)) && (has(self.at) ? has(oldSelf.at) && self.at == oldSelf.at : !has(oldSelf.at)) && (has(self.schedule) ? has(oldSelf.schedule) && self.schedule == oldSelf.schedule : !has(oldSelf.schedule)) && (has(self.replacementCheck) ? has(oldSelf.replacementCheck) && self.replacementCheck == oldSelf.replacementCheck : !has(oldSelf.replacementCheck)) && (has(self.changeTest) ? has(oldSelf.changeTest) && self.changeTest == oldSelf.changeTest : !has(oldSelf.changeTest)) && (has(self.import) ? has(oldSelf.import) : !has(oldSelf.import)) && (has(self.finalPoint) ? has(oldSelf.finalPoint) && self.finalPoint == oldSelf.finalPoint : !has(oldSelf.finalPoint)) && (!has(oldSelf.stop) || (has(self.stop) && self.stop == oldSelf.stop))`,message=`a Restore's request does not change once it is made; a stop is added once`
// +kubebuilder:validation:XValidation:rule=`!has(self.stop) || has(self.dataSetRef)`,message=`only a procedure Restore, which the coordinator runs, can be stopped`
// +kubebuilder:validation:XValidation:rule=`!has(self.stop) || oldSelf.hasValue()`,message=`a Restore is stopped once it runs, never made stopped`,optionalOldSelf=true
// +kubebuilder:validation:XValidation:rule=`!has(self.schedule) || (has(self.dataSetRef) && self.mode == 'drill')`,message=`only a procedure restore test names the tier rule that scheduled it`
// +kubebuilder:validation:XValidation:rule=`!has(self.changeTest) || (has(self.dataSetRef) && (self.mode == 'drill' || self.mode == 'recover') && !has(self.schedule) && !has(self.replacementCheck))`,message=`only a procedure restore test or fixture recover the coordinator starts for a changed procedure names that change, and nothing else that started it`
// +kubebuilder:validation:XValidation:rule=`!has(self.kind) && !has(self.dataSet) && !has(self.at) && !has(self.from) && !has(self.requestedBy) && has(self.recoveryPointRef) != (self.mode == 'into') && has(self.target) == (self.mode == 'into' && !has(self.import)) && (!has(self.import) || self.mode == 'into')`,message=`A Restore names a DataSet and either its recovery point (drill, beside), its target (into) or an import (into the DataSet's own store); the earlier engine's fields stay on its retained Restores only.`
// +kubebuilder:validation:XValidation:rule=`oldSelf.hasValue() || self.mode == 'drill' || (has(self.reason) && self.reason.trim().size() > 0)`,message=`A new restore beside the live data, into another store or over its own needs the person's reason.`,optionalOldSelf=true
// +kubebuilder:validation:XValidation:rule=`!has(self.finalPoint) || (has(self.mode) && self.mode == 'recover')`,message=`Only a recover chooses whether it takes a final point.`
// +kubebuilder:validation:XValidation:rule=`has(self.authorization) || oldSelf.hasValue()`,message=`New procedure restores require the source identities and requester recorded during admission.`,optionalOldSelf=true
type RestoreSpec struct {
	// The newest backup that began at or before this time is restored; the newest when unset.
	// +kubebuilder:validation:Format=date-time
	// +optional
	At string `json:"at,omitempty"`
	// Original source and requester recorded by admission. Required on new procedure requests.
	// +optional
	Authorization *RestoreAuthorization `json:"authorization,omitempty"`
	// The earlier engine's data set, kept on its retained Restores only.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	DataSet string `json:"dataSet,omitempty"`
	// The DataSet of this namespace whose point the Restore restores.
	// +required
	DataSetRef RestoreDataSetRef `json:"dataSetRef"`
	// The earlier engine's switch-back or release: the copy it left, kept on its retained Restores only.
	// +kubebuilder:validation:Pattern=`^[a-z0-9_]+_r[0-9]{8}t[0-9]{6}z$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	From string `json:"from,omitempty"`
	// The earlier engine's data set kind, kept on its retained Restores only.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Kind string `json:"kind,omitempty"`
	// drill restores into an isolated target and deletes it; beside restores into a new copy beside the live data;
	// into, where offered, restores into another existing store on a person's request; recover, where offered,
	// overwrites the data set's own subject with the chosen point on a person's request.
	// +kubebuilder:validation:Enum="drill";"beside";"into";"recover"
	// +required
	Mode string `json:"mode,omitempty"`
	// Why the person asked for this restore, in their words; a new restore beside, into or recover needs one.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Reason string `json:"reason,omitempty"`
	// The point to restore (drill, beside, recover, and into without an import).
	// +optional
	RecoveryPointRef *RestoreRecoveryPointRef `json:"recoveryPointRef,omitempty"`
	// The earlier engine's store request's requester, kept on its retained Restores only. A procedure Restore
	// records its requester in authorization.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +optional
	RequestedBy string `json:"requestedBy,omitempty"`
	// A scheduled restore test's: the tier rule that started it, which the coordinator's scheduler records and
	// records the slot, the tier, the rule's number in its restoreTests (from 1), its cadence as the tier names it
	// and the points it selects.
	// +optional
	Schedule *RestoreSchedule `json:"schedule,omitempty"`
	// A replacement check's: the procedure or runtime whose replacement (spec.replaces) the restore test proves on a
	// point it takes over, which only the coordinator records.
	// +optional
	ReplacementCheck *RestoreReplacementCheck `json:"replacementCheck,omitempty"`
	// A change test's: the content digest of the procedure (contentdigest) whose change the restore test proves and
	// the platform image its steps run with, which only the coordinator records when that digest changes.
	// +optional
	ChangeTest *ChangeTest `json:"changeTest,omitempty"`
	// A person's request to stop the run, added once while it runs: the coordinator ends the running step, removes
	// what the run made and records the run as Stopped by them. requestedBy is the person as the API server
	// authenticated them; admission stamps it and refuses another.
	// +optional
	Stop *BackupStop `json:"stop,omitempty"`
	// An into's target: another existing, empty store of the namespace, of a kind the data set's procedure restores
	// into (spec.into), which receives a final point the coordinator takes first. The person needs the right to
	// update both stores; admission records the target it found here, and the coordinator writes into the object of
	// targetUID only.
	// +optional
	Target *RestoreAuthorizationStore `json:"target,omitempty"`
	// An into from another cluster's backups: the ClusterBackupImport that lists the other cluster's data set with this
	// Restore's DataSet, that data set and its point, restored into this DataSet's own store, which must exist and be
	// empty. The person needs the right to update the store and to use the import (verb use on its
	// clusterbackupimports object); no final point is taken.
	// +optional
	Import *RestoreImport `json:"import,omitempty"`
	// A recover's: Take (the default) takes a final point of the subject before it is overwritten, so the recover can
	// be undone; Skip takes none, for a subject that holds nothing to keep, such as an empty volume after a rebuild.
	// +kubebuilder:validation:Enum="Take";"Skip"
	// +optional
	FinalPoint string `json:"finalPoint,omitempty"`
}

// RestoreImport names a ClusterBackupImport, the other cluster's data set it lists and the point of it to restore.
// +kubebuilder:validation:XValidation:rule=`self == oldSelf`,message=`a Restore's import does not change once it is made`
type RestoreImport struct {
	// The ClusterBackupImport's name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
	// The other cluster's data set, <namespace>/<name>, as the import lists it.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=317
	// +required
	DataSet string `json:"dataSet,omitempty"`
	// The point, by its manifest's sha256:<hex>.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=71
	// +required
	Point string `json:"point,omitempty"`
}

// Original source and requester recorded by admission. Required on new procedure requests.
type RestoreAuthorization struct {
	// The cluster the request was made in.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Cluster string `json:"cluster,omitempty"`
	// The DataSet's generation when admission decided.
	// +kubebuilder:validation:Minimum=1
	// +required
	DataSetGeneration int64 `json:"dataSetGeneration,omitempty"`
	// The DataSet's UID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	DataSetUID string `json:"dataSetUID,omitempty"`
	// The person who asked, as the API server authenticated them.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +required
	RequestedBy string `json:"requestedBy,omitempty"`
	// Their UID, where the API server names one.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +optional
	RequesterUID string `json:"requesterUID,omitempty"`
	// The store the Restore restores into, its data set's identity with the cluster and the namespace, and a point
	// of an earlier registration of the same store restores into it again.
	// +optional
	Store *RestoreAuthorizationStore `json:"store,omitempty"`
	// The UID of the store the DataSet protects.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	SubjectUID string `json:"subjectUID,omitempty"`
	// An into's target: another existing, empty store of the namespace, of a kind the data set's procedure restores
	// into (spec.into), which receives a final point the coordinator takes first. The person needs the right to
	// update both stores; admission records the target it found here, and the coordinator writes into the object of
	// targetUID only.
	// +optional
	Target *RestoreAuthorizationStore `json:"target,omitempty"`
	// An into's: the UID of its target store.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	TargetUID string `json:"targetUID,omitempty"`
}

// The store the Restore restores into, its data set's identity with the cluster and the namespace, and a point
// of an earlier registration of the same store restores into it again.
type RestoreAuthorizationStore struct {
	// The store's API version.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=316
	// +required
	APIVersion string `json:"apiVersion,omitempty"`
	// The store's kind.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Kind string `json:"kind,omitempty"`
	// The store's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// RestoreDataSetRef is a part of the Restore schema.
type RestoreDataSetRef struct {
	// The DataSet's name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// RestoreRecoveryPointRef is a part of the Restore schema.
type RestoreRecoveryPointRef struct {
	// The point's ID, sha256:<its manifest's SHA-256>.
	// +kubebuilder:validation:Pattern=`^[^[:space:][:cntrl:]]+$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +required
	ID string `json:"id,omitempty"`
}

// ChangeTest names the content digest a change test proves and the platform image its steps run with: a Restore's
// drill, and for a DataSet of Sealed points the Backup whose fresh point the drill restores.
type ChangeTest struct {
	// The procedure's content digest the coordinator computed when it started the test.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +required
	Digest string `json:"digest"`
	// The platform image, a repository pinned by its sha256 digest, whose program the run's steps run with: the
	// coordinator's change-test image (its flag --change-test-platform-image), else its own.
	// +kubebuilder:validation:Pattern=`^[^@\s]+@sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=512
	// +required
	StepImage string `json:"stepImage"`
}

// RestoreReplacementCheck names the procedure or runtime generation a replacement check tests and what it replaces.
type RestoreReplacementCheck struct {
	// +kubebuilder:validation:Enum="BackupProcedure";"ClusterBackupProcedure";"BackupRuntime";"ClusterBackupRuntime"
	// +required
	Kind string `json:"kind"`
	// A namespaced declaration's namespace.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// The declaration's name.
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
	// Its generation that replaces.
	// +kubebuilder:validation:Minimum=1
	// +required
	Generation int64 `json:"generation"`
	// What it replaces: generation <n> of a procedure, or a runtime's image digest.
	// +kubebuilder:validation:MaxLength=128
	// +required
	Replaced string `json:"replaced"`
	// Whether the point is the oldest or the newest retained one of what is replaced.
	// +kubebuilder:validation:Enum="oldest";"newest"
	// +required
	Which string `json:"which"`
}

// A scheduled restore test's: the tier rule that started it, which the coordinator's scheduler records and
// records the slot, the tier, the rule's number in its restoreTests (from 1), its cadence as the tier names it
// and the points it selects.
type RestoreSchedule struct {
	// The rule's cadence as the tier names it.
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=16
	// +required
	Every string `json:"every,omitempty"`
	// The rule's number in the tier's restoreTests, from 1.
	// +kubebuilder:validation:Minimum=1
	// +required
	Rule int `json:"rule,omitempty"`
	// Which point the rule selected: latest or oldest.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +required
	Select string `json:"select,omitempty"`
	// The slot's start.
	// +kubebuilder:validation:Format=date-time
	// +required
	Slot string `json:"slot,omitempty"`
	// The tier.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Tier string `json:"tier,omitempty"`
}

// ---
// RestoreStatus is a part of the Restore schema.
type RestoreStatus struct {
	// the run of the backup it restores
	// +optional
	Backup string `json:"backup,omitempty"`
	// an into's: what its steps checked, the string outputs of its into steps by name
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Checked map[string]RestoreCheckedValue `json:"checked,omitempty"`
	// Succeeded: True once the restore is verified (reason Verified, or RestoredNothing when it restored nothing),
	// False naming why it failed.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []Condition `json:"conditions,omitempty"`
	// What a restore of an external point did at the points' maker: the restore's record.
	// +optional
	External *RestoreExternal `json:"external,omitempty"`
	// an into's: the Backup it took of its data set before it restores
	// +kubebuilder:validation:MaxLength=253
	// +optional
	FinalBackup string `json:"finalBackup,omitempty"`
	// an into's: the point its final Backup sealed, which it restores; a recover's: the point that holds what the
	// subject held before the recover overwrote it
	// +kubebuilder:validation:MaxLength=256
	// +optional
	FinalPoint string `json:"finalPoint,omitempty"`
	// a recover's: what it overwrites and loses, as its procedure says it (spec.recover.description), with the chosen
	// point's time, recorded before it writes anything
	// +kubebuilder:validation:MaxLength=2304
	// +optional
	Overwrites string `json:"overwrites,omitempty"`
	// The platform's check, from inside each target service before any restore step ran, that DNS, the API server,
	// the provider's API and object storage were unreachable and no ServiceAccount token was mounted; a failed check
	// fails the Restore as TargetNotIsolated. Names and addresses, never tool output.
	// +optional
	Isolation *RestoreIsolation `json:"isolation,omitempty"`
	// What each materialize step did with its object set: the objects and bytes it read from the repository and
	// checked (every object of the set), those it wrote into its destination (all of them, or a restore test's
	// sample) and how fast. Counts, never keys.
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=step
	// +optional
	ObjectSets []RestoreObjectSet `json:"objectSets,omitempty"`
	// The Restore's generation the status is of.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Running, then Succeeded, Failed or Stopped.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The content digest (contentdigest) of the procedure, its runtimes and the platform image the restore's steps ran
	// with, recorded when its steps start.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +optional
	ProcedureDigest string `json:"procedureDigest,omitempty"`
	// The platform image the restore's steps ran with.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	StepImage string `json:"stepImage,omitempty"`
	// the procedure generation the restore ran in place of its point's frozen one, which it declares replaced
	// +optional
	Procedure *RestoreProcedure `json:"procedure,omitempty"`
	// the registration (DataSet UID) the restored point came from
	// +kubebuilder:validation:MaxLength=128
	// +optional
	PointDataSetUID string `json:"pointDataSetUID,omitempty"`
	// the restore's run
	// +optional
	Run string `json:"run,omitempty"`
	// The restore's steps, by whoever does them; names and counts, never data, keys or tool output.
	// +listType=map
	// +listMapKey=name
	// +optional
	Steps []RestoreStep `json:"steps,omitempty"`
	// A beside's: the new store it created next to the live data and restored into, recorded as soon as it exists,
	// so a person finds it whether the restore succeeded or failed. The coordinator never deletes it.
	// +optional
	Target *RestoreStatusTarget `json:"target,omitempty"`
}

// RestoreStatusTarget is the store a Restore created and restored into, in the Restore's namespace.
type RestoreStatusTarget struct {
	// The store's API version.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=316
	// +required
	APIVersion string `json:"apiVersion,omitempty"`
	// The store's kind.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Kind string `json:"kind,omitempty"`
	// The store's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
	// The store's UID.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	UID string `json:"uid,omitempty"`
}

// RestoreObjectSet is what one materialize step of a Restore did with its object set.
type RestoreObjectSet struct {
	// the restore step, as in steps
	// +kubebuilder:validation:MaxLength=63
	// +required
	Step string `json:"step,omitempty"`
	// The point's object-set artifact.
	// +kubebuilder:validation:MaxLength=128
	// +required
	Artifact string `json:"artifact,omitempty"`
	// work/<name> or target.<binding>, as the procedure names it
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Destination string `json:"destination,omitempty"`
	// the objects read from the repository and checked against the point's index: every object of the set, but those
	// a rotating restore test skipped (skippedObjects)
	// +optional
	VerifiedObjects int64 `json:"verifiedObjects,omitempty"`
	// Their bytes.
	// +optional
	VerifiedBytes int64 `json:"verifiedBytes,omitempty"`
	// the objects written into the destination and checked there: all of them, or a restore test's sample
	// +optional
	WrittenObjects int64 `json:"writtenObjects,omitempty"`
	// Their bytes.
	// +optional
	WrittenBytes int64 `json:"writtenBytes,omitempty"`
	// whether the step wrote a restore test's sample, not the whole set
	// +optional
	Sampled bool `json:"sampled,omitempty"`
	// whether the step wrote the keys an earlier step chose (keysFrom), not the whole set
	// +optional
	Chosen bool `json:"chosen,omitempty"`
	// the stored copies a rotating restore test did not read back, since an earlier one read them within verifyWithin
	// +optional
	SkippedObjects int64 `json:"skippedObjects,omitempty"`
	// the step's verifyWithin, when it skipped copies
	// +kubebuilder:validation:MaxLength=32
	// +optional
	VerifyWithin string `json:"verifyWithin,omitempty"`
	// how long the step's transfer took
	// +optional
	Milliseconds int64 `json:"milliseconds,omitempty"`
	// the verified bytes per second of the transfer
	// +optional
	BytesPerSecond int64 `json:"bytesPerSecond,omitempty"`
}

// ---
// RestoreCheckedValue is a part of the Restore schema.
// +kubebuilder:validation:MaxLength=1024
type RestoreCheckedValue string

// The platform's check, from inside each target service before any restore step ran, that DNS, the API server,
// the provider's API and object storage were unreachable and no ServiceAccount token was mounted; a failed check
// fails the Restore as TargetNotIsolated. Names and addresses, never tool output.
type RestoreIsolation struct {
	// When the check ran.
	// +kubebuilder:validation:Format=date-time
	// +optional
	CheckedAt string `json:"checkedAt,omitempty"`
	// Each probe of each service.
	// +kubebuilder:validation:MaxItems=256
	// +optional
	Checks []RestoreIsolationCheck `json:"checks,omitempty"`
	// What reached what, when the target is not isolated.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Message string `json:"message,omitempty"`
	// Isolated, or NotIsolated.
	// +kubebuilder:validation:Enum="Isolated";"NotIsolated"
	// +optional
	Result string `json:"result,omitempty"`
}

// ---
// RestoreIsolationCheck is a part of the Restore schema.
type RestoreIsolationCheck struct {
	// The address probed.
	// +kubebuilder:validation:MaxLength=300
	// +optional
	Address string `json:"address,omitempty"`
	// The check: dns-udp, dns-tcp, api-server, an endpoint named in the isolation probes, or service-account-token.
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// unreachable or absent passes; reached, present or error fails.
	// +kubebuilder:validation:Enum="unreachable";"reached";"error";"absent";"present"
	// +required
	Result string `json:"result,omitempty"`
	// The target service the probe ran in.
	// +kubebuilder:validation:MaxLength=63
	// +required
	Service string `json:"service,omitempty"`
}

// ---
// RestoreStep is a part of the Restore schema.
type RestoreStep struct {
	// The Pods that ran the step: where and when, and the container that ended it with its exit code, signal and
	// reason (OOMKilled), the reason it waits (ImagePullBackOff) or the Pod's own (Evicted, the Job's
	// DeadlineExceeded).
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Attempts []BackupStepAttempt `json:"attempts,omitempty"`
	// When the step ended.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Finished string `json:"finished,omitempty"`
	// The platform's words on how the step ended.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
	// The step, such as restore-1 or verify-2.
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// The failure class of a failed step.
	// +kubebuilder:validation:Pattern=`^[A-Z][A-Za-z]*$`
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Reason string `json:"reason,omitempty"`
	// the procedure generation whose action the step ran in place of its point's frozen one, which it declares replaced
	// +optional
	Procedure *RestoreProcedure `json:"procedure,omitempty"`
	// the image the step ran in place of its point's frozen one, which its runtime declares replaced
	// +optional
	Runtime *RestoreStepRuntime `json:"runtime,omitempty"`
	// When the step started.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Started string `json:"started,omitempty"`
	// Running, or how the step ended.
	// +kubebuilder:validation:Enum="Running";"Succeeded";"Failed";"Stopped"
	// +required
	State string `json:"state,omitempty"`
}

// RestoreProcedure is the procedure generation a Restore's steps ran in place of the point's frozen one, which it
// declares replaced, and why.
type RestoreProcedure struct {
	// the generation that ran
	// +optional
	Generation int64 `json:"generation,omitempty"`
	// Why it replaces the frozen one, as its replaces entry says.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Reason string `json:"reason,omitempty"`
	// the frozen generation it replaced
	// +optional
	Replaces *RestoreProcedureFrozen `json:"replaces,omitempty"`
}

// RestoreProcedureFrozen names the point's frozen procedure: its object's uid and generation and the digest of its spec.
type RestoreProcedureFrozen struct {
	// The SHA-256 of its spec.
	// +kubebuilder:validation:MaxLength=71
	// +optional
	Digest string `json:"digest,omitempty"`
	// Its generation.
	// +optional
	Generation int64 `json:"generation,omitempty"`
	// Its UID.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	UID string `json:"uid,omitempty"`
}

// the image the step ran in place of its point's frozen one, which its runtime declares replaced
type RestoreStepRuntime struct {
	// The image's digest that ran.
	// +kubebuilder:validation:MaxLength=71
	// +optional
	Digest string `json:"digest,omitempty"`
	// Why it replaces the frozen one.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Reason string `json:"reason,omitempty"`
	// The frozen image's digest it replaced.
	// +kubebuilder:validation:MaxLength=71
	// +optional
	Replaces string `json:"replaces,omitempty"`
	// the digest of the declaration that ran (its spec as JSON with sorted keys)
	// +kubebuilder:validation:MaxLength=71
	// +optional
	Spec string `json:"spec,omitempty"`
	// the digest of the frozen declaration it replaced, which differs from spec also when a runtime replaced its own
	// earlier declaration of the same image
	// +kubebuilder:validation:MaxLength=71
	// +optional
	ReplacesSpec string `json:"replacesSpec,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &Restore{}, &RestoreList{})
}

// RestoreExternal is what a restore of an external point did at the points' maker: the point, the copy it made, how
// long the copy was reachable publicly and whether the copy is gone again.
type RestoreExternal struct {
	// The copy as the restore steps reported it.
	// +optional
	Copy *RestoreExternalCopy `json:"copy,omitempty"`
	// The name the coordinator gave the copy before any step ran.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	CopyName string `json:"copyName,omitempty"`
	// How old the policy's restore credential was when the restore started.
	// +optional
	CredentialAgeSeconds int64 `json:"credentialAgeSeconds,omitempty"`
	// How long the steps showed the copy admitting addresses beyond the policy's allowed ones (any address, without
	// an allowed list), all stretches summed: each from the end of the step whose state opened it to the end of the
	// step whose state showed the copy restricted or private, or to its close or release. A restore the coordinator
	// ended because the policy's listing showed the copy exposed too long adds the listing's stretch, from its start or
	// from copy.exposedUntil where that is later, to the release: the time both saw counts once.
	// +optional
	ExposedSeconds *int64 `json:"exposedSeconds,omitempty"`
	// Who isolates the copy: provider, the points' maker. The platform's own isolation check cannot run in it.
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Isolation string `json:"isolation,omitempty"`
	// The point restored, as the listing made for this Restore held it.
	// +optional
	Point *RestoreExternalPoint `json:"point,omitempty"`
	// When the procedure's close action showed the copy reachable only privately.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Closed string `json:"closed,omitempty"`
	// How many searches for a copy the restore did not report started, and when the newest did: the list action,
	// where the procedure's externalPoints.copies says how it shows copies.
	// +optional
	FindAttempts int `json:"findAttempts,omitempty"`
	// When the newest search started.
	// +kubebuilder:validation:Format=date-time
	// +optional
	FindTried string `json:"findTried,omitempty"`
	// Since when a copy of this restore counts as reachable publicly: from the start of the restore steps until a
	// step shows the copy reachable only privately, it is released, or it is known that none was made.
	// +kubebuilder:validation:Format=date-time
	// +optional
	PublicSince string `json:"publicSince,omitempty"`
	// Since when a step's state showed the copy reachable publicly, while no later one showed it private: what its
	// maker reported, which a copy still being provisioned without an endpoint lacks.
	// +kubebuilder:validation:Format=date-time
	// +optional
	ExposedSince string `json:"exposedSince,omitempty"`
	// When the coordinator ended the restore because the policy's listing showed the copy admitting addresses beyond
	// the allowed ones for longer than copyAccess.releaseExposedAfter: the copy is released, whatever the mode.
	// +kubebuilder:validation:Format=date-time
	// +optional
	ExposedRelease string `json:"exposedRelease,omitempty"`
	// How many release attempts started.
	// +optional
	ReleaseAttempts int `json:"releaseAttempts,omitempty"`
	// When the newest release attempt started.
	// +kubebuilder:validation:Format=date-time
	// +optional
	ReleaseTried string `json:"releaseTried,omitempty"`
	// When a release removed the copy.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Released string `json:"released,omitempty"`
	// Why a copy may still exist at the points' maker.
	// +kubebuilder:validation:MaxLength=32768
	// +optional
	Unreleased string `json:"unreleased,omitempty"`
}

// RestoreExternalCopy is the copy a restore of an external point made.
type RestoreExternalCopy struct {
	// When the step that made the copy started.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Created string `json:"created,omitempty"`
	// The copy's ID at the points' maker.
	// +kubebuilder:validation:MaxLength=1024
	// +required
	ID string `json:"id"`
	// The copy's name.
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
	// The steps' string outputs of the copy.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Outputs map[string]StringUpTo8192 `json:"outputs,omitempty"`
	// When the step that showed the copy reachable only privately ended.
	// +kubebuilder:validation:Format=date-time
	// +optional
	PrivateSince string `json:"privateSince,omitempty"`
	// When the step ended whose state first showed the copy admitting addresses beyond the allowed ones, while no
	// later one showed it private or restricted.
	// +kubebuilder:validation:Format=date-time
	// +optional
	ShownPublic string `json:"shownPublic,omitempty"`
	// How long the restore steps showed the copy so, in the stretches a later step of theirs ended.
	// +optional
	ExposedSeconds int64 `json:"exposedSeconds,omitempty"`
	// When the step ended whose state closed the newest of those stretches. An exposure the policy's listing saw in
	// the same time counts once in the restore's exposedSeconds.
	// +kubebuilder:validation:Format=date-time
	// +optional
	ExposedUntil string `json:"exposedUntil,omitempty"`
	// True while the copy's access list admits only the policy's allowed addresses: reachable, but not exposed.
	// +optional
	Restricted bool `json:"restricted,omitempty"`
	// True unless a restore step showed the copy reachable only privately.
	// +required
	Public bool `json:"public"`
}

// RestoreExternalPoint is the external point a Restore restored.
type RestoreExternalPoint struct {
	// When the maker made the point.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Created string `json:"created,omitempty"`
	// The point's ID at its maker.
	// +kubebuilder:validation:MaxLength=256
	// +required
	ID string `json:"id"`
	// Where the point lies, such as its region.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Location string `json:"location,omitempty"`
}
