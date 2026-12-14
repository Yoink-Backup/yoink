package v1alpha2

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SwitchoverPlan is one cluster switchover: its mode, its source and target clusters, the bindings it needs, the
// object restore's policy, the data it moves and the steps of each phase (docs/switchover.md). The offline program
// reads it from files (yoink --offline switchover); applying it to a cluster only validates it.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=switchoverplans,singular=switchoverplan
type SwitchoverPlan struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The switchover: its mode, its source and target clusters, the repositories of the source's points, the bindings,
	// the object restore's policy, the data it moves and the steps of each phase.
	// +required
	Spec SwitchoverPlanSpec `json:"spec"`
}

// SwitchoverPlanList is a list of SwitchoverPlan objects.
//
// +kubebuilder:object:root=true
type SwitchoverPlanList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []SwitchoverPlan `json:"items"`
}

// ---
// SwitchoverPlanSpec is a part of the SwitchoverPlan schema.
// +kubebuilder:validation:XValidation:rule=`self.mode != 'fresh' || self.target.cluster != self.source.cluster`,message=`A fresh switchover's target is a cluster of its own: its name differs from the source's.`
// +kubebuilder:validation:XValidation:rule=`self.mode != 'adopt' || self.target.cluster == self.source.cluster`,message=`An adopt switchover's target becomes the source: it takes the source's cluster name.`
// +kubebuilder:validation:XValidation:rule=`self.mode != 'fresh' || !has(self.phases.freeze)`,message=`A fresh switchover freezes nothing: the source keeps running untouched.`
// +kubebuilder:validation:XValidation:rule=`self.mode != 'adopt' || !has(self.phases.discard)`,message=`Only a fresh switchover discards its target: an adopt target is the source's successor.`
// +kubebuilder:validation:XValidation:rule=`self.mode != 'adopt' || !has(self.phases.reset)`,message=`Only a fresh switchover resets its target for a rerun: an adopt target is the source's successor.`
type SwitchoverPlanSpec struct {
	// fresh: the target is a cluster of its own, built by its own configuration management; adopt: the target takes
	// over the source's objects and external resources.
	// +kubebuilder:validation:Enum=fresh;adopt
	// +required
	Mode string `json:"mode,omitempty"`
	// The cluster the switchover moves away from.
	// +required
	Source SwitchoverPlanSource `json:"source"`
	// The cluster the switchover moves to.
	// +required
	Target SwitchoverPlanTarget `json:"target"`
	// Where the source's points lie, as an offline restore takes them.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +required
	Repositories []SwitchoverPlanRepository `json:"repositories,omitempty"`
	// The bindings the steps use, by name: their values come from --bind at run time or from a step's output.
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=name
	// +optional
	Bindings []SwitchoverPlanBinding `json:"bindings,omitempty"`
	// How the run restores the source's Kubernetes objects: the policy documents that classify them and what an unmatched
	// object does.
	// +optional
	Objects *SwitchoverPlanObjects `json:"objects,omitempty"`
	// The data sets the run moves: each pair of map restores a source data set's point into a target data set.
	// +optional
	Data *SwitchoverPlanData `json:"data,omitempty"`
	// The steps of each phase. A run takes provision, restore, precheck, freeze, activate and verify in order; retire,
	// rollback and discard are commands of their own, and a rerun takes reset before restore.
	// +required
	Phases SwitchoverPlanPhases `json:"phases"`
	// Where the run writes its Switchover record while it runs and when it ends: into the target, into the source, or
	// into both (the default). Each copy goes through that cluster's API binding; a cluster whose binding the run does
	// not have, or not yet, gets none. A copy in the source keeps the run's history after its target is removed.
	// +kubebuilder:validation:Enum=target;source;both
	// +optional
	Records string `json:"records,omitempty"`
}

// ---
// SwitchoverPlanSource is a part of the SwitchoverPlan schema.
type SwitchoverPlanSource struct {
	// The source cluster as the repositories name it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Cluster string `json:"cluster,omitempty"`
	// The binding of the source's API server, absent or unreachable in a disaster.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	APIBinding string `json:"apiBinding,omitempty"`
}

