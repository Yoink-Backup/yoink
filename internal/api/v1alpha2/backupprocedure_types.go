package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// How the data sets of a kind of store are backed up, restored and verified, for the DataSets of this namespace: the
// artifacts of a point, the steps of each action with their runtimes, and the bindings through which the steps reach
// the subject and the target. A ClusterBackupProcedure serves every namespace. Backups and Restores freeze the
// procedure as they find it, so a point restores with the declarations it was captured with.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=backupprocedures,singular=backupprocedure
// +kubebuilder:metadata:annotations="backup.yoink-backup.org/condition-types=ReplacementsVerified"
// +kubebuilder:subresource:status
type BackupProcedure struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupProcedureSpec `json:"spec"`
	// What the coordinator found of its replacements (spec.replaces).
	// +optional
	Status ReplacementStatus `json:"status,omitempty"`
}

// BackupProcedureList is a list of BackupProcedure objects.
//
// +kubebuilder:object:root=true
type BackupProcedureList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []BackupProcedure `json:"items"`
}

// A BackupProcedure that every namespace's DataSets may name, with ClusterBackupRuntimes and a
// ClusterRecoveryTargetProfile.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=clusterbackupprocedures,singular=clusterbackupprocedure
// +kubebuilder:metadata:annotations="backup.yoink-backup.org/condition-types=ReplacementsVerified"
// +kubebuilder:subresource:status
type ClusterBackupProcedure struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupProcedureSpec `json:"spec"`
	// What the coordinator found of its replacements (spec.replaces).
	// +optional
	Status ReplacementStatus `json:"status,omitempty"`
}

// ClusterBackupProcedureList is a list of ClusterBackupProcedure objects.
//
// +kubebuilder:object:root=true
type ClusterBackupProcedureList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []ClusterBackupProcedure `json:"items"`
}

