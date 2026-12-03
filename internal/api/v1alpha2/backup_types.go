package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// Backup is a part of the Backup schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=backups,singular=backup
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Data set",type=string,JSONPath=`.spec.dataSetRef.name`
// +kubebuilder:printcolumn:name="Trigger",type=string,JSONPath=`.spec.trigger`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Backup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupSpec `json:"spec"`
	// +optional
	Status *BackupStatus `json:"status,omitempty"`
}

// BackupList is a list of Backup objects.
//
// +kubebuilder:object:root=true
type BackupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []Backup `json:"items"`
}

// ---
// BackupSpec is a part of the Backup schema.
// +kubebuilder:validation:XValidation:rule=`(has(self.dataSetRef) ? has(oldSelf.dataSetRef) && self.dataSetRef == oldSelf.dataSetRef : !has(oldSelf.dataSetRef)) && (has(self.trigger) ? has(oldSelf.trigger) && self.trigger == oldSelf.trigger : !has(oldSelf.trigger)) && (has(self.requestedBy) ? has(oldSelf.requestedBy) && self.requestedBy == oldSelf.requestedBy : !has(oldSelf.requestedBy)) && (has(self.reason) ? has(oldSelf.reason) && self.reason == oldSelf.reason : !has(oldSelf.reason)) && (has(self.schedule) ? has(oldSelf.schedule) && self.schedule == oldSelf.schedule : !has(oldSelf.schedule)) && (has(self.changeTest) ? has(oldSelf.changeTest) && self.changeTest == oldSelf.changeTest : !has(oldSelf.changeTest)) && (!has(oldSelf.stop) || (has(self.stop) && self.stop == oldSelf.stop))`,message=`A Backup's request does not change once it is made; a stop is added once.`
// +kubebuilder:validation:XValidation:rule=`!has(self.schedule) || self.trigger == 'schedule'`,message=`Only a scheduled Backup names its tier's slot.`
// +kubebuilder:validation:XValidation:rule=`has(self.changeTest) == (self.trigger == 'change-test')`,message=`A change test's Backup (trigger change-test), and only one, names the change test it captures for.`
// +kubebuilder:validation:XValidation:rule=`!has(self.stop) || oldSelf.hasValue()`,message=`A Backup is stopped once it runs, never made stopped.`,optionalOldSelf=true
type BackupSpec struct {
	// The DataSet of this namespace whose registered procedure the run captures.
	// +required
	DataSetRef BackupDataSetRef `json:"dataSetRef"`
	// Why the person asked for this backup, in their words.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Reason string `json:"reason,omitempty"`
	// A request's: the Kubernetes username of the person who asked for it, as the API server authenticated them;
	// admission stamps it (yoink-run-requester) and refuses another (yoink-run-requests).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +optional
	RequestedBy string `json:"requestedBy,omitempty"`
	// A scheduled Backup's: the tier's slot it captures, the tier and its cadence as the tier names it, which the
	// coordinator's scheduler records.
	// +optional
	Schedule *BackupSchedule `json:"schedule,omitempty"`
	// A change test's (trigger change-test): the content digest of the procedure (contentdigest) whose change the
	// capture and the drill of its point prove, and the platform image every step of the capture runs with, which only
	// the coordinator records when that digest changes. A Sealed point restores with the procedure frozen at its
	// capture, so a change of it is tested by a fresh capture.
	// +optional
	ChangeTest *ChangeTest `json:"changeTest,omitempty"`
	// A person's request to stop the run, added once while it runs: the coordinator ends the running step, removes
	// what the run made and records the run as Stopped by them. requestedBy is the person as the API server
	// authenticated them; admission stamps it and refuses another.
	// +optional
	Stop *BackupStop `json:"stop,omitempty"`
	// What started the run: the coordinator's scheduler for a tier's slot (schedule) or for a change test
	// (change-test), or a person's request (request).
	// +kubebuilder:validation:Enum="schedule";"request";"change-test"
	// +required
	Trigger string `json:"trigger,omitempty"`
}

// The DataSet of this namespace whose registered procedure the run captures.
type BackupDataSetRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// A scheduled Backup's: the tier's slot it captures, the tier and its cadence as the tier names it, which the
// coordinator's scheduler records.
type BackupSchedule struct {
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=16
	// +required
	Every string `json:"every,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +required
	Slot string `json:"slot,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Tier string `json:"tier,omitempty"`
}