// ---
// SwitchoverPlanTarget is a part of the SwitchoverPlan schema.
type SwitchoverPlanTarget struct {
	// The target cluster as the repositories will name it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Cluster string `json:"cluster,omitempty"`
	// The binding of the target's API server.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	APIBinding string `json:"apiBinding,omitempty"`
}

// ---
// SwitchoverPlanRepository is a part of the SwitchoverPlan schema.
type SwitchoverPlanRepository struct {
	// The site the repository belongs to, a name the plan's review and a data step's import show.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Site string `json:"site,omitempty"`
	// <region>/<bucket> of the points.
	// +kubebuilder:validation:Pattern=`^[^/]+/[^/@]+$`
	// +kubebuilder:validation:MaxLength=255
	// +required
	Bucket string `json:"bucket,omitempty"`
	// <region>/<bucket> of the objects the points reference.
	// +kubebuilder:validation:Pattern=`^[^/]+/[^/@]+$`
	// +kubebuilder:validation:MaxLength=255
	// +optional
	ObjectBucket string `json:"objectBucket,omitempty"`
	// The store's base URL.
	// +kubebuilder:validation:Pattern=`^https?://`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
}

// ---
// SwitchoverPlanBinding is a part of the SwitchoverPlan schema.
type SwitchoverPlanBinding struct {
	// The binding's name, which the steps' bind and the clusters' apiBinding name.
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9]*$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// The ClusterBindingFormat of its keys.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	FormatRef string `json:"formatRef,omitempty"`
	// Whether the run may go on without it (a step that needs it is skipped with when sourceReachable).
	// +optional
	Required *bool `json:"required,omitempty"`
	// The step output it comes from, instead of --bind.
	// +optional
	From *SwitchoverPlanOutputRef `json:"from,omitempty"`
}

// ---
// SwitchoverPlanOutputRef is a part of the SwitchoverPlan schema.
type SwitchoverPlanOutputRef struct {
	// The phase of the step.
	// +kubebuilder:validation:Enum=provision;reset;restore;precheck;freeze;activate;verify;retire;rollback;discard
	// +required
	Phase string `json:"phase,omitempty"`
	// The action step whose output it is.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Step string `json:"step,omitempty"`
	// The output, one its action declares as a binding.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Output string `json:"output,omitempty"`
}

// ---
// SwitchoverPlanObjects is a part of the SwitchoverPlan schema.
type SwitchoverPlanObjects struct {
	// The data set whose point the object restore takes, <namespace>/<data set>: the procedure steps on it receive the
	// object settings through the parameters named below, and its check classifies its newest point.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=317
	// +required
	DataSet string `json:"dataSet,omitempty"`
	// The parameters of the data set's procedure that receive the plan's object settings.
	// +optional
	Parameters *SwitchoverPlanObjectParameters `json:"parameters,omitempty"`
	// The extra action of the data set's procedure that classifies a point under the object settings, and the report
	// it writes.
	// +optional
	Check *SwitchoverPlanObjectCheck `json:"check,omitempty"`
	// The policy documents of the object restore, merged in order: a path inside the procedure's runtime (beginning
	// with /), a file beside the plan, or a document inline.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Policy []apiextensionsv1.JSON `json:"policy,omitempty"`
	// What happens to an object no class of the policy takes.
	// +kubebuilder:validation:Enum=fail;skip;carry
	// +optional
	Unmatched string `json:"unmatched,omitempty"`
}

// ---
// SwitchoverPlanObjectParameters are the parameters of the procedure of the objects' data set that receive the
// plan's object settings, each as plain values, without option names; a setting whose parameter is not named reaches
// no step.
type SwitchoverPlanObjectParameters struct {
	// Receives the policy documents, one value per document: its path as the step sees it (a path inside the runtime as
	// the plan gives it, a document of the plan as a file below the step's /work).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Policy string `json:"policy,omitempty"`
	// Receives the plan's mode.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Mode string `json:"mode,omitempty"`
	// Receives what happens to an object no class takes (unmatched; fail when the plan gives none).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Unmatched string `json:"unmatched,omitempty"`
	// Receives the run's ID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Run string `json:"run,omitempty"`
}