// ---
// BackupProcedureSpec is a part of the BackupProcedure schema.
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.capture) || self.actions.capture.all(s, (!has(s.stdin) || (s.stdin.artifact in self.artifacts && self.artifacts[s.stdin.artifact].type == 'file')) && (!has(s.stdout) || !has(s.stdout.artifact) || (s.stdout.artifact in self.artifacts && self.artifacts[s.stdout.artifact].type == 'file')))`,message=`Command input and output streams must name declared file artifacts.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.restore) || self.actions.restore.all(s, (!has(s.stdin) || (s.stdin.artifact in self.artifacts && self.artifacts[s.stdin.artifact].type == 'file')) && (!has(s.stdout) || !has(s.stdout.artifact) || (s.stdout.artifact in self.artifacts && self.artifacts[s.stdout.artifact].type == 'file')))`,message=`Command input and output streams must name declared file artifacts.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.verify) || self.actions.verify.all(s, (!has(s.stdin) || (s.stdin.artifact in self.artifacts && self.artifacts[s.stdin.artifact].type == 'file')) && (!has(s.stdout) || !has(s.stdout.artifact) || (s.stdout.artifact in self.artifacts && self.artifacts[s.stdout.artifact].type == 'file')))`,message=`Command input and output streams must name declared file artifacts.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.prepare) || self.actions.prepare.all(s, !has(s.bind) || (has(self.prepareBindings) && s.bind in self.prepareBindings))`,message=`A prepare step binds only a declared prepare binding.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.restore) || self.actions.restore.all(s, !has(s.materialize) || (s.materialize.artifact in self.artifacts && self.artifacts[s.materialize.artifact].type == 'versionedObjectSet' && !s.materialize.destination.startsWith('into.')))`,message=`Materialize must name a declared versioned object set; a restore step writes into its target or the run volume.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.into) || self.actions.into.all(s, !has(s.materialize) || (s.materialize.artifact in self.artifacts && self.artifacts[s.materialize.artifact].type == 'versionedObjectSet' && (s.materialize.destination.startsWith('work/') || (s.materialize.destination.startsWith('into.') && has(self.intoBindings) && s.materialize.destination.substring(5) in self.intoBindings))))`,message=`An into's materialize names a declared versioned object set and writes into one of its into bindings or the run volume.`
// +kubebuilder:validation:XValidation:rule=`!has(self.artifacts) || self.artifacts.all(k, self.artifacts[k].type != 'versionedObjectSet' || (has(self.inputTypes) && has(self.artifacts[k].source) && self.artifacts[k].source in self.inputTypes))`,message=`A versioned object set must name a declared input.`
// +kubebuilder:validation:XValidation:rule=`!has(self.beside) || (has(self.actions.into) && has(self.intoBindings))`,message=`A procedure that restores beside declares the into steps and into bindings that write into the new store.`
// +kubebuilder:validation:XValidation:rule=`!has(self.restoredCount) || ((has(self.actions.restore) && self.actions.restore.exists(s, has(s.outputs) && self.restoredCount.output in s.outputs)) || (has(self.actions.verify) && self.actions.verify.exists(s, has(s.outputs) && self.restoredCount.output in s.outputs)))`,message=`restoredCount names an output of a restore or verify step.`
// +kubebuilder:validation:XValidation:rule=`has(self.recover) == has(self.actions.recover)`,message=`A procedure that recovers its subject declares recover and its recover steps, and only it has recover steps.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.recover) || self.actions.recover.all(s, !has(s.materialize) && (!has(s.bind) || (has(self.recoverBindings) && s.bind in self.recoverBindings)))`,message=`A recover step is a command that binds only a declared recover binding.`
// +kubebuilder:validation:XValidation:rule=`!has(self.recoverBindings) || self.recoverBindings.all(k, self.recoverBindings[k].from == 'subjectRef')`,message=`A recover binding binds the live subject (subjectRef).`
// +kubebuilder:validation:XValidation:rule=`!(has(self.points) && self.points == 'External') || (!has(self.recover) && !has(self.recoverBindings))`,message=`A procedure of External points recovers nothing: someone else makes its points.`
// +kubebuilder:validation:XValidation:rule=`!has(self.chain) || (has(self.actions.capture) && self.actions.capture.exists(s, has(s.outputs) && self.chain.from in s.outputs) && self.actions.capture.exists(s, has(s.outputs) && self.chain.to in s.outputs))`,message=`A chain names two outputs of the capture steps.`
// +kubebuilder:validation:XValidation:rule=`(has(self.points) && self.points == 'External') || (has(self.actions.capture) && has(self.actions.restore) && has(self.actions.verify) && has(self.artifacts) && has(self.targetProfileRef) && !has(self.actions.list) && !has(self.actions.release) && !has(self.actions.close) && !has(self.actions.inspect) && !has(self.externalPoints))`,message=`A procedure of Sealed points declares capture, restore and verify actions, artifacts and a target profile, and neither a list action, a release, close or inspect action nor externalPoints.`
// +kubebuilder:validation:XValidation:rule=`!(has(self.points) && self.points == 'External') || (has(self.actions.list) && has(self.externalPoints) && !has(self.actions.capture) && !has(self.actions.prepare) && !has(self.actions.into) && !has(self.actions.extra) && !has(self.artifacts) && !has(self.captureBindings) && !has(self.chain) && !has(self.compression) && !has(self.beside) && !has(self.into) && !has(self.replaces))`,message=`A procedure of External points declares a list action and externalPoints, and nothing of a capture: someone else makes its points.`
// +kubebuilder:validation:XValidation:rule=`!has(self.externalPoints) || (self.actions.list.exists(s, s.stdout.file == '/work/' + self.externalPoints.points.from) && (!has(self.externalPoints.schedule) || self.actions.list.exists(s, s.stdout.file == '/work/' + self.externalPoints.schedule.from)))`,message=`externalPoints reads files that a list step writes.`
// +kubebuilder:validation:XValidation:rule=`!(has(self.points) && self.points == 'External') || ((has(self.actions.restore) == has(self.actions.release)) && (has(self.actions.restore) == has(self.externalPoints.copy)) && (!has(self.actions.verify) || has(self.actions.restore)) && (!has(self.actions.close) || has(self.actions.restore)))`,message=`A procedure of External points that restores names the copy it makes (externalPoints.copy) and declares the release action that removes it; verify, release and close come only with a restore.`
// +kubebuilder:validation:XValidation:rule=`!has(self.externalPoints) || !has(self.externalPoints.copy) || (has(self.actions.restore) && self.actions.restore.exists(s, has(s.stdout) && has(s.stdout.file) && s.stdout.file == '/work/' + self.externalPoints.copy.from) && (!has(self.externalPoints.copy.state) || self.actions.restore.exists(s, has(s.stdout) && has(s.stdout.file) && s.stdout.file == '/work/' + self.externalPoints.copy.state.from)))`,message=`externalPoints.copy reads files that a restore step writes.`
// +kubebuilder:validation:XValidation:rule=`!(has(self.points) && self.points == 'External') || ((!has(self.actions.restore) || self.actions.restore.all(s, !has(s.bind) && !has(s.materialize) && !has(s.stdin) && !has(s.seedFromImage) && (!has(s.stdout) || has(s.stdout.file)))) && (!has(self.actions.verify) || self.actions.verify.all(s, !has(s.failures) && !has(s.stdin) && !has(s.seedFromImage) && (!has(s.stdout) || has(s.stdout.file)))))`,message=`The restore and verify steps of a procedure of External points are commands of the tool's own image: exec, env, files, resources, runtimeRef, a file of /work for the output and writablePaths, and a restore step's declared failures.`
// +kubebuilder:validation:XValidation:rule=`!(has(self.points) && self.points == 'External') || !has(self.actions.verify) || self.actions.verify.all(s, !has(s.bind) || (s.bind == 'store' && has(self.externalPoints.verifyBinding)))`,message=`A verify step of a procedure of External points binds the store alone, with the grant and format externalPoints.verifyBinding names.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.close) || (has(self.externalPoints) && has(self.externalPoints.copy) && has(self.externalPoints.copy.state) && has(self.externalPoints.copy.state.public) && self.actions.close.exists(s, has(s.stdout) && s.stdout.file == '/work/' + self.externalPoints.copy.state.from))`,message=`A close action writes the file of externalPoints.copy.state again, whose public condition then shows whether the copy is still reachable publicly.`
// +kubebuilder:validation:XValidation:rule=`!(has(self.points) && self.points == 'External') || (has(self.actions.restore) == has(self.actions.inspect) && (!has(self.actions.restore) || (has(self.externalPoints.copy) && has(self.externalPoints.copy.inspect))))`,message=`A procedure of External points that restores declares the inspect action, one step that reads the copy by $(copy.id), and externalPoints.copy.inspect, where its output names that object; an inspect action comes only with a restore.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.inspect) || !has(self.externalPoints) || !has(self.externalPoints.copy) || !has(self.externalPoints.copy.inspect) || (self.actions.inspect.all(s, s.stdout.file == '/work/' + self.externalPoints.copy.inspect.from) && self.externalPoints.copy.inspect.from != self.externalPoints.copy.from && (!has(self.externalPoints.copy.state) || self.externalPoints.copy.inspect.from != self.externalPoints.copy.state.from) && (!has(self.actions.restore) || self.actions.restore.all(s, !has(s.stdout) || !has(s.stdout.file) || s.stdout.file != '/work/' + self.externalPoints.copy.inspect.from)) && (!has(self.actions.close) || self.actions.close.all(s, !has(s.stdout) || s.stdout.file != '/work/' + self.externalPoints.copy.inspect.from)))`,message=`The inspect step writes the file externalPoints.copy.inspect reads, and no other step writes it.`
// +kubebuilder:validation:XValidation:rule=`(!has(self.externalPoints) || !has(self.externalPoints.runSecrets) || has(self.actions.restore)) && (!has(self.actions.release) || self.actions.release.map(s, has(s.env) ? s.exec + s.env.map(k, s.env[k]) : s.exec).all(values, values.all(v, !v.contains('$(run.')))) && (!has(self.actions.list) || self.actions.list.map(s, has(s.env) ? s.exec + s.env.map(k, s.env[k]) : s.exec).all(values, values.all(v, !v.contains('$(run.')))) && (!has(self.actions.inspect) || self.actions.inspect.map(s, has(s.env) ? s.exec + s.env.map(k, s.env[k]) : s.exec).all(values, values.all(v, !v.contains('$(run.'))))`,message=`Run secrets come only with a restore, and no list, inspect or release step names one: only restore, verify and close steps read $(run.<name>).`
// +kubebuilder:validation:XValidation:rule=`!has(self.externalPoints) || !has(self.externalPoints.copies) || self.actions.list.exists(s, s.stdout.file == '/work/' + self.externalPoints.copies.from)`,message=`externalPoints.copies reads a file that a list step writes.`
// +kubebuilder:validation:XValidation:rule=`(has(self.points) && self.points == 'External') || !has(self.actions.restore) || self.actions.restore.all(s, !has(s.forEach))`,message=`Only a restore step of External points runs for each item of a list.`
// +kubebuilder:validation:XValidation:rule=`(has(self.points) && self.points == 'External') || ((!has(self.actions.restore) || self.actions.restore.all(s, !has(s.files))) && (!has(self.actions.verify) || self.actions.verify.all(s, !has(s.files))))`,message=`Only a restore or verify step of External points writes files of the copy's outputs.`
// +kubebuilder:validation:XValidation:rule=`has(self.actions.access) == (has(self.externalPoints) && has(self.externalPoints.copies) && has(self.externalPoints.copies.access)) && (!has(self.actions.access) || (self.actions.access[0].exec.exists(a, a.contains('$(copy.id)')) && self.actions.access.exists(s, s.stdout.file == '/work/' + self.externalPoints.copies.access.from) && (!has(self.externalPoints.copies.access.restricted) || !has(self.externalPoints.copies.access.restricted.from) || self.actions.access.exists(s, s.stdout.file == '/work/' + self.externalPoints.copies.access.restricted.from)) && self.actions.access.map(s, has(s.env) ? s.exec + s.env.map(k, s.env[k]) : s.exec).all(values, values.all(v, !v.contains('$(run.') && !v.contains('$(point.')))))`,message=`An access action comes with externalPoints.copies.access and only with it: its first step reads the copy by $(copy.id), its steps write the files copies.access reads, and none names a run secret or the point.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.restore) || self.actions.restore.all(s, !has(s.restricts) || !s.restricts || (has(self.externalPoints) && has(self.externalPoints.copy) && has(self.externalPoints.copy.state) && has(self.externalPoints.copy.state.restricted) && has(s.stdout) && has(s.stdout.file) && s.stdout.file == '/work/' + (has(self.externalPoints.copy.state.restricted.from) ? self.externalPoints.copy.state.restricted.from : self.externalPoints.copy.state.from)))`,message=`A restore step with restricts is the step whose output first shows the copy restricted: it writes the file externalPoints.copy.state.restricted reads, so the restore holds right after the evidence.`
// +kubebuilder:validation:XValidation:rule=`!has(self.actions.restore) || !self.actions.restore.exists(s, has(s.restricts) && s.restricts) || has(self.actions.access)`,message=`A restore step that restricts the copy (restricts) needs the access action, with which the coordinator reads the copy right after it.`
// +kubebuilder:validation:XValidation:rule=`(has(self.points) ? self.points : 'Sealed') == (has(oldSelf.points) ? oldSelf.points : 'Sealed')`,message=`A procedure's points stay Sealed or External: declare another procedure instead.`
type BackupProcedureSpec struct {
	// +required
	Actions ProcedureActions `json:"actions"`
	// The files of a point, by name: what the capture steps write and the restore, verify, into and recover steps read.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=128
	// +optional
	Artifacts map[string]BackupProcedureArtifactsValue `json:"artifacts,omitempty"`
	// How the seal compresses the points of this procedure's DataSets, within their tier's range, unless a DataSet
	// chooses; the tier's default when unset. Choose none for data that is compressed by nature, such as media.
	// +optional
	Compression *Compression `json:"compression,omitempty"`
	// How a Restore in mode beside restores this kind next to the live data, where the namespace's apps reach it: the
	// coordinator creates a new store of the subject's kind beside the subject and restores the point into it with
	// the into steps (actions.into, through intoBindings from the target, which is the new store). Only data that
	// is inert without its app, such as a database, a bucket or a state file, is safe there; absent means refused,
	// and a kind whose restore needs its own service to run is restored as a drill or a switch.
	// +optional
	Beside *BackupProcedureBeside `json:"beside,omitempty"`
	// What a capture step binds: the subject (subjectRef) or one of the DataSet's inputs (inputs.<name>), through a grant
	// and a binding format.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	CaptureBindings map[string]BackupProcedureCaptureBindingsValue `json:"captureBindings,omitempty"`
	// Makes each point a delta that continues the one before it, such as the objects an append-only store added
	// since: the capture steps read the previous point's end as $(chain.previousTo) and report where this point
	// starts and ends as two of their outputs. Every point's manifest records both, the capture fails unless it
	// starts where the previous point ends (the first point starts where its capture says), and every Restore of a point fails unless the point before it in the
	// repository ends where it starts, so a gap or an overlap in the chain is never silent.
	// +optional
	Chain *BackupProcedureChain `json:"chain,omitempty"`
	// How the list action's output maps to external points, for a procedure of External points: where each of a
	// point's fields stands in the tool's own JSON. No script lies between the tool and the platform.
	// +optional
	ExternalPoints *ProcedureExternalPoints `json:"externalPoints,omitempty"`
	// The kinds of the further objects a DataSet of this procedure names in its inputs, by input name.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	InputTypes map[string]BackupProcedureInputTypesValue `json:"inputTypes,omitempty"`
	// The kinds of existing store a Restore in mode into may restore this kind's final point into, the move of an
	// app's data into a new store of its own; absent means none. Its steps are actions.into, which write into the
	// target through intoBindings.
	// +optional
	Into *BackupProcedureInto `json:"into,omitempty"`
	// What an into step binds: the target store of a Restore in mode into or beside, through a grant and a binding format.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	IntoBindings map[string]BackupProcedureIntoBindingsValue `json:"intoBindings,omitempty"`
	// The output of a restore or verify step that says how many objects the restore wrote. When a restore of this
	// procedure ends with it at "0", the platform says so instead of a plain success: an in-cluster Restore's outcome
	// reason is RestoredNothing, a replay's outcome is RestoredNothing, and a switchover step that ran it records it, so
	// a restore that took nothing of its point is never mistaken for a full one.
	// +optional
	RestoredCount *BackupProcedureRestoredCount `json:"restoredCount,omitempty"`
	// How a Restore in mode recover restores a chosen point into the data set's own subject, overwriting what it holds:
	// the recovery of a store whose data was lost or damaged. A recover first takes a final point of the subject, so the
	// overwrite can be undone, then restores the chosen point into a throwaway target as a drill does, and only when
	// that passed runs the recover steps (actions.recover) against the live subject through recoverBindings. Absent
	// means refused.
	// +optional
	Recover *BackupProcedureRecover `json:"recover,omitempty"`
	// What a recover step binds: the live subject (subjectRef), as the Restore's admission found it, through a grant
	// and a binding format.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	RecoverBindings map[string]BackupProcedureCaptureBindingsValue `json:"recoverBindings,omitempty"`
	// Lists of arguments, by name, that a step's exec expands as $(parameters.<name>[*]); a switchover's procedure step
	// may set them.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Parameters map[string]BackupProcedureParametersValue `json:"parameters,omitempty"`
	// Whose the points of the procedure's data sets are. Sealed: the platform's own, which the capture action makes.
	// External: someone else's, such as the snapshots a store's provider takes on its own schedule, which the list
	// action only lists; such a procedure has no capture, and its DataSets' points are External too.
	// +kubebuilder:validation:Enum="Sealed";"External"
	// +kubebuilder:default="Sealed"
	// +optional
	Points string `json:"points,omitempty"`
	// What a prepare step binds: the subject (subjectRef), through a grant and a binding format.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	PrepareBindings map[string]BackupProcedurePrepareBindingsValue `json:"prepareBindings,omitempty"`
	// Earlier generations of this procedure, as points froze them, that this one replaces: a point frozen with one
	// restores, verifies and moves into a store with this procedure's actions, artifacts and runtimes instead of its
	// frozen ones, and each step and the Restore record it. Name a frozen generation by its object's uid and
	// generation, every generation of the object before this one by its uid alone, a generation of an object since
	// deleted by the digest of its frozen spec, or every frozen generation of this name with allEarlier. A replacement applies only when declared, and only when every artifact
	// this procedure declares is one the point holds, of the same type and path, and it names the same target profile;
	// otherwise the Restore fails and says why.
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Replaces []BackupProcedureReplace `json:"replaces,omitempty"`
	// The runtime whose image the step runs in; the procedure's runtimeRef when unset.
	// +required
	RuntimeRef ProcedureStepRuntimeRef `json:"runtimeRef"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=apiVersion
	// +listMapKey=kind
	// +required
	SubjectTypes []BackupProcedureInputTypesValue `json:"subjectTypes,omitempty"`
	// The target profile a restore runs against: a RecoveryTargetProfile of the procedure's namespace for a
	// BackupProcedure, a ClusterRecoveryTargetProfile for a ClusterBackupProcedure.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	TargetProfileRef string `json:"targetProfileRef,omitempty"`
}

// ProcedureExternalPoints is how a list action's output maps to external points.
type ProcedureExternalPoints struct {
	// Lets the verify steps start while the copy is still reachable publicly, or while no restore step showed that it
	// is not. Without it, a restore whose copy is not shown reachable only privately fails before verify and releases
	// the copy.
	// +optional
	AllowPublicVerify bool `json:"allowPublicVerify,omitempty"`
	// Where the list action's output holds the copies restores made, so that the platform finds a copy whose restore
	// ended without reporting it: it looks for the name it gave the copy. Without it such a copy cannot be found, and
	// the data set warns until a person confirms that it is gone.
	// +optional
	Copies *ProcedureExternalPointsCopies `json:"copies,omitempty"`
	// Where a restore step's output names the copy it made, for a procedure that restores.
	// +optional
	Copy *ProcedureExternalPointsCopy `json:"copy,omitempty"`
	// Secrets of each run, for a procedure that restores: for every Restore the platform mints, before the restore
	// steps, one fresh random value per name (32 characters of letters, digits and -_.~, with at least one of each) in a Secret of its namespace for external points,
	// and deletes it when the Restore ends. The restore, verify and close steps read a value as $(run.<name>) in their
	// arguments and environment; list, inspect and release steps never get one. Such as a one-off password a restore
	// step sets on the copy's admin user and the verify step connects with, so verifying needs no credential of the
	// live store. The values stand nowhere else: not in the Jobs, the Restore, its records or the steps' kept logs,
	// from which the steps' program redacts them.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	RunSecrets []ExternalPointsRunSecret `json:"runSecrets,omitempty"`
	// The grant and format that give a verify step with bind: store the store's own credential: the grant resolves
	// against the DataSet's store in the DataSet's namespace, and the platform copies exactly the granted keys into
	// its namespace for external points for the verify Job, which owns the copy.
	// +optional
	VerifyBinding *ProcedureExternalPointsBinding `json:"verifyBinding,omitempty"`
	// Where the points stand in a file a list step writes.
	// +required
	Points ProcedureExternalPointsPoints `json:"points"`
	// Where the schedule each resource's points are made on stands, as their maker reports it. The platform reads it
	// and never sets it.
	// +optional
	Schedule *ProcedureExternalPointsSchedule `json:"schedule,omitempty"`
}

// ExternalPointsRunSecret names a run secret: lowercase letters and digits, starting with a letter.
// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9]{0,31}$`
type ExternalPointsRunSecret string

// ExternalPointsFile is the name of a file under /work that a list step's standard output becomes.
// +kubebuilder:validation:Pattern=`^([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`
// +kubebuilder:validation:MaxLength=506
type ExternalPointsFile string

// ExternalPointsPath is where a field stands within one item of the tool's JSON: keys joined by dots. A key that is a
// number names the item at that position of a list, counted from 0.
// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`
// +kubebuilder:validation:MaxLength=253
type ExternalPointsPath string

// ProcedureExternalPointsPoints is where the points stand in a list step's file.
type ProcedureExternalPointsPoints struct {
	// When the point was made, a time as RFC 3339.
	// +required
	CreatedAt ExternalPointsPath `json:"createdAt,omitempty"`
	// When the point's maker removes it, a time as RFC 3339. A point that leaves the listing earlier was removed early.
	// +optional
	ExpiresAt ExternalPointsPath `json:"expiresAt,omitempty"`
	// The file that holds the points.
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// The point's name at its maker's.
	// +required
	ID ExternalPointsPath `json:"id,omitempty"`
	// Where the list of points stands in the file's document; the document itself is the list when unset.
	// +optional
	Items ExternalPointsPath `json:"items,omitempty"`
	// Where the point lies, as its maker says, such as its region.
	// +optional
	Location ExternalPointsPath `json:"location,omitempty"`
	// Tells a point that can be restored from one still being made; without it every listed point counts.
	// +optional
	Ready *ProcedureExternalPointsMatch `json:"ready,omitempty"`
	// What the point is a point of at its maker's: the value an ExternalPointPolicy reads from the store.
	// +required
	Resource ExternalPointsPath `json:"resource,omitempty"`
	// Further values of a point by name, such as the size of the store it was taken of, which a restore step reads as
	// $(point.outputs.<name>).
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.matches('^[A-Za-z][A-Za-z0-9_-]{0,62}$'))`,message=`An output's name starts with a letter and holds letters, digits, _ and -.`
	// +optional
	Outputs map[string]ExternalPointsPath `json:"outputs,omitempty"`
	// The bytes the point's maker reports for it.
	// +optional
	SizeBytes ExternalPointsPath `json:"sizeBytes,omitempty"`
}