// A person's request to stop the run, added once while it runs: the coordinator ends the running step, removes
// what the run made and records the run as Stopped by them. requestedBy is the person as the API server
// authenticated them; admission stamps it and refuses another.
type BackupStop struct {
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Reason string `json:"reason,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +optional
	RequestedBy string `json:"requestedBy,omitempty"`
}

// ---
// BackupStatus is a part of the Backup schema.
type BackupStatus struct {
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +optional
	Catalog string `json:"catalog,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +optional
	FinishedAt string `json:"finishedAt,omitempty"`
	// +kubebuilder:validation:MaxLength=32768
	// +optional
	Message string `json:"message,omitempty"`
	// Of a failed run: which of its DataSet's subject and readiness refs was not Ready when it failed, and why. A
	// change test retries a capture that failed while one was not, once all are Ready again.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	NotReadyAtFailure string `json:"notReadyAtFailure,omitempty"`
	// Captured once every capture step succeeded; Succeeded once the point is sealed; Stopped once a person's stop
	// ended it; SubjectNotReady once the first slot of a data set whose subject has never been Ready passed while it
	// waited for the subject (reason SubjectNotReady with no phase while it waits).
	// +kubebuilder:validation:Enum="Running";"Captured";"Succeeded";"Failed";"Stopped";"SubjectNotReady"
	// +optional
	Phase string `json:"phase,omitempty"`
	// The sealed point: its ID (its manifest's SHA-256, which a Restore's recoveryPointRef names), the repository
	// run that holds it and its plaintext size.
	// +optional
	Point *BackupPoint `json:"point,omitempty"`
	// +kubebuilder:validation:Pattern=`^[A-Z][A-Za-z]*$`
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Reason string `json:"reason,omitempty"`
	// The images of the runtimes the run's frozen catalog names: what its point needs to replay, which the cluster's
	// recovery bundle must hold.
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	RuntimeImages []BackupFrozenImage `json:"runtimeImages,omitempty"`
	// The runtimes the run's frozen catalog names, each with its image, which a later runtime of the same kind,
	// namespace and name may replace (spec.replaces).
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Runtimes []BackupFrozenRuntime `json:"runtimes,omitempty"`
	// The procedure the run's frozen catalog names, which a later generation may replace (spec.replaces).
	// +optional
	Procedure *BackupFrozenProcedure `json:"procedure,omitempty"`
	// The content digest (contentdigest) of the procedure, its runtimes and the platform image the run's steps ran
	// with, as the run's frozen catalog holds them, recorded when its steps start.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +optional
	ProcedureDigest string `json:"procedureDigest,omitempty"`
	// The platform image the run's steps ran with.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	StepImage string `json:"stepImage,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +optional
	StartedAt string `json:"startedAt,omitempty"`
	// +kubebuilder:validation:MaxItems=512
	// +listType=map
	// +listMapKey=phase
	// +listMapKey=index
	// +listMapKey=attempt
	// +optional
	Steps []BackupStep `json:"steps,omitempty"`
}

// BackupFrozenProcedure is the procedure a run froze: its kind, namespace, name, UID, generation and spec's SHA-256.
type BackupFrozenProcedure struct {
	// +kubebuilder:validation:Enum="BackupProcedure";"ClusterBackupProcedure"
	// +required
	Kind string `json:"kind"`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
	// +kubebuilder:validation:MaxLength=64
	// +required
	UID string `json:"uid"`
	// +kubebuilder:validation:Minimum=1
	// +required
	Generation int64 `json:"generation"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +required
	Digest string `json:"digest"`
}

// BackupFrozenRuntime is one runtime a run froze: its kind, namespace (a BackupRuntime's), name and image digest.
type BackupFrozenRuntime struct {
	// +kubebuilder:validation:Enum="BackupRuntime";"ClusterBackupRuntime"
	// +required
	Kind string `json:"kind"`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +required
	Digest string `json:"digest"`
}

// BackupFrozenImage is one runtime image a run froze, by its pinned manifest digest and platform.
type BackupFrozenImage struct {
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +required
	Digest string `json:"digest"`
	// +kubebuilder:validation:MaxLength=64
	// +required
	Platform string `json:"platform"`
}

// The sealed point: its ID (its manifest's SHA-256, which a Restore's recoveryPointRef names), the repository
// run that holds it and its plaintext size.
type BackupPoint struct {
	// +kubebuilder:validation:Minimum=0
	// +required
	Bytes int `json:"bytes,omitempty"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +optional
	ID string `json:"id,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Run string `json:"run,omitempty"`
}

// ---
// BackupStep is a part of the Backup schema.
type BackupStep struct {
	// +kubebuilder:validation:Minimum=1
	// +required
	Attempt int `json:"attempt,omitempty"`
	// The Pods that ran the step: where and when, and the container that ended it with its exit code, signal and
	// reason (OOMKilled), the reason it waits (ImagePullBackOff) or the Pod's own (Evicted, the Job's
	// DeadlineExceeded).
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Attempts []BackupStepAttempt `json:"attempts,omitempty"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +optional
	Digest string `json:"digest,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +optional
	FinishedAt string `json:"finishedAt,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +required
	Index int `json:"index,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Job string `json:"job,omitempty"`
	// +kubebuilder:validation:MaxLength=32768
	// +optional
	Message string `json:"message,omitempty"`
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Outputs map[string]StringUpTo8192 `json:"outputs,omitempty"`
	// +kubebuilder:validation:Enum="capture";"seal";"restore";"verify"
	// +required
	Phase string `json:"phase,omitempty"`
	// +kubebuilder:validation:Pattern=`^[A-Z][A-Za-z]*$`
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Reason string `json:"reason,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +optional
	StartedAt string `json:"startedAt,omitempty"`
	// +kubebuilder:validation:Enum="Prepared";"Released";"Succeeded";"Failed";"Stopped"
	// +required
	State string `json:"state,omitempty"`
	// +optional
	Stdout *BackupStepStdout `json:"stdout,omitempty"`
}

// ---
// BackupStepAttempt is a part of the Backup schema.
type BackupStepAttempt struct {
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Container string `json:"container,omitempty"`
	// +optional
	ExitCode int32 `json:"exitCode,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +optional
	FinishedAt string `json:"finishedAt,omitempty"`
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Message string `json:"message,omitempty"`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Node string `json:"node,omitempty"`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Pod string `json:"pod,omitempty"`
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Signal int32 `json:"signal,omitempty"`
	// +kubebuilder:validation:Format=date-time
	// +optional
	StartedAt string `json:"startedAt,omitempty"`
}

// ---
// StringUpTo8192 is a part of the Backup schema.
// +kubebuilder:validation:MaxLength=8192
type StringUpTo8192 string

// ---
// BackupStepStdout is a part of the Backup schema.
type BackupStepStdout struct {
	// +kubebuilder:validation:Minimum=0
	// +required
	Bytes int `json:"bytes,omitempty"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +required
	Digest string `json:"digest,omitempty"`
	// +kubebuilder:validation:MaxLength=512
	// +required
	Path string `json:"path,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &Backup{}, &BackupList{})
}