// ---
// SwitchoverPlanObjectCheck is the extra action of the procedure of the objects' data set that classifies a point
// under the plan's object settings, before a new run provisions anything and when `switchover plan` classifies.
type SwitchoverPlanObjectCheck struct {
	// The procedure's extra action, replayed on the point without a target, with the object settings' parameters.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Action string `json:"action,omitempty"`
	// The file of the work directory the action writes its report to: a JSON object whose unmatched lists the objects
	// no class takes (a problem under unmatched fail) and whose failed maps an object to why it does not restore.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][-A-Za-z0-9._]*$`
	// +kubebuilder:validation:MaxLength=128
	// +required
	Report string `json:"report,omitempty"`
}

// ---
// SwitchoverPlanData is a part of the SwitchoverPlan schema.
type SwitchoverPlanData struct {
	// cluster: an import in the target serves the target's restores; workstation: offline restores and replays.
	// +kubebuilder:validation:Enum=cluster;workstation
	// +optional
	Via string `json:"via,omitempty"`
	// The platform's namespace in the target, whose broker serves imports: where a data step keeps its import's
	// Secrets for the step's duration. Required with a data step.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// What every pair takes unless a step says otherwise.
	// +optional
	Defaults *SwitchoverPlanDataDefaults `json:"defaults,omitempty"`
	// The pairs of source and target data sets, <namespace>/<data set> each; a data set the map does not name is not
	// restored.
	// +kubebuilder:validation:MaxItems=256
	// +optional
	Map []SwitchoverPlanDataPair `json:"map,omitempty"`
}

// ---
// SwitchoverPlanDataDefaults is a part of the SwitchoverPlan schema.
type SwitchoverPlanDataDefaults struct {
	// latest, final (taken after a write stop or the freeze) or a point's ID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Point string `json:"point,omitempty"`
}

// ---
// SwitchoverPlanDataPair is a part of the SwitchoverPlan schema.
type SwitchoverPlanDataPair struct {
	// The source's data set whose point is restored, <namespace>/<data set>.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=317
	// +required
	From string `json:"from,omitempty"`
	// The target's data set it is restored into, <namespace>/<data set>.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=317
	// +required
	To string `json:"to,omitempty"`
	// The pairs, each named by its from, whose restores must have succeeded before this pair's restore starts: a data
	// step restores a pair only after them, and only then releases the store servers of its target data set that the
	// restore hold keeps waiting (switchover.holdWaitingDataSets). Pairs that come after no unrestored pair restore at
	// the same time.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:items:MaxLength=317
	// +listType=set
	// +optional
	After []string `json:"after,omitempty"`
}

// ---
// SwitchoverPlanPhases is a part of the SwitchoverPlan schema.
type SwitchoverPlanPhases struct {
	// Builds and readies the target.
	// +optional
	Provision *SwitchoverPlanPhase `json:"provision,omitempty"`
	// fresh only: puts the provisioned target's held stores back for another attempt of the phases after provision;
	// never part of run, a rerun takes it before restore.
	// +optional
	Reset *SwitchoverPlanPhase `json:"reset,omitempty"`
	// Restores the objects and the data into the target.
	// +optional
	Restore *SwitchoverPlanPhase `json:"restore,omitempty"`
	// Checks the target before anything moves to it.
	// +optional
	Precheck *SwitchoverPlanPhase `json:"precheck,omitempty"`
	// adopt only.
	// +optional
	Freeze *SwitchoverPlanPhase `json:"freeze,omitempty"`
	// Moves the traffic and the names to the target.
	// +optional
	Activate *SwitchoverPlanPhase `json:"activate,omitempty"`
	// Checks the target after it took over.
	// +optional
	Verify *SwitchoverPlanPhase `json:"verify,omitempty"`
	// Never part of run: its own command.
	// +optional
	Retire *SwitchoverPlanPhase `json:"retire,omitempty"`
	// Further steps after the automatic undo of what ran.
	// +optional
	Rollback *SwitchoverPlanPhase `json:"rollback,omitempty"`
	// fresh only: removes the target instead of moving on; never part of run, its own command.
	// +optional
	Discard *SwitchoverPlanPhase `json:"discard,omitempty"`
}