// ProcedureExternalPointsBinding names the grant and the format of a verify step's store binding.
type ProcedureExternalPointsBinding struct {
	// The ClusterBindingFormat that places the granted keys in the step's environment.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ConfigRef string `json:"configRef,omitempty"`
	// The ClusterBackupGrant that names the store's Secret and its keys.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	GrantRef string `json:"grantRef,omitempty"`
}

// ProcedureExternalPointsCopy is where the restore steps' output names the copy a restore made. The platform names
// the copy ($(copy.name), which starts with yoink-copy-) and takes the copy's ID only from an output that reports
// that name back, so a mapping that reads another object can never hand a release the ID of a live store.
type ProcedureExternalPointsCopy struct {
	// The file the restore step that makes the copy writes.
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// The copy's name at its maker's, which the later steps read as $(copy.id).
	// +required
	ID ExternalPointsPath `json:"id,omitempty"`
	// The name the copy was made under, which must be the one the platform gave it.
	// +required
	Name ExternalPointsPath `json:"name,omitempty"`
	// Where a later restore step's output holds the finished copy.
	// +optional
	State *ProcedureExternalPointsCopyState `json:"state,omitempty"`
	// Where the inspect step's output names the object it read by the copy's ID: required for a procedure that
	// restores. The platform compares that object's ID and name with this run's copy right before every step that acts
	// on the copy.
	// +optional
	Inspect *ProcedureExternalPointsCopyInspect `json:"inspect,omitempty"`
}

// ProcedureExternalPointsCopyInspect is where the inspect step's output names the object it read.
type ProcedureExternalPointsCopyInspect struct {
	// The file the inspect step writes; no other step writes it.
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// The object's ID at its maker's, which must be the copy's ID.
	// +required
	ID ExternalPointsPath `json:"id,omitempty"`
	// The name the object was made under, which must be this run's $(copy.name).
	// +required
	Name ExternalPointsPath `json:"name,omitempty"`
}

// ProcedureExternalPointsCopies is where a list step's file holds the copies that restores of external points made.
// Only items whose name starts with the platform's own yoink-copy- are ever read as copies.
type ProcedureExternalPointsCopies struct {
	// The file a list step writes.
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// The copy's name at its maker's, which a release or close reads as $(copy.id).
	// +required
	ID ExternalPointsPath `json:"id,omitempty"`
	// The list of the items within the file's document; the document itself when unset.
	// +optional
	Items ExternalPointsPath `json:"items,omitempty"`
	// The name the item was made under.
	// +required
	Name ExternalPointsPath `json:"name,omitempty"`
	// Holds while the copy is reachable from outside its private network. Without it every listed copy counts as
	// public.
	// +optional
	Public *ProcedureExternalPointsCondition `json:"public,omitempty"`
	// Where a list step's file maps each copy's ID to its access list, as a list step for each listed copy writes it
	// (forEach.key): a public copy whose list admits only the policy's copyAccess.allowedAddresses is restricted,
	// one without a list there is not. The coordinator lists the copies every minute while one is not dealt with.
	// +optional
	Restricted *ProcedureExternalPointsListedRestriction `json:"restricted,omitempty"`
	// Where the access action's files show one copy: the object it read by the copy's ID, whether that object is
	// public and its access list. Required with the access action and only with it.
	// +optional
	Access *ProcedureExternalPointsCopyAccess `json:"access,omitempty"`
}

// ProcedureExternalPointsCopyAccess is where the access action's files show the one copy it read. A reading counts
// only when the object it shows has the copy's ID and was made under the copy's name; any other, and a reading that
// fails, leaves the copy's exposure unknown, which counts as exposed.
type ProcedureExternalPointsCopyAccess struct {
	// The file an access step writes, which holds the object read by the copy's ID.
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// The object's ID at its maker's, which must be the copy's ID.
	// +required
	ID ExternalPointsPath `json:"id,omitempty"`
	// The name the object was made under, which must be the copy's name.
	// +required
	Name ExternalPointsPath `json:"name,omitempty"`
	// Holds while the copy is reachable from outside its private network. Without it the copy counts as public.
	// +optional
	Public *ProcedureExternalPointsCondition `json:"public,omitempty"`
	// Where an access step's file holds the copy's access list: a public copy whose every rule admits only the
	// policy's copyAccess.allowedAddresses is restricted; one with a missing, empty or unreadable list is not.
	// +optional
	Restricted *ProcedureExternalPointsRestriction `json:"restricted,omitempty"`
}

// ProcedureExternalPointsListedRestriction is where a list step's file holds the access list of each listed copy.
type ProcedureExternalPointsListedRestriction struct {
	// The file: an object of each copy's ID to its access list document.
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// The list of rules within a copy's document; the document itself, a list, when unset.
	// +optional
	Items ExternalPointsPath `json:"items,omitempty"`
	// Where a rule holds the address or CIDR it admits.
	// +required
	Address ExternalPointsPath `json:"address,omitempty"`
}

// ProcedureExternalPointsCopyState is where a restore step's output holds the finished copy.
type ProcedureExternalPointsCopyState struct {
	// The file that holds the finished copy, which a restore step after the one that makes the copy writes. Later
	// restore steps may write it again, so the steps after them read the copy anew; when it is the file of the copy
	// itself (from), it is written once.
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// Values of the copy by name, such as its host and port, which the verify, release and close steps read as
	// $(copy.outputs.<name>), and the restore steps after one that wrote the file, as the file stands right before
	// each of them.
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.matches('^[A-Za-z][A-Za-z0-9_-]{0,62}$'))`,message=`An output's name starts with a letter and holds letters, digits, _ and -.`
	// +optional
	Outputs map[string]ExternalPointsPath `json:"outputs,omitempty"`
	// Holds while the copy is reachable from outside its private network. The copy counts as public until a restore
	// step's output shows that this does not hold; the time from the start of the step that made the copy until then is
	// recorded as the seconds it was exposed.
	// +optional
	Public *ProcedureExternalPointsCondition `json:"public,omitempty"`
	// Where the copy's access list stands: a copy that public holds for is restricted, reachable but not exposed,
	// while every rule of its access list admits only addresses within the policy's copyAccess.allowedAddresses. An
	// access list that is missing, empty or unreadable, or one rule beyond them, leaves it public. A restricted copy
	// passes to verify; a copy that is kept must still be private.
	// +optional
	Restricted *ProcedureExternalPointsRestriction `json:"restricted,omitempty"`
	// Values of the copy by name that files other than from hold, such as its certificate, read like outputs.
	// +kubebuilder:validation:MaxProperties=8
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.matches('^[A-Za-z][A-Za-z0-9_-]{0,62}$'))`,message=`An output's name starts with a letter and holds letters, digits, _ and -.`
	// +optional
	FileOutputs map[string]ProcedureExternalPointsFileOutput `json:"fileOutputs,omitempty"`
}

// ProcedureExternalPointsRestriction is where a file of the restore or close steps holds the copy's access list.
type ProcedureExternalPointsRestriction struct {
	// The file; the state's when unset.
	// +optional
	From ExternalPointsFile `json:"from,omitempty"`
	// The list of rules within the file's document; the document itself, a list, when unset.
	// +optional
	Items ExternalPointsPath `json:"items,omitempty"`
	// Where a rule holds the address or CIDR it admits.
	// +required
	Address ExternalPointsPath `json:"address,omitempty"`
}

// ProcedureExternalPointsFileOutput is a value of the copy at a path of a file of the restore or close steps.
type ProcedureExternalPointsFileOutput struct {
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// Where the value stands in the file's object; unset when the file is the value itself, one JSON string.
	// +optional
	Path ExternalPointsPath `json:"path,omitempty"`
}

// ProcedureExternalPointsCondition holds for a document that has a value at path, equal to equals when that is set, or
// with absent, that has none there; with items, when any item of the list there does.
// +kubebuilder:validation:XValidation:rule=`!(has(self.absent) && self.absent) || !has(self.equals)`,message=`A condition that holds for an absent field names no value.`
type ProcedureExternalPointsCondition struct {
	// Holds for an item that has no value at path instead, such as an endpoint without a private network: an item a
	// tool shows otherwise than expected then counts, for a public condition, as public.
	// +optional
	Absent bool `json:"absent,omitempty"`
	// The value at path for which the condition holds.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Equals string `json:"equals,omitempty"`
	// The list whose items are looked at; the document itself when unset.
	// +optional
	Items ExternalPointsPath `json:"items,omitempty"`
	// +required
	Path ExternalPointsPath `json:"path,omitempty"`
}

// ProcedureExternalPointsMatch is a field and the value it must have.
type ProcedureExternalPointsMatch struct {
	// +kubebuilder:validation:MaxLength=253
	// +required
	Equals string `json:"equals"`
	// +required
	Path ExternalPointsPath `json:"path,omitempty"`
}

// ProcedureExternalPointsSchedule is where the makers' schedules stand in a list step's file.
type ProcedureExternalPointsSchedule struct {
	// Whether the schedule is switched off: true or false.
	// +optional
	Disabled ExternalPointsPath `json:"disabled,omitempty"`
	// The hours between two points.
	// +optional
	EveryHours ExternalPointsPath `json:"everyHours,omitempty"`
	// The file that holds the schedules.
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// Where the list of resources stands in the file's document; the document itself is the list when unset.
	// +optional
	Items ExternalPointsPath `json:"items,omitempty"`
	// The resource the schedule belongs to, as a point's resource names it.
	// +required
	Resource ExternalPointsPath `json:"resource,omitempty"`
	// The days the maker keeps a point.
	// +optional
	RetentionDays ExternalPointsPath `json:"retentionDays,omitempty"`
}

// ---
// BackupProcedureReplace is a frozen generation of the procedure that the declaring generation replaces, and why.
// +kubebuilder:validation:XValidation:rule=`[has(self.digest), has(self.uid), has(self.allEarlier)].filter(x, x).size() == 1`,message=`Name frozen generations by their digest, by their uid (and generation), or as allEarlier.`
// +kubebuilder:validation:XValidation:rule=`!has(self.generation) || has(self.uid)`,message=`A generation comes with its uid.`
type BackupProcedureReplace struct {
	// Every older generation of a procedure of this kind, namespace and name that a point froze: of this object, or of
	// one deleted before this one was created (such as with a reinstall of the CRDs), which a point whose run started
	// before this object's creation shows. Another procedure, or a generation not older, is never replaced.
	// +kubebuilder:validation:Enum=true
	// +optional
	AllEarlier bool `json:"allEarlier,omitempty"`
	// The SHA-256 of the frozen procedure's spec as JSON with sorted keys, which a Restore that replaced it records.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=71
	// +optional
	Digest string `json:"digest,omitempty"`
	// The frozen procedure's generation, with its uid; absent, every generation of the uid before the declaring one.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Generation int64 `json:"generation,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Reason string `json:"reason,omitempty"`
	// The frozen procedure object's uid.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	UID string `json:"uid,omitempty"`
}