// ---
// SwitchoverPlanPhase is a part of the SwitchoverPlan schema.
// +kubebuilder:validation:XValidation:rule=`self.steps.all(s, self.steps.exists_one(o, o.name == s.name))`,message=`Each step of a phase has a name of its own.`
type SwitchoverPlanPhase struct {
	// The phase's steps, which run in order.
	// +kubebuilder:validation:MaxItems=32
	// +required
	Steps []SwitchoverPlanStep `json:"steps"`
}

// ---
// SwitchoverPlanStep is a part of the SwitchoverPlan schema.
// +kubebuilder:validation:XValidation:rule=`self.type != 'action' || has(self.actionRef)`,message=`An action step names its action.`
// +kubebuilder:validation:XValidation:rule=`self.type != 'procedure' || (has(self.dataSet) && has(self.action))`,message=`A procedure step names its data set and the procedure's action.`
// +kubebuilder:validation:XValidation:rule=`self.type != 'backup' || has(self.dataSets)`,message=`A backup step names its data sets.`
// +kubebuilder:validation:XValidation:rule=`self.type != 'confirm' || has(self.message)`,message=`A confirm step says what the person confirms.`
// +kubebuilder:validation:XValidation:rule=`!has(self.where) || self.where == 'workstation' || has(self.namespace)`,message=`A step in a cluster names the namespace of its Pod.`
// +kubebuilder:validation:XValidation:rule=`!has(self.kind) || self.kind != 'check' || !(self.type in ['data', 'backup', 'confirm', 'reset'])`,message=`A data, backup, confirm or reset step changes something: it is no check.`
// +kubebuilder:validation:XValidation:rule=`!has(self.kind) || self.kind != 'check' || self.type != 'procedure' || !has(self.action) || self.action != 'restore'`,message=`A procedure step of the action restore changes the target: it is no check.`
type SwitchoverPlanStep struct {
	// The step's name, its own within the phase.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// What the step runs. action: a SwitchoverAction (actionRef). procedure: an action of a data set's procedure on one
	// of its points. data: a restore of each selected pair of spec.data.map. backup: Backups in the source, awaited until
	// sealed. confirm: a stop until a person confirms. reset: in the phase reset only, each selected pair's target store
	// put back for the next data step, which then replaces what it holds.
	// +kubebuilder:validation:Enum=action;procedure;data;backup;confirm;reset
	// +required
	Type string `json:"type,omitempty"`
	// Runs the step only while the source's API answers (sourceReachable) or only while it does not
	// (sourceUnreachable), and skips it otherwise; always when unset.
	// +kubebuilder:validation:Enum=sourceReachable;sourceUnreachable
	// +optional
	When string `json:"when,omitempty"`
	// A confirmation before or after the step.
	// +kubebuilder:validation:Enum=before;after
	// +optional
	Confirm string `json:"confirm,omitempty"`
	// What a failure of the step does: stop (the default) ends the run there; continue records it and goes on with
	// the next step.
	// +kubebuilder:validation:Enum=stop;continue
	// +optional
	OnFailure string `json:"onFailure,omitempty"`
	// Whether the step only checks (check) or may change something (change). A run with --keep-going goes on past a
	// failed check with the checks after it and stops before the next step that may change something. Unset: check for
	// an action step whose action is readOnly and for a procedure step of the action verify, change for every other
	// step. An action with an undo, a procedure step of the action restore, and a data, backup, confirm or reset step
	// are never a check.
	// +kubebuilder:validation:Enum=check;change
	// +optional
	Kind string `json:"kind,omitempty"`
	// A procedure step's: fail when the restore it runs restored nothing (its procedure's restoredCount at "0"), instead
	// of succeeding with the reason RestoredNothing, for runs whose restore must take objects.
	// +optional
	RequireRestored bool `json:"requireRestored,omitempty"`

	// The SwitchoverAction an action step runs.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ActionRef string `json:"actionRef,omitempty"`
	// The action's parameters.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	With map[string]apiextensionsv1.JSON `json:"with,omitempty"`
	// The step's bindings: the action's or the procedure's binding names to the plan's.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Bind map[string]string `json:"bind,omitempty"`
	// Where an action step runs: on this workstation (default), or as a Pod in the target or source cluster.
	// +kubebuilder:validation:Enum=workstation;target;source
	// +optional
	Where string `json:"where,omitempty"`
	// The namespace of the Pod an action step runs as in the target or source cluster (where target or source).
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// The engine network the step joins: none (default), default or a named network.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Network string `json:"network,omitempty"`
	// How long an action step may run; one hour when unset.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
	// A discard step only: once it is done the target cluster no longer exists, and the run's lease there went with
	// it, so the discard neither releases that lease nor takes it again when it resumes.
	// +optional
	RemovesTarget bool `json:"removesTarget,omitempty"`
	// A removesTarget step's: how the run proves the target gone when its API no longer answers, an action whose run
	// command exits 0 only on the hosting's positive answer that the target does not exist (a lookup of the cluster by
	// its ID that finds none) and otherwise not. Only then does the discard go on without the target's platform check
	// and lease, and the journal keeps the check's output as the evidence; a target that merely does not answer, or
	// one whose check exits otherwise, fails the discard. A reachable target is checked and leased as always.
	// +optional
	GoneWhen *SwitchoverPlanGoneWhen `json:"goneWhen,omitempty"`

	// A procedure step's data set, <namespace>/<data set>.
	// +kubebuilder:validation:MaxLength=317
	// +optional
	DataSet string `json:"dataSet,omitempty"`
	// latest, final or a point's ID.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Point string `json:"point,omitempty"`
	// The procedure's action: restore, verify or an extra action's name.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Action string `json:"action,omitempty"`
	// The procedure's parameters set for this step, each a list of arguments as the procedure declares it.
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Set map[string][]StringUpTo8192 `json:"set,omitempty"`

	// The data or reset step's pairs of spec.data.map, by source data set; all by default.
	// +kubebuilder:validation:MaxItems=256
	// +optional
	Select []string `json:"select,omitempty"`

	// A backup step's data sets, <namespace>/<data set>.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	DataSets []string `json:"dataSets,omitempty"`
	// A backup taken after a write stop or the freeze: the final points.
	// +optional
	Final bool `json:"final,omitempty"`

	// What a confirm step asks.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Message string `json:"message,omitempty"`
	// The outputs and reports a confirmation shows, as <step>.<output>.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Show []string `json:"show,omitempty"`
	// What the person types to confirm; the run's ID by default.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Phrase string `json:"phrase,omitempty"`
}