// ---
// ProcedureActions is a part of the BackupProcedure schema.
type ProcedureActions struct {
	// Reads one copy a restore of an external point made, for a procedure of External points whose listing shows
	// copies: the coordinator's own check of the copy's access between listings. Its steps run in the platform's
	// namespace for external points with the policy's list credential, read the copy by $(copy.id), and may name
	// $(copy.name) and the policy's $(source.<name>); they see no point, store or run secret. The coordinator runs it
	// every 10 seconds while the listing or an earlier reading has shown the copy exposed or could not tell, and
	// right after the restore step whose output first shows the copy restricted (restricts).
	// externalPoints.copies.access reads its files.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=4
	// +listType=atomic
	// +optional
	Access []ProcedureAccessStep `json:"access,omitempty"`
	// The steps that write a point's artifacts, in order: they read the subject through captureBindings and write the
	// files of /point the seal stores.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Capture []ProcedureStep `json:"capture,omitempty"`
	// Named actions beside the phases, each a list of steps like a verify phase's: they work on a point's files at
	// /point and bind the target profile's bindings. No platform component runs them on its own; a person runs one with
	// the offline replay's --action <name>, or a switchover plan's procedure step names it.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$') && size(k) <= 63)`,message=`An action's name is a DNS label.`
	// +optional
	Extra map[string]ExtraActionSteps `json:"extra,omitempty"`
	// Closes the public access of the copy a restore of an external point made, for a procedure of External points.
	// The steps run when a restore that keeps its copy (beside) ended, in any outcome, while the copy is not shown
	// reachable only privately. They run once, with the policy's restore credential, and read what a release step
	// reads. One of them writes the file of externalPoints.copy.state again: the copy is kept only when that file then
	// shows it not public, and released otherwise. Without a close action such a copy is always released.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	Close []ProcedureCloseStep `json:"close,omitempty"`
	// Reads, for a procedure of External points that restores, the object the copy's ID names at the points' maker,
	// right before every step that acts on the copy: each release and close step, and each restore step that names
	// $(copy.id) or $(copy.outputs.<name>). Its one step reads the copy by $(copy.id) with the policy's restore
	// credential and writes the file externalPoints.copy.inspect reads. The step after it starts its tool only when
	// that file shows the copy's ID under this run's $(copy.name); otherwise it fails without calling the tool, so a
	// step never acts on an object the run did not make. It reads $(copy.id), $(copy.name), $(point.location) and the
	// policy's $(source.<name>).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1
	// +listType=atomic
	// +optional
	Inspect []ProcedureInspectStep `json:"inspect,omitempty"`
	// The steps of a Restore in mode into or beside (spec.into, spec.beside): they write a fetched point into the target
	// store through intoBindings.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Into []ProcedureIntoStep `json:"into,omitempty"`
	// A recover's steps (spec.recover): they write a fetched point into the data set's own live subject through
	// recoverBindings, and check it there, after the point passed its drill. Each is a command.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Recover []ProcedureIntoStep `json:"recover,omitempty"`
	// Lists the points someone else makes, for a procedure of External points: each step's standard output becomes a
	// file of /work, which externalPoints reads. The platform runs the steps for every ExternalPointPolicy that names
	// the procedure, once per poll for all of the policy's stores together, in the platform's own namespace with the
	// policy's credential; they see no store and no data.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	List []ProcedureListStep `json:"list,omitempty"`
	// Steps of a restore that run beside the fetch, before the target and without the point: each may read the live
	// store's credential through prepareBindings, and its secret outputs reach the target's services (files[].prepared).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Prepare []PrepareStep `json:"prepare,omitempty"`
	// Removes the copy a restore of an external point made, for a procedure of External points. The steps run after
	// every restore test, also a failed one, in the platform's namespace for external points with the policy's restore
	// credential, and after a restore that keeps its copy when the copy is not shown reachable only privately and no
	// close action closed it. They read only the copy the same run's restore steps reported, as $(copy.id), $(copy.name) and
	// $(copy.outputs.<name>), the policy's $(source.<name>) and $(point.location): never the point's or the store's
	// own ID. A step may run again after it succeeded, so its command must not fail for a copy that is already gone.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	Release []ProcedureReleaseStep `json:"release,omitempty"`
	// For a procedure of External points, the steps make a copy of the point at its maker's, under the name the
	// platform gives it as $(copy.name), in the platform's namespace for external points with the policy's restore
	// credential. They read $(point.id), $(point.location), $(point.outputs.<name>), $(resource.id), the policy's
	// $(source.<name>) and, after the step that writes externalPoints.copy's file, $(copy.id).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Restore []ProcedureRestoreStep `json:"restore,omitempty"`
	// For a procedure of External points, the steps read the copy a restore made, in the platform's namespace for
	// external points without any credential of the points' maker: a step that binds the store gets the store's own
	// credential, copied for the run (externalPoints.verifyBinding). They read $(copy.id), $(copy.name),
	// $(copy.outputs.<name>) and the policy's $(source.<name>).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	Verify []VerifyStep `json:"verify,omitempty"`
}

// ProcedureReleaseStep is a step of a release action: a command of the tool's own image that removes the copy a
// restore of an external point made.
type ProcedureReleaseStep struct {
	// The step's environment beside the policy's restore credential.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0 && !self[0].contains('$(')`,message=`A command requires a literal executable name.`
	// +required
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The container's size: limits of cpu and memory, both required, and optional requests within them. Without it,
	// the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
}

// ProcedureCloseStep is a step of a close action: a command of the tool's own image that closes the public access of
// the copy a restore of an external point made, or shows what became of it.
// +kubebuilder:validation:XValidation:rule=`!has(self.forEach) || !has(self.stdout)`,message=`A step for each item of a list writes no file.`
type ProcedureCloseStep struct {
	// Runs the step once per item of a list an earlier step of the action wrote.
	// +optional
	ForEach *ProcedureStepForEach `json:"forEach,omitempty"`
	// The step's environment beside the policy's restore credential.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0 && !self[0].contains('$(')`,message=`A command requires a literal executable name.`
	// +required
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The container's size: limits of cpu and memory, both required, and optional requests within them. Without it,
	// the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// The file of /work the standard output becomes.
	// +optional
	Stdout *ProcedureListStepStdout `json:"stdout,omitempty"`
	// Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
}

// ProcedureInspectStep is the step of an inspect action: a command of the tool's own image that reads the object the
// copy's ID names at the points' maker and prints it as JSON.
type ProcedureInspectStep struct {
	// The step's environment beside the policy's restore credential.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector; one argument names $(copy.id).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0 && !self[0].contains('$(')`,message=`A command requires a literal executable name.`
	// +kubebuilder:validation:XValidation:rule=`self.exists(a, a.contains('$(copy.id)'))`,message=`An inspect step reads the copy by $(copy.id).`
	// +required
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The container's size: limits of cpu and memory, both required, and optional requests within them. Without it,
	// the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// The file of /work the standard output becomes: the file externalPoints.copy.inspect reads.
	// +required
	Stdout ProcedureListStepStdout `json:"stdout"`
	// Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
}