// SwitchoverAction is one reusable step of a switchover: a runtime, a command, its parameters, the bindings it
// needs, its outputs, and optionally a check and an undo (docs/switchover.md).
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=switchoveractions,singular=switchoveraction
type SwitchoverAction struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The action: its runtime, parameters, bindings and outputs, the command it runs, and its check and undo.
	// +required
	Spec SwitchoverActionSpec `json:"spec"`
}

// SwitchoverActionList is a list of SwitchoverAction objects.
//
// +kubebuilder:object:root=true
type SwitchoverActionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []SwitchoverAction `json:"items"`
}

// ---
// SwitchoverActionSpec is a part of the SwitchoverAction schema.
// +kubebuilder:validation:XValidation:rule=`!has(self.readOnly) || !self.readOnly || !has(self.undo)`,message=`A readOnly action changes nothing: it has no undo.`
type SwitchoverActionSpec struct {
	// What the action does, and how it asks the owner of what it changes.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Description string `json:"description,omitempty"`
	// The runtime whose upstream image runs the action.
	// +required
	RuntimeRef SwitchoverActionRuntimeRef `json:"runtimeRef"`
	// The action's parameters, by name.
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Parameters map[string]SwitchoverActionParameter `json:"parameters,omitempty"`
	// The bindings the action needs, by its own names, which a plan step maps to the plan's.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Bindings map[string]SwitchoverActionBinding `json:"bindings,omitempty"`
	// The command that does what the action does.
	// +required
	Run SwitchoverActionCommand `json:"run"`
	// Exits 0 when what run does is done already, which makes the step resumable.
	// +optional
	Check *SwitchoverActionCommand `json:"check,omitempty"`
	// Takes back what run did, from run's record (/work/record.json).
	// +optional
	Undo *SwitchoverActionCommand `json:"undo,omitempty"`
	// What the action reports, each a file of /work/out: a value later steps name, or a binding.
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	// +optional
	Outputs []SwitchoverActionOutput `json:"outputs,omitempty"`
	// Whether run may be repeated after an interruption.
	// +optional
	Idempotent bool `json:"idempotent,omitempty"`
	// Whether the action changes nothing: it only reads, waits and reports. A plan step of it is a check (its kind)
	// unless the step says otherwise. A readOnly action has no undo.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`
	// The parameters that name what the action waits for, so that a plan's review refuses a wait on a condition the
	// resource's kind never sets.
	// +optional
	Waits *SwitchoverActionWait `json:"waits,omitempty"`
}