// ProcedureAccessStep is one step of the access action: a command of the tool's own image that reads the copy.
type ProcedureAccessStep struct {
	// The step's environment beside the policy's list credential. A value may name $(source.<name>).
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector; one argument of the action's first step names $(copy.id).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0 && !self[0].contains('$(')`,message=`A command requires a literal executable name.`
	// +required
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The container's size: limits of cpu and memory, both required, and optional requests within them. Without it,
	// the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// The file of /work the standard output becomes.
	// +required
	Stdout ProcedureListStepStdout `json:"stdout"`
	// Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
}

// ProcedureStepForEach runs a step once per item of a list in a file of /work an earlier step of its action wrote.
type ProcedureStepForEach struct {
	// The file; its top level is the list unless items names where it stands.
	// +required
	From ExternalPointsFile `json:"from,omitempty"`
	// +optional
	Items ExternalPointsPath `json:"items,omitempty"`
	// The name the step reads an item by: $(each.<as>.<path>).
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9]{0,30}$`
	// +required
	As string `json:"as,omitempty"`
	// Leaves out the items whose value at path is not equals, is notEquals, or does not start with prefix.
	// +optional
	Where *ProcedureStepForEachWhere `json:"where,omitempty"`
	// Further conditions of where's form, each of which an item must meet as well, such as a boolean field's value
	// ("true" or "false") and a name it must not have.
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	// +optional
	WhereAll []ProcedureStepForEachWhere `json:"whereAll,omitempty"`
	// Where an item holds the key a list step's file keeps its output by, such as its ID.
	// +optional
	Key ExternalPointsPath `json:"key,omitempty"`
}

// ProcedureStepForEachWhere selects the items of a list a step runs for.
// +kubebuilder:validation:XValidation:rule=`has(self.equals) || has(self.notEquals) || has(self.prefix)`,message=`Name the value an item's field must have, must not have, or must start with.`
type ProcedureStepForEachWhere struct {
	// +required
	Path ExternalPointsPath `json:"path,omitempty"`
	// The value the item's field at path must have.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Equals string `json:"equals,omitempty"`
	// A value the item's field at path must not have.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	NotEquals string `json:"notEquals,omitempty"`
	// What the item's field at path must start with.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Prefix string `json:"prefix,omitempty"`
}

// ProcedureListStep is a step of a list action: a command of the tool's own image whose standard output, the tool's
// JSON, becomes a file of /work.
// +kubebuilder:validation:XValidation:rule=`!has(self.forEach) || has(self.forEach.key)`,message=`A list step for each item of a list keeps each item's output by its key (forEach.key).`
type ProcedureListStep struct {
	// Runs the step once per item of a list an earlier list step wrote; its file maps each item's key to what the tool
	// printed for it, an empty object for no item.
	// +optional
	ForEach *ProcedureStepForEach `json:"forEach,omitempty"`
	// The step's environment beside the policy's credential. A value may name $(source.<name>), a parameter of the
	// ExternalPointPolicy's source.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector. An argument may name $(source.<name>), a parameter of the ExternalPointPolicy's source, such as
	// the project to list.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0 && !self[0].contains('$(')`,message=`A command requires a literal executable name.`
	// +required
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The container's size: limits of cpu and memory, both required, and optional requests within them. Without it,
	// the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// The file of /work the standard output becomes.
	// +required
	Stdout ProcedureListStepStdout `json:"stdout"`
	// Directories the tool writes besides /work and /tmp, each an empty directory of its own for the step's run.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
}

// ProcedureListStepStdout is where a list step's standard output goes.
type ProcedureListStepStdout struct {
	// +kubebuilder:validation:Pattern=`^/work/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=512
	// +required
	File string `json:"file,omitempty"`
}

// ExtraActionSteps are the steps of a procedure's named extra action, each like a verify phase's step.
// +kubebuilder:validation:MinItems=1
// +kubebuilder:validation:MaxItems=16
type ExtraActionSteps []VerifyStep

// ---
// ProcedureStep is a part of the BackupProcedure schema.
// +kubebuilder:validation:XValidation:rule=`!has(self.seedFromImage) || (has(self.writablePaths) && self.seedFromImage.all(p, p in self.writablePaths))`,message=`A seeded directory is one of the step's writable paths.`
type ProcedureStep struct {
	// The binding of the phase's bindings whose granted credential the step receives, in its binding format.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Bind string `json:"bind,omitempty"`
	// Further environment variables of the step, by name.
	// +kubebuilder:validation:MaxProperties=128
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector. An entire $(parameters.name[*]) argument expands a declared string list; $(env.NAME) becomes that
	// variable of the step's own environment (its env or its binding's) when the program starts.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0`,message=`A command requires an executable name.`
	// +required
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The
	// class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure).
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Failures []ProcedureStepFailure `json:"failures,omitempty"`
	// The step's string outputs, files of /work it writes, by name, which later steps and the procedure's restoredCount
	// may name. They are recorded with the step.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Outputs map[string]ProcedureStepOutputsValue `json:"outputs,omitempty"`
	// The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both
	// required, and optional requests within them. Without it, the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's runtimeRef when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// The file artifact of the point the step reads as its standard input.
	// +optional
	Stdin *ProcedureStepStdin `json:"stdin,omitempty"`
	// Where the step's standard output goes: a file artifact of the point, a file of /work, or discard.
	// +optional
	Stdout *ProcedureStepStdout `json:"stdout,omitempty"`
	// Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files):
	// each is an empty directory of its own for the step's run, and the rest of its file system stays read-only.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
	// Writable directories that start as a copy of what the step's own image holds there instead of empty (the
	// configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the
	// step starts, the platform's program copies that directory of the step's image, files with their modes, directories
	// and symbolic links, into the empty directory the step then mounts in its place.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	SeedFromImage []ProcedureStepWritablePath `json:"seedFromImage,omitempty"`
}

// ---
// ProcedureStepFailure is a part of the BackupProcedure schema.
type ProcedureStepFailure struct {
	// +kubebuilder:validation:Pattern=`^[A-Z][A-Za-z]*$`
	// +kubebuilder:validation:MaxLength=64
	// +required
	Class string `json:"class,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +required
	Pattern string `json:"pattern,omitempty"`
}

// ---
// ProcedureStepOutputsValue is a part of the BackupProcedure schema.
type ProcedureStepOutputsValue struct {
	// +kubebuilder:validation:Pattern=`^/work/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=512
	// +required
	File string `json:"file,omitempty"`
	// +kubebuilder:validation:Enum="string"
	// +required
	Type string `json:"type,omitempty"`
}

// The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both
// required, and optional requests within them. Without it, the coordinator's defaults apply.
// +kubebuilder:validation:XValidation:rule=`isQuantity(self.limits.cpu) && isQuantity(self.limits.memory) && quantity(self.limits.cpu).isGreaterThan(quantity('0')) && quantity(self.limits.memory).isGreaterThan(quantity('0'))`,message=`The limits of cpu and memory are positive quantities.`
// +kubebuilder:validation:XValidation:rule=`!has(self.requests) || ((!has(self.requests.cpu) || (isQuantity(self.requests.cpu) && isQuantity(self.limits.cpu) && quantity(self.requests.cpu).compareTo(quantity(self.limits.cpu)) <= 0)) && (!has(self.requests.memory) || (isQuantity(self.requests.memory) && isQuantity(self.limits.memory) && quantity(self.requests.memory).compareTo(quantity(self.limits.memory)) <= 0)))`,message=`A request is a quantity no larger than its limit.`
type ProcedureStepResources struct {
	// +required
	Limits ProcedureStepResourcesLimits `json:"limits"`
	// What the container requests, within its limits; the limits when unset.
	// +optional
	Requests *ProcedureStepResourcesRequests `json:"requests,omitempty"`
}

// ---
// ProcedureStepResourcesLimits is a part of the BackupProcedure schema.
type ProcedureStepResourcesLimits struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +required
	Cpu string `json:"cpu,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +required
	Memory string `json:"memory,omitempty"`
}

// ---
// ProcedureStepResourcesRequests is a part of the BackupProcedure schema.
type ProcedureStepResourcesRequests struct {
	// The CPU the container requests, a quantity.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Cpu string `json:"cpu,omitempty"`
	// The memory the container requests, a quantity.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Memory string `json:"memory,omitempty"`
}

// ---
// ProcedureStepRuntimeRef is a part of the BackupProcedure schema.
type ProcedureStepRuntimeRef struct {
	// +kubebuilder:validation:Enum="BackupRuntime";"ClusterBackupRuntime"
	// +required
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// ProcedureStepStdin is a part of the BackupProcedure schema.
type ProcedureStepStdin struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	Artifact string `json:"artifact,omitempty"`
}

// ---
// ProcedureStepStdout is a part of the BackupProcedure schema.
// +kubebuilder:validation:XValidation:rule=`[has(self.artifact), has(self.discard), has(self.file)].filter(x, x).size() == 1`,message=`Choose one output artifact, one file of /work or discard.`
type ProcedureStepStdout struct {
	// The file artifact of the point the output becomes.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Artifact string `json:"artifact,omitempty"`
	// +kubebuilder:validation:Enum=true
	// +optional
	Discard bool `json:"discard,omitempty"`
	// A file of /work the standard output becomes, which the later steps of the run read, such as a listing another
	// image compares: it appears whole only after the program succeeded, and never replaces an existing file.
	// +kubebuilder:validation:Pattern=`^/work/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	File string `json:"file,omitempty"`
}

// ---
// ProcedureStepWritablePath is a part of the BackupProcedure schema.
// +kubebuilder:validation:Pattern=`^(/(\.[-_A-Za-z0-9][-._A-Za-z0-9]*|\.\.[-._A-Za-z0-9]+|[-_A-Za-z0-9][-._A-Za-z0-9]*))+$`
// +kubebuilder:validation:MaxLength=512
// +kubebuilder:validation:XValidation:rule=`!['/point', '/work', '/tmp', '/tools', '/yoink', '/run/yoink', '/bindings'].exists(r, self == r || self.startsWith(r + '/'))`,message=`A writable path is a directory of its own, outside the step runner's directories.`
type ProcedureStepWritablePath string

// ---
// PrepareStep is a part of the BackupProcedure schema.
// +kubebuilder:validation:XValidation:rule=`!has(self.seedFromImage) || (has(self.writablePaths) && self.seedFromImage.all(p, p in self.writablePaths))`,message=`A seeded directory is one of the step's writable paths.`
type PrepareStep struct {
	// The binding of the phase's bindings whose granted credential the step receives, in its binding format.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Bind string `json:"bind,omitempty"`
	// Further environment variables of the step, by name.
	// +kubebuilder:validation:MaxProperties=128
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector. An entire $(parameters.name[*]) argument expands a declared string list; $(env.NAME) becomes that
	// variable of the step's own environment (its env or its binding's) when the program starts.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0`,message=`A command requires an executable name.`
	// +required
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The
	// class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure).
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Failures []ProcedureStepFailure `json:"failures,omitempty"`
	// Key material the step writes into a file of /work or prints to its standard output, which the step's runner
	// encrypts to the coordinator alone; the coordinator puts it into the Restore's own Secret, which its recovery
	// services mount (files[].prepared) and which ends with the Restore's target.
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule=`self.filter(k, has(self[k].stdout)).size() <= 1`,message=`At most one secret output is the step's standard output.`
	// +optional
	Outputs map[string]PrepareStepOutputsValue `json:"outputs,omitempty"`
	// The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both
	// required, and optional requests within them. Without it, the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's runtimeRef when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files):
	// each is an empty directory of its own for the step's run, and the rest of its file system stays read-only.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
	// Writable directories that start as a copy of what the step's own image holds there instead of empty (the
	// configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the
	// step starts, the platform's program copies that directory of the step's image, files with their modes, directories
	// and symbolic links, into the empty directory the step then mounts in its place.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	SeedFromImage []ProcedureStepWritablePath `json:"seedFromImage,omitempty"`
}

// ---
// PrepareStepOutputsValue is a part of the BackupProcedure schema.
// +kubebuilder:validation:XValidation:rule=`has(self.file) != has(self.stdout)`,message=`A secret output is a file of /work or the step's standard output.`
type PrepareStepOutputsValue struct {
	// The file of /work the step writes the key material to.
	// +kubebuilder:validation:Pattern=`^/work/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	File string `json:"file,omitempty"`
	// The key material is the step's standard output, exactly as the program prints it (1 to 1024 bytes), for a tool
	// that writes no file, such as a command-line client in an image without a shell; at most one output of a step.
	// +kubebuilder:validation:Enum=true
	// +optional
	Stdout bool `json:"stdout,omitempty"`
	// +kubebuilder:validation:Enum="secret"
	// +required
	Type string `json:"type,omitempty"`
}