// ---
// SwitchoverActionWait is a part of the SwitchoverAction schema: the parameters of an action that waits on a
// condition of a resource's objects.
type SwitchoverActionWait struct {
	// The parameter that names the resource, as <group>/<resource> (core/<resource> for the core group).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Resource string `json:"resource,omitempty"`
	// The parameter that names the condition, as <type>=<status> or <type>; an empty value waits on none.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Condition string `json:"condition,omitempty"`
}

// ---
// SwitchoverActionRuntimeRef is a part of the SwitchoverAction schema.
type SwitchoverActionRuntimeRef struct {
	// ClusterBackupRuntime, the one kind an action names.
	// +kubebuilder:validation:Enum="ClusterBackupRuntime"
	// +required
	Kind string `json:"kind,omitempty"`
	// The runtime's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// SwitchoverActionParameter is a part of the SwitchoverAction schema.
// +kubebuilder:validation:XValidation:rule=`!has(self.enum) || self.type == 'string' || self.type == 'list'`,message=`Only a string or a list parameter names the values it takes.`
type SwitchoverActionParameter struct {
	// The JSON type a step's value must have: string, list (an array), bool, number or object.
	// +kubebuilder:validation:Enum=string;list;bool;number;object
	// +required
	Type string `json:"type,omitempty"`
	// The values the action takes: a string parameter's value, or each item of a list parameter, is one of them.
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	// +optional
	Enum []StringUpTo512 `json:"enum,omitempty"`
	// The value when a step sets none; without one the parameter is required.
	// +optional
	Default *apiextensionsv1.JSON `json:"default,omitempty"`
	// What the parameter means, for the plan's review.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Description string `json:"description,omitempty"`
}

// ---
// SwitchoverActionBinding is a part of the SwitchoverAction schema.
type SwitchoverActionBinding struct {
	// The ClusterBindingFormat of its keys.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	FormatRef string `json:"formatRef,omitempty"`
	// Whether a step runs without it when the plan's binding it names comes from a step's output (from) and that
	// step has not succeeded in the run: the step then sees no /bindings/<name>. A succeeded step's secret output that
	// the run does not hold is still given with --bind, and a binding given with --bind always reaches the step.
	// +optional
	Optional bool `json:"optional,omitempty"`
}

// ---
// SwitchoverActionCommand is a part of the SwitchoverAction schema.
type SwitchoverActionCommand struct {
	// The program and its arguments, with $(parameters.<name>) and $(parameters.<name>[*]) expanded.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +required
	Exec []StringUpTo8192 `json:"exec,omitempty"`
}

// ---
// SwitchoverActionOutput is a part of the SwitchoverAction schema.
type SwitchoverActionOutput struct {
	// The output's name, which a plan's binding (from.output) and a confirmation's show name.
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9]*$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// The file of /work/out the action writes it to.
	// +kubebuilder:validation:Pattern=`^/work/out/[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`
	// +kubebuilder:validation:MaxLength=512
	// +required
	Path string `json:"path,omitempty"`
	// A binding for later steps: a directory of key files.
	// +optional
	Binding bool `json:"binding,omitempty"`
	// Never journalled in plain text.
	// +optional
	Secret bool `json:"secret,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &SwitchoverPlan{}, &SwitchoverPlanList{}, &SwitchoverAction{}, &SwitchoverActionList{})
}

// Switchover is the record of one switchover run, which the run writes while it runs and when it ends into its
// target cluster, its source cluster or both (the plan's records): its phases and steps as they run, who confirmed
// what, and its outcome, without any output marked secret. The console lists it as it lists restores.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=switchovers,singular=switchover
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.source`
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.target`
// +kubebuilder:printcolumn:name="Outcome",type=string,JSONPath=`.spec.outcome`
type Switchover struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The run as it ran: its plan, clusters, outcome and points, and its phases and steps.
	// +required
	Spec SwitchoverSpec `json:"spec"`
}

// SwitchoverList is a list of Switchover objects.
//
// +kubebuilder:object:root=true
type SwitchoverList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []Switchover `json:"items"`
}

// ---
// SwitchoverSpec is a part of the Switchover schema.
type SwitchoverSpec struct {
	// The run's ID, sw-<its start in UTC as yyyymmddthhmmssz>-<four hex digits>, which also names the object.
	// +kubebuilder:validation:MaxLength=64
	// +required
	RunID string `json:"runID,omitempty"`
	// The plan's mode, fresh or adopt.
	// +kubebuilder:validation:Enum=fresh;adopt
	// +required
	Mode string `json:"mode,omitempty"`
	// The SwitchoverPlan's name.
	// +kubebuilder:validation:MaxLength=253
	// +required
	Plan string `json:"plan,omitempty"`
	// The SHA-256 of the plan the run ran.
	// +kubebuilder:validation:MaxLength=71
	// +optional
	PlanDigest string `json:"planDigest,omitempty"`
	// The source cluster, as the plan names it.
	// +kubebuilder:validation:MaxLength=63
	// +required
	Source string `json:"source,omitempty"`
	// The target cluster, as the plan names it.
	// +kubebuilder:validation:MaxLength=63
	// +required
	Target string `json:"target,omitempty"`
	// The person who ran it, as the workstation names them.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	RunBy string `json:"runBy,omitempty"`
	// How the run ended or stands: Running, Succeeded, Failed, Interrupted, Stopped (it ended at an earlier phase,
	// --until), RolledBack, Discarded, Abandoned, or Retired once its retire succeeded.
	// +kubebuilder:validation:MaxLength=32
	// +required
	Outcome string `json:"outcome,omitempty"`
	// When the run started.
	// +optional
	Started *metav1.Time `json:"started,omitempty"`
	// When the run ended.
	// +optional
	Ended *metav1.Time `json:"ended,omitempty"`
	// The points the run took, by data set.
	// +kubebuilder:validation:MaxProperties=256
	// +optional
	Points map[string]string `json:"points,omitempty"`
	// The phases as they ran, in order.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	Phases []SwitchoverPhaseRecord `json:"phases,omitempty"`
	// The phase the run is in, or the last one it took.
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Phase string `json:"phase,omitempty"`
	// The step that runs, or the last one the run reached, as <phase>.<step>.
	// +kubebuilder:validation:MaxLength=97
	// +optional
	Step string `json:"step,omitempty"`
	// When the run wrote this copy of its record. While a command of the run goes on, it writes the record on every
	// change of a state and at least every 30 seconds, so a Running record whose time lies far back belongs to a
	// command that no longer runs.
	// +optional
	Updated *metav1.Time `json:"updated,omitempty"`
	// The cluster of the run this copy lies in: source or target. Both copies carry the same run.
	// +kubebuilder:validation:Enum=source;target
	// +optional
	RecordedIn string `json:"recordedIn,omitempty"`
}

// ---
// SwitchoverPhaseRecord is a part of the Switchover schema.
type SwitchoverPhaseRecord struct {
	// The phase, such as provision or verify.
	// +kubebuilder:validation:MaxLength=32
	// +required
	Name string `json:"name,omitempty"`
	// How the phase ended or stands, such as Running, Succeeded, Failed or Interrupted.
	// +kubebuilder:validation:MaxLength=32
	// +required
	State string `json:"state,omitempty"`
	// The phase's steps as they ran.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Steps []SwitchoverStepRecord `json:"steps,omitempty"`
}

// ---
// SwitchoverStepRecord is a part of the Switchover schema.
type SwitchoverStepRecord struct {
	// The step's name in its phase.
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// The step's type: action, procedure, data, backup, confirm or reset.
	// +kubebuilder:validation:MaxLength=32
	// +required
	Type string `json:"type,omitempty"`
	// The action or the procedure's action the step ran.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Action string `json:"action,omitempty"`
	// How the step ended or stands, such as Succeeded, Failed, Skipped, Undone or Interrupted.
	// +kubebuilder:validation:MaxLength=32
	// +required
	State string `json:"state,omitempty"`
	// Why the step failed.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Error string `json:"error,omitempty"`
	// How often the step ran.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Attempts int `json:"attempts,omitempty"`
	// Its plain outputs.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Outputs map[string]StringUpTo8192 `json:"outputs,omitempty"`
	// Who confirmed the step, and when.
	// +kubebuilder:validation:MaxItems=4
	// +optional
	Confirmations []SwitchoverConfirmation `json:"confirmations,omitempty"`
	// When the step's latest attempt started.
	// +optional
	Started *metav1.Time `json:"started,omitempty"`
	// When the step's latest attempt ended; unset while it runs.
	// +optional
	Ended *metav1.Time `json:"ended,omitempty"`
	// How long the step may run before the run stops it: an action step's timeout.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// ---
// SwitchoverConfirmation is a part of the Switchover schema.
type SwitchoverConfirmation struct {
	// before, after or step.
	// +kubebuilder:validation:MaxLength=16
	// +required
	Point string `json:"point,omitempty"`
	// The person who confirmed, as the workstation names them, with (--confirm) when the phrase was given ahead.
	// +kubebuilder:validation:MaxLength=256
	// +required
	By string `json:"by,omitempty"`
	// When they confirmed.
	// +required
	At metav1.Time `json:"at"`
}

func init() {
	knownTypes = append(knownTypes, &Switchover{}, &SwitchoverList{})
}

// SwitchoverPlanGoneWhen is the action that proves a removesTarget step's target gone: a SwitchoverAction with its
// parameters and bindings. It may bind the target's API binding to read what that records, such as the cluster's
// address, which names it by its ID, but never takes an answer of that API for proof.
type SwitchoverPlanGoneWhen struct {
	// The SwitchoverAction whose run command exits 0 only on a positive answer that the target does not exist.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ActionRef string `json:"actionRef,omitempty"`
	// The action's parameters.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	With map[string]apiextensionsv1.JSON `json:"with,omitempty"`
	// The action's bindings: its binding names to the plan's.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Bind map[string]string `json:"bind,omitempty"`
	// The engine network the check joins: none (default), default or a named network.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Network string `json:"network,omitempty"`
}