// ---
// ProcedureRestoreStep is a part of the BackupProcedure schema.
// +kubebuilder:validation:XValidation:rule=`has(self.exec) != has(self.materialize)`,message=`Choose one command or materialization step.`
// +kubebuilder:validation:XValidation:rule=`!has(self.materialize) || !(has(self.runtimeRef) || has(self.env) || has(self.bind) || has(self.stdin) || has(self.stdout) || has(self.outputs))`,message=`A materialization step takes only its own settings.`
// +kubebuilder:validation:XValidation:rule=`!has(self.seedFromImage) || (has(self.writablePaths) && self.seedFromImage.all(p, p in self.writablePaths))`,message=`A seeded directory is one of the step's writable paths.`
// +kubebuilder:validation:XValidation:rule=`!has(self.forEach) || !has(self.stdout)`,message=`A step for each item of a list writes no file.`
type ProcedureRestoreStep struct {
	// For a procedure of External points with an access action: the step whose output first shows the copy restricted,
	// its access list within the policy's allowed addresses: it writes the file externalPoints.copy.state.restricted
	// reads, such as the read of the access list right after the step that sets it. Once it succeeded, the restore holds
	// for 30 seconds before its next step, and the coordinator reads the copy with the access action meanwhile, while
	// the copy is still stable at its maker's; the restore goes on after the hold whatever that reading shows. The
	// steps count the copy exposed until a step's file shows it restricted, so a hold before that step would count too.
	// +optional
	Restricts bool `json:"restricts,omitempty"`
	// For a procedure of External points, runs the step once per item of a list an earlier restore step wrote, with
	// the item's fields as $(each.<as>.<path>): none for an empty list, and the first failure ends the step, within the
	// step's own time.
	// +optional
	ForEach *ProcedureStepForEach `json:"forEach,omitempty"`
	// The binding of the phase's bindings whose granted credential the step receives, in its binding format.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Bind string `json:"bind,omitempty"`
	// Files the step's program writes before the tool starts, for a procedure of External points: by path under /tmp
	// or /work, their content, which may name $(copy.outputs.<name>), such as the copy's certificate for a client of
	// the copy that reads it from a file. A step that names the copy in a file runs right after an inspect, as one
	// that names it in its arguments does.
	// +kubebuilder:validation:MaxProperties=8
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.matches('^/(tmp|work)/[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$'))`,message=`A step's file lies under /tmp or /work.`
	// +optional
	Files map[string]StringUpTo8192 `json:"files,omitempty"`
	// Further environment variables of the step, by name.
	// +kubebuilder:validation:MaxProperties=128
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector. An entire $(parameters.name[*]) argument expands a declared string list; $(env.NAME) becomes that
	// variable of the step's own environment (its env or its binding's) when the program starts.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0`,message=`A command requires an executable name.`
	// +optional
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The
	// class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure).
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Failures []ProcedureStepFailure `json:"failures,omitempty"`
	// +optional
	Materialize *ProcedureRestoreStepMaterialize `json:"materialize,omitempty"`
	// The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both
	// required, and optional requests within them. Without it, the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's runtimeRef when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// The file artifact of the point the step reads as its standard input.
	// +optional
	Stdin *ProcedureStepStdin `json:"stdin,omitempty"`
	// Where the step's standard output goes: a file artifact of the point, a file of /work, or discard.
	// +optional
	Stdout *ProcedureStepStdout `json:"stdout,omitempty"`
	// Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files):
	// each is an empty directory of its own for the step's run, and the rest of its file system stays read-only.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
	// Writable directories that start as a copy of what the step's own image holds there instead of empty (the
	// configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the
	// step starts, the platform's program copies that directory of the step's image, files with their modes, directories
	// and symbolic links, into the empty directory the step then mounts in its place.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	SeedFromImage []ProcedureStepWritablePath `json:"seedFromImage,omitempty"`
	// The step's string outputs, files of /work it writes, by name: what it reports, such as the number of objects it
	// restored, which the procedure's restoredCount may name. They are recorded with the step.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Outputs map[string]ProcedureStepOutputsValue `json:"outputs,omitempty"`
}

// ProcedureIntoStep is a step of an into: a command, or a materialize step that writes a versioned object set of the
// final point whole into the bucket of an into binding (into.<binding>), which must exist and be empty.
// +kubebuilder:validation:XValidation:rule=`has(self.exec) != has(self.materialize)`,message=`Choose one command or materialization step.`
// +kubebuilder:validation:XValidation:rule=`!has(self.materialize) || !(has(self.runtimeRef) || has(self.env) || has(self.bind) || has(self.stdin) || has(self.stdout) || has(self.outputs) || has(self.seedFromImage))`,message=`A materialization step takes only its own settings.`
// +kubebuilder:validation:XValidation:rule=`!has(self.seedFromImage) || (has(self.writablePaths) && self.seedFromImage.all(p, p in self.writablePaths))`,message=`A seeded directory is one of the step's writable paths.`
type ProcedureIntoStep struct {
	// The binding of the phase's bindings whose granted credential the step receives, in its binding format.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Bind string `json:"bind,omitempty"`
	// Further environment variables of the step, by name.
	// +kubebuilder:validation:MaxProperties=128
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector. An entire $(parameters.name[*]) argument expands a declared string list; $(env.NAME) becomes that
	// variable of the step's own environment (its env or its binding's) when the program starts.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0`,message=`A command requires an executable name.`
	// +optional
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The
	// class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure).
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Failures []ProcedureStepFailure `json:"failures,omitempty"`
	// +optional
	Materialize *ProcedureRestoreStepMaterialize `json:"materialize,omitempty"`
	// The step's string outputs, files of /work it writes, by name, which later steps and the procedure's restoredCount
	// may name. They are recorded with the step.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Outputs map[string]ProcedureStepOutputsValue `json:"outputs,omitempty"`
	// The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both
	// required, and optional requests within them. Without it, the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's runtimeRef when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// The file artifact of the point the step reads as its standard input.
	// +optional
	Stdin *ProcedureStepStdin `json:"stdin,omitempty"`
	// Where the step's standard output goes: a file artifact of the point, a file of /work, or discard.
	// +optional
	Stdout *ProcedureStepStdout `json:"stdout,omitempty"`
	// Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files):
	// each is an empty directory of its own for the step's run, and the rest of its file system stays read-only.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
	// Writable directories that start as a copy of what the step's own image holds there instead of empty (the
	// configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the
	// step starts, the platform's program copies that directory of the step's image, files with their modes, directories
	// and symbolic links, into the empty directory the step then mounts in its place.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	SeedFromImage []ProcedureStepWritablePath `json:"seedFromImage,omitempty"`
}

// ---
// ProcedureRestoreStepMaterialize puts a versioned object set of the point back, every version under its key with its
// metadata, each checked against the point's index and the capture's inventory: into a directory of the run volume
// (work/<name>, the input of later steps), into a bucket of the target (target.<binding>), or, as an into's step, into
// the bucket of an into binding (into.<binding>) of the existing store, which must be empty. A restore test
// into a target bucket writes only a sample of the set (sample) and reads each sampled object back; it reads every
// other object from the repository, checks it and discards it, so the target needs room for the sample only.
// A step may instead write only the keys an earlier restore step chose (keysFrom), still checking every object; and a
// restore test of a large set may read back only the stored copies that are due (verifyWithin).
// +kubebuilder:validation:XValidation:rule=`!has(self.sample) || self.destination.startsWith('target.')`,message=`Only a target bucket takes a sample; a directory of the run volume is the input of later steps and holds the whole set.`
// +kubebuilder:validation:XValidation:rule=`!has(self.sample) || !has(self.keysFrom)`,message=`A step writes a sample or the keys an earlier step chose, not both.`
type ProcedureRestoreStepMaterialize struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	Artifact string `json:"artifact,omitempty"`
	// +kubebuilder:validation:Pattern=`^((target|into)\.[a-zA-Z][a-zA-Z0-9_-]*|work/[a-z0-9][a-z0-9-]*)$`
	// +kubebuilder:validation:MaxLength=256
	// +required
	Destination string `json:"destination,omitempty"`
	// +kubebuilder:validation:Enum=true
	// +required
	PreserveObjectKeys bool `json:"preserveObjectKeys,omitempty"`
	// The bounds of a restore test's sample in a target bucket: one object of each form the set holds (keys that start
	// with @ or hold percent-encoded bytes, an object of several parts, objects with metadata, versions written with
	// and without the source's versioning, an empty object and more), the smallest of each, and then objects in a
	// fixed order as many as these bounds take. The same point always gives the same sample. Absent, at most 64 more
	// objects of at most 512Mi.
	// +optional
	Sample *ProcedureRestoreStepMaterializeSample `json:"sample,omitempty"`
	// A file of /work the step writes the inventory of what it wrote into, in the format of a capture's inventory
	// ({"objects": [{"key", "versionId", "size", "sha256"}]}): every object of the set, or a restore test's sample.
	// The verify steps that read the destination back compare it against this file.
	// +kubebuilder:validation:Pattern=`^/work/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	WrittenInventory string `json:"writtenInventory,omitempty"`
	// A file of /work an earlier restore step wrote, {"keys": [...]}: the step writes exactly these keys of the set into
	// its destination, in every mode, instead of the whole set or a sample, and still checks every object. A key the
	// set lacks or a key listed twice fails the step.
	// +kubebuilder:validation:Pattern=`^/work/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	KeysFrom string `json:"keysFrom,omitempty"`
	// How often a restore test reads back each stored copy of the set at least, for a set too large to read whole on
	// every test (a Go duration, such as 720h). A restore test then reads back the copies stored since the previous
	// test (by the tier's shortest restore-test interval and a day's margin) and a share of the older ones, so that
	// successive tests read every copy within this time; the objects it writes are always read and checked. Absent,
	// without a restore-test rule in the tier, or in a restore, every object is read.
	// +kubebuilder:validation:Pattern=`^([0-9]+h)?([0-9]+m)?$`
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=16
	// +optional
	VerifyWithin string `json:"verifyWithin,omitempty"`
	// How many objects the step's Job moves or checks at once, 16 when unset, which reached the link's limit to the
	// repository where it was measured. Its memory and CPU grow with the workers (64 MiB and a tenth of a CPU each
	// requested, twice the CPU and 128 MiB each at most).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +optional
	Workers *int32 `json:"workers,omitempty"`
}

// ProcedureRestoreStepMaterializeSample bounds the objects a restore test's sample takes beyond one of each form.
// +kubebuilder:validation:XValidation:rule=`!has(self.maxBytes) || (isQuantity(self.maxBytes) && quantity(self.maxBytes).compareTo(quantity('0')) >= 0)`,message=`maxBytes is a quantity of bytes.`
type ProcedureRestoreStepMaterializeSample struct {
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100000
	// +optional
	MaxObjects *int32 `json:"maxObjects,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +optional
	MaxBytes string `json:"maxBytes,omitempty"`
}

// ---
// VerifyStep is a part of the BackupProcedure schema.
// +kubebuilder:validation:XValidation:rule=`!has(self.seedFromImage) || (has(self.writablePaths) && self.seedFromImage.all(p, p in self.writablePaths))`,message=`A seeded directory is one of the step's writable paths.`
type VerifyStep struct {
	// The binding of the phase's bindings whose granted credential the step receives, in its binding format.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Bind string `json:"bind,omitempty"`
	// Files the step's program writes before the tool starts, for a procedure of External points: by path under /tmp
	// or /work, their content, which may name $(copy.outputs.<name>), such as the copy's certificate for a tool that
	// reads it from a file.
	// +kubebuilder:validation:MaxProperties=8
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.matches('^/(tmp|work)/[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$'))`,message=`A step's file lies under /tmp or /work.`
	// +optional
	Files map[string]StringUpTo8192 `json:"files,omitempty"`
	// Further environment variables of the step, by name.
	// +kubebuilder:validation:MaxProperties=128
	// +optional
	Env map[string]StringUpTo8192 `json:"env,omitempty"`
	// Argument vector. An entire $(parameters.name[*]) argument expands a declared string list; $(env.NAME) becomes that
	// variable of the step's own environment (its env or its binding's) when the program starts.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule=`size(self[0]) > 0`,message=`A command requires an executable name.`
	// +required
	Exec []StringUpTo8192 `json:"exec,omitempty"`
	// The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The
	// class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure).
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Failures []ProcedureStepFailure `json:"failures,omitempty"`
	// The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both
	// required, and optional requests within them. Without it, the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose image the step runs in; the procedure's runtimeRef when unset.
	// +optional
	RuntimeRef *ProcedureStepRuntimeRef `json:"runtimeRef,omitempty"`
	// The file artifact of the point the step reads as its standard input.
	// +optional
	Stdin *ProcedureStepStdin `json:"stdin,omitempty"`
	// Where the step's standard output goes: a file artifact of the point, a file of /work, or discard.
	// +optional
	Stdout *ProcedureStepStdout `json:"stdout,omitempty"`
	// Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files):
	// each is an empty directory of its own for the step's run, and the rest of its file system stays read-only.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ProcedureStepWritablePath `json:"writablePaths,omitempty"`
	// Writable directories that start as a copy of what the step's own image holds there instead of empty (the
	// configuration directory a tool renders into beside the files it ships, say), each one of writablePaths: before the
	// step starts, the platform's program copies that directory of the step's image, files with their modes, directories
	// and symbolic links, into the empty directory the step then mounts in its place.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	SeedFromImage []ProcedureStepWritablePath `json:"seedFromImage,omitempty"`
	// The step's string outputs, files of /work it writes, by name: what it reports, such as the number of objects it
	// verified, which the procedure's restoredCount may name. They are recorded with the step.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Outputs map[string]ProcedureStepOutputsValue `json:"outputs,omitempty"`
}

// ---
// BackupProcedureArtifactsValue is a part of the BackupProcedure schema.
// +kubebuilder:validation:XValidation:rule=`self.type == 'file' ? has(self.path) && !has(self.inventory) && !has(self.source) && !has(self.workers) : has(self.inventory) && has(self.source) && !has(self.path) && !has(self.allowEmpty)`,message=`A file needs a path. An object set needs an inventory and source; only an object set has workers.`
type BackupProcedureArtifactsValue struct {
	// Permit zero bytes for this file artifact.
	// +optional
	AllowEmpty bool `json:"allowEmpty,omitempty"`
	// +kubebuilder:validation:Pattern=`^/point/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Inventory string `json:"inventory,omitempty"`
	// +kubebuilder:validation:Pattern=`^/point/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Path string `json:"path,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Source string `json:"source,omitempty"`
	// +kubebuilder:validation:Enum="file";"versionedObjectSet"
	// +required
	Type string `json:"type,omitempty"`
	// How many objects of the set the seal stores at once, 4 when unset; a seal of several sets moves the most any of
	// them names. Its memory and CPU grow with the workers like a materialize's (64 MiB and a tenth of a CPU each
	// requested, twice the CPU and 128 MiB each at most), and a set of many large objects stores in a fraction of the
	// time.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +optional
	Workers *int32 `json:"workers,omitempty"`
}

// ---
// BackupProcedureCaptureBindingsValue is a part of the BackupProcedure schema.
type BackupProcedureCaptureBindingsValue struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ConfigRef string `json:"configRef,omitempty"`
	// +kubebuilder:validation:Pattern=`^(subjectRef|inputs\.[a-zA-Z][a-zA-Z0-9_-]*)$`
	// +kubebuilder:validation:MaxLength=256
	// +required
	From string `json:"from,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	GrantRef string `json:"grantRef,omitempty"`
}

// ---
// BackupProcedureInputTypesValue is a part of the BackupProcedure schema.
type BackupProcedureInputTypesValue struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	APIVersion string `json:"apiVersion,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	Kind string `json:"kind,omitempty"`
}

// BackupProcedureChain names the two capture outputs that bound a delta point: where it starts, which is where the
// previous point ends, and where it ends. Their values are short words, such as a time or a sequence number, never data.
type BackupProcedureChain struct {
	// The capture output that holds where the point starts.
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*$`
	// +kubebuilder:validation:MaxLength=64
	// +required
	From string `json:"from"`
	// The capture output that holds where the point ends, which the next point starts at.
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*$`
	// +kubebuilder:validation:MaxLength=64
	// +required
	To string `json:"to"`
}

// The kinds of existing store a Restore in mode into may restore this kind's final point into, the move of an
// app's data into a new store of its own; absent means none. Its steps are actions.into, which write into the
// target through intoBindings.
type BackupProcedureInto struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=apiVersion
	// +listMapKey=kind
	// +required
	TargetTypes []BackupProcedureInputTypesValue `json:"targetTypes,omitempty"`
}

// BackupProcedureRestoredCount names the step output that counts the objects a restore wrote.
type BackupProcedureRestoredCount struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Output string `json:"output"`
}

// BackupProcedureRecover is how a Restore in mode recover overwrites the data set's own subject with a chosen point.
type BackupProcedureRecover struct {
	// What a recover overwrites and loses, in plain words: the person reads it before they confirm the recover, and the
	// Restore's status says it while the recover runs. $(point.time) becomes the time of the chosen point's run.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +required
	Description string `json:"description"`
	// The workloads of the subject's namespace that must run no Pod while the recover writes, such as the app's
	// writers: the command line refuses a recover while one runs, and the coordinator fails the Restore before its first
	// recover step. Stopping them before and starting them after is the person's change; the platform never stops an
	// app.
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	Stopped []BackupProcedureRecoverWorkload `json:"stopped,omitempty"`
}

// BackupProcedureRecoverWorkload is a workload of the subject's namespace by its kind and name.
type BackupProcedureRecoverWorkload struct {
	// +kubebuilder:validation:Enum="Deployment";"StatefulSet"
	// +required
	Kind string `json:"kind"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
}

// BackupProcedureBeside is how a Restore in mode beside restores the procedure's kind next to the live data.
type BackupProcedureBeside struct {
	// +required
	Store BackupProcedureBesideStore `json:"store"`
}

// BackupProcedureBesideStore is the new store a Restore in mode beside creates and restores into: an object of the
// subject's own API version and kind in the subject's namespace, named <subject>-restore-<the first 8 characters of
// the Restore's UID> (the subject's name shortened so the name stays within 63 characters), labelled with the
// Restore's UID, whose spec holds the subject's fields that copy names and nothing else. The coordinator never
// deletes it: it stays until a person removes it, also when the restore fails.
type BackupProcedureBesideStore struct {
	// The fields of the subject's spec the new store takes over, such as the instance or class that places it next
	// to the subject and its size, as dot-separated paths below spec; a field the subject does not set stays unset.
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +optional
	Copy []BesideFieldPath `json:"copy,omitempty"`
}

// BesideFieldPath is a field of a subject's spec as a dot-separated path, such as spec.instanceRef.
// +kubebuilder:validation:Pattern=`^spec(\.[A-Za-z_][A-Za-z0-9_-]*)+$`
// +kubebuilder:validation:MaxLength=256
type BesideFieldPath string

// ---
// BackupProcedureIntoBindingsValue is a part of the BackupProcedure schema.
type BackupProcedureIntoBindingsValue struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ConfigRef string `json:"configRef,omitempty"`
	// +kubebuilder:validation:Enum="target"
	// +required
	From string `json:"from,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	GrantRef string `json:"grantRef,omitempty"`
}

// ---
// BackupProcedureParametersValue is a part of the BackupProcedure schema.
// +kubebuilder:validation:MaxItems=256
type BackupProcedureParametersValue []StringUpTo8192

// ---
// BackupProcedurePrepareBindingsValue is a part of the BackupProcedure schema.
type BackupProcedurePrepareBindingsValue struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ConfigRef string `json:"configRef,omitempty"`
	// +kubebuilder:validation:Enum="subjectRef"
	// +required
	From string `json:"from,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	GrantRef string `json:"grantRef,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupProcedure{}, &BackupProcedureList{}, &ClusterBackupProcedure{}, &ClusterBackupProcedureList{})
}
