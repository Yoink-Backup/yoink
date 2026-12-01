// Package api is the backup platform's own Kubernetes API, in the group backup.yoink-backup.org. Its kinds
// state intent and report status only, and no object stands for a backup run: a backup's manifest in its bucket is its
// record and the Job is its run, so the cluster's database does not grow with the backup history and nothing is copied
// back from the buckets.
//
//   - BackupPolicy, cluster-scoped and named default, rendered by the platform's chart: each tier's interval and how
//     often its data sets' restores are tested.
//   - DataSet, namespaced and named after its store: one data set's own interval and restore-test checks, which the
//     consumer's chart renders when it needs them, and the data set's last backup and restore test with their results,
//     which the controller writes. A data set found by its tier label alone gets one from the controller, with no spec,
//     so every data set has its status and its Events.
//   - Restore, namespaced: one person's request to restore a data set (a drill, a copy beside the live data, or a copy
//     the app is switched to), created with the person's own token, so the cluster's access rules decide and its audit
//     log names them; its status shows the restore's steps and where its record lies.
//
// The controller reads the BackupPolicy, the DataSets and the Restores, writes their status and conditions and reports
// what happens as Kubernetes Events on them; the records in the buckets and the metrics stay the source of truth and the
// basis of the alerts.
package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The platform's domain, its API's group below it and the API's version. The domain is the prefix of the platform's
// label and annotation keys (Key) and holds its other groups too (archive.<Domain>).
const (
	Domain     = "yoink-backup.org"
	Group      = "backup." + Domain
	Version    = "v1alpha2"
	PolicyName = "default"
)

// The kinds' resources, in Group.
var (
	BackupPolicies = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "backuppolicies"}
	DataSets       = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "datasets"}
	Restores       = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "restores"}
	Imports        = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "clusterbackupimports"}
	Switchovers    = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "switchovers"}
)

// Key is the platform's label or annotation name under its domain: <Domain>/<name>.
func Key(name string) string { return Domain + "/" + name }

// The names (Key) of the platform's labels that say which data set an object belongs to and that data set's kind.
// PointsExternal is the DataSet spec.points of a data set whose recovery points someone else makes, such as a store's
// provider: the platform observes them and never captures, copies or retains them. Unset or "Sealed", the points are
// the platform's own.
const PointsExternal = "External"

const (
	NameDataSet = "data-set"
	NameKind    = "kind"
)

// Label is the value of the platform's label or annotation name in m.
func Label(m map[string]string, name string) string { return m[Key(name)] }

// BackupPolicySpec holds the defaults of every tier the platform backs up: T0, T1 and T2.
type BackupPolicySpec struct {
	Tiers map[string]Tier `json:"tiers"`
}

// Tier is one tier's defaults.
type Tier struct {
	Interval    string      `json:"interval"` // between two backups: whole hours that divide a day, e.g. 4h
	RestoreTest RestoreTest `json:"restoreTest,omitempty"`
}

// RestoreTest says how often a data set's restore is tested (24h or 168h) and, on a DataSet, which tables a restored
// copy must hold rows in besides the backup's own table count.
type RestoreTest struct {
	Interval      string   `json:"interval,omitempty"`
	RequireTables []string `json:"requireTables,omitempty"` // schema.table, lower case
}

// DataSetSpec is one data set's overrides of its tier's defaults; an empty spec keeps them. A DataSet of Group that names
// a Kind declares a data set of its own: it is then also the data set's store.
type DataSetSpec struct {
	Interval    string      `json:"interval,omitempty"`
	RestoreTest RestoreTest `json:"restoreTest,omitempty"`
	Kind        string      `json:"kind,omitempty"`
}

// Phases of a data set's job.
const (
	Running   = "Running"
	Succeeded = "Succeeded"
	Failed    = "Failed"
)

// Run is what the controller saw of a data set's newest backup or restore-test Job: never data, keys or tool output.
type Run struct {
	Job      string       `json:"job"`
	Phase    string       `json:"phase"`
	Started  *metav1.Time `json:"started,omitempty"`
	Finished *metav1.Time `json:"finished,omitempty"`
	Run      string       `json:"run,omitempty"`    // the backup's or the restore test's run, as in the bucket
	Size     int64        `json:"size,omitempty"`   // the backup's payload in bytes
	Backup   string       `json:"backup,omitempty"` // the backup a restore test restored
	Failed   string       `json:"failed,omitempty"` // the step of a backup, or the checks of a restore test, that failed
}

// DataSetStatus is what the controller made of a data set and saw of its jobs.
type DataSetStatus struct {
	ObservedGeneration  int64              `json:"observedGeneration,omitempty"`
	Kind                string             `json:"kind,omitempty"`
	Tier                string             `json:"tier,omitempty"`
	Interval            string             `json:"interval,omitempty"`
	Schedule            string             `json:"schedule,omitempty"`
	RestoreTestSchedule string             `json:"restoreTestSchedule,omitempty"`
	LastBackup          *Run               `json:"lastBackup,omitempty"`
	LastRestoreTest     *Run               `json:"lastRestoreTest,omitempty"`
	Locations           []Location         `json:"locations,omitempty"`
	Conditions          []metav1.Condition `json:"conditions,omitempty"`
}

// Condition types of a DataSet.
const (
	// Ready: the platform backs the data set up as declared (False: no store the platform backs up, or an override that
	// does not hold).
	Ready = "Ready"
)

// The kinds of a run a person starts: a backup or a restore test.
const (
	KindBackup = "backup"
	KindTest   = "test"
)

// The phases of a Restore, which the controller sets: Pending until its restore job runs, Restoring, Verified when the
// copy passed its checks (the end of a drill or a restore beside, the point a switch starts from), Switching while the
// person's program switches the app, Recording while the switch's record is written, then Succeeded, Failed or Aborted.
const (
	RestorePending   = "Pending"
	RestoreRestoring = "Restoring"
	RestoreVerified  = "Verified"
	RestoreSwitching = "Switching"
	RestoreRecording = "Recording"
	RestoreAborted   = "Aborted"
)

// SwitchSteps are the steps the person's program writes into a Restore's status while it switches the app, in order;
// StepAbort ends an unfinished Restore. The controller's own steps are the kinds of its jobs (restore, record).
var SwitchSteps = []string{"pause", "stop", "switch", "start", "healthy", "resume"}

// StepAbort is the step with which the person's program ends an unfinished Restore.
const StepAbort = "abort"

// RestoreID is a Restore's ID, from its creation in UTC (20261124t170000z): the suffix of its target database.
func RestoreID(created time.Time) string {
	return strings.ToLower(created.UTC().Format("20060102T150405Z"))
}

// TargetName is the database beside database that a restore of ID id restores into: <database>_r<id>, at most 63
// characters, PostgreSQL's limit.
func TargetName(database, id string) string {
	suffix := "_r" + id
	if len(database)+len(suffix) > 63 {
		database = database[:63-len(suffix)]
	}
	return database + suffix
}

// Findings is what the age reader found in the cluster's repositories, which it serves to the controller at
// FindingsPath once it has polled: per data set (namespace/name) and location (the region), the newest complete backup
// and the objects whose lock is not their repository's, and what the poll could not read, so that an unread lock never
// passes for a correct one. It names no object key and holds no data.
type Findings struct {
	Polled   time.Time                     `json:"polled"`
	DataSets map[string]map[string]Finding `json:"dataSets"`
	// Unlisted are the locations with a repository the last poll could not list: what they show is an earlier poll's,
	// and whatever came since is unread.
	Unlisted []string `json:"unlisted,omitempty"`
	// External is what the reader observed of each External data set (namespace/name) it lists the points of itself,
	// such as the newest object under a bucket's prefix.
	External map[string]ExternalFinding `json:"external,omitempty"`
}

// ExternalFinding is what the age reader observed of one External data set's points, which someone else makes: where
// they lie, when the newest was made and when the reader last listed them with success. Error says why the newest
// listing failed, "" when it succeeded; what the finding shows is then the last successful listing's.
type ExternalFinding struct {
	Location string    `json:"location"`
	Newest   time.Time `json:"newest,omitzero"`
	Listed   time.Time `json:"listed,omitzero"`
	Error    string    `json:"error,omitempty"`
}

// VisiblePoint describes the newest published run visible in the location listing.
type VisiblePoint struct {
	Run   string `json:"run"`
	State string `json:"state"` // Visible, MissingParts, or Unverified
}

// Finding is one DataSet's findings in one location.
type Finding struct {
	LatestPoint *VisiblePoint    `json:"latestPoint,omitempty"`
	Newest      time.Time        `json:"newest,omitzero"`  // when its newest complete backup was stored
	Run         string           `json:"run,omitempty"`    // that backup's run
	Wrong       map[string]int64 `json:"wrong,omitempty"`  // kind (shorter, longer, mode, legal_hold) => objects
	Unread      int64            `json:"unread,omitempty"` // objects whose lock the poll could not read
	// Sizes are what each repository of the location holds of the data set, by the repository's name.
	Sizes []RepositorySize `json:"sizes,omitempty"`
}

// RepositorySize is what one repository (a BackupStore) holds of one data set, as the age reader's listing of it
// counts: the bytes of every object as stored (compressed and encrypted), what the newest complete point there
// captured (0 for a repository that holds no points), and the stored bytes the reader expects once as much expires as
// is written. Measured is when the repository was listed; an older time than the poll's means it could not be listed
// since.
type RepositorySize struct {
	Repository     string    `json:"repository"`
	StoredBytes    int64     `json:"storedBytes"`
	LogicalBytes   int64     `json:"logicalBytes,omitempty"`
	ProjectedBytes int64     `json:"projectedBytes"`
	Measured       time.Time `json:"measured"`
}

// FindingsPath is where the age reader serves its Findings.
const FindingsPath = "/v1/findings"

// Location is a DataSet's newest backup and its objects' locks in one location, as the age reader found them.
type Location struct {
	LatestPoint *VisiblePoint    `json:"latestPoint,omitempty"`
	Name        string           `json:"name"`
	Newest      *metav1.Time     `json:"newest,omitempty"`
	Run         string           `json:"run,omitempty"`
	LockWrong   map[string]int64 `json:"lockWrong,omitempty"`
}

// LockCorrect is a DataSet's condition: every object of the data set in every location carries its repository's lock.
const LockCorrect = "LockCorrect"

// The modes of a Restore.
const (
	// ModeDrill restores into a throwaway server without a network address, checks the copy and deletes it.
	ModeDrill = "drill"
	// ModeBeside restores into a new store of the data set's kind beside the live one, as its procedure declares it
	// (spec.beside), and checks it; the app is not touched, and the new store stays until a person removes it.
	ModeBeside = "beside"
	// ModeSwitch restores as beside does and then switches the app to the restored database: the point of no return.
	ModeSwitch = "switch"
	// ModeInto restores a final point of the data set, which the coordinator takes first, into another existing, empty
	// store of the namespace (spec.target), the move of an app's data into a new store of its own; the app is not
	// touched, and switching it to the new store stays a person's change. Only a person requests it, with a reason.
	ModeInto = "into"
	// ModeSwitchBack switches an app that serves a copy (From) back to its declared database with a switch's steps,
	// losing what the app wrote since the switch; it restores nothing, and its record names the copy it left.
	ModeSwitchBack = "switch-back"
)

// RecordJob is the annotation (Key under the Restore's own group) that names, on a switch's Restore, the Job that writes
// its record, set by the program that starts it: the controller and the program's guards read it instead of counting
// the CronJob's Jobs, which it may prune.
const RecordJob = "record-job"

// FrozenAPIVersion reports whether apiVersion is one of a frozen catalog object's: an object a point keeps, pinned by its
// digest, which names the API group it had when the point was made. Earlier releases served the same kinds under
// another group, so a frozen object is identified by its kind and version alone, and every point stays restorable.
func FrozenAPIVersion(apiVersion string) bool {
	group, version, ok := strings.Cut(apiVersion, "/")
	return ok && group != "" && version == Version
}

// RecordSchema is the schema a record names (worker.Record). Records in the buckets that an earlier release wrote name
// the same schema under its earlier name, and every reader reads a record whatever name it carries.
const RecordSchema = "yoink.restore/v1"

// StoppedWorkloads is the annotation (Key under the Restore's own group) where the person's program keeps, on a switch's
// Restore, the workloads it stopped and their replicas, so that a resume or an abort starts them again.
const StoppedWorkloads = "stopped-workloads"

// RestoreSpec is one restore request; nobody changes it once it is made.
type RestoreSpec struct {
	DataSetRef *struct {
		Name string `json:"name"`
	} `json:"dataSetRef,omitempty"`
	RecoveryPointRef *struct {
		ID string `json:"id"`
	} `json:"recoveryPointRef,omitempty"`
	DataSet string       `json:"dataSet"` // a data set of the Restore's namespace
	Kind    string       `json:"kind"`    // the data set's kind (postgres, …): whose store's update right lets a person restore it
	Mode    string       `json:"mode"`
	At      *metav1.Time `json:"at,omitempty"`   // the newest backup that began at or before it is restored; none: the newest
	From    string       `json:"from,omitempty"` // a switch-back's: the copy the store serves, which it leaves
	// Import is an into's from another cluster's backups (ImportSpec): the import, its data set and the point.
	Import *RestoreImport `json:"import,omitempty"`
}

// ProcedureBound identifies a restore addressed to a DataSet and a recovery point through the procedure API.
func (s RestoreSpec) ProcedureBound() bool { return s.DataSetRef != nil || s.RecoveryPointRef != nil }

// Step is one step of a restore with its state (Running, Succeeded or Failed) and a message of names and counts, never
// data, keys or a tool's output. Reason is a failed step's class in the failure catalog (internal/failure). Attempts are
// the Pods that ran it, where the platform ran it in Pods of its own.
type Step struct {
	Name     string       `json:"name"`
	State    string       `json:"state"`
	Started  *metav1.Time `json:"started,omitempty"`
	Finished *metav1.Time `json:"finished,omitempty"`
	Message  string       `json:"message,omitempty"`
	Reason   string       `json:"reason,omitempty"`
	Attempts []Attempt    `json:"attempts,omitempty"`
	// Runtime is set when the step ran another image than the point's catalog froze: the runtime of the same name
	// declared the frozen one replaced (RuntimeReplacement).
	Runtime *StepRuntime `json:"runtime,omitempty"`
	// Procedure is set when the step ran another procedure generation's action than the point's catalog froze: the
	// procedure of the same name declared the frozen one replaced (ProcedureReplacement).
	Procedure *StepProcedure `json:"procedure,omitempty"`
}

// StepProcedure is the procedure generation a step ran in place of the point's frozen one, and why.
type StepProcedure struct {
	Generation int64            `json:"generation"`
	Replaces   *FrozenProcedure `json:"replaces"`
	Reason     string           `json:"reason"`
}

// FrozenProcedure names the procedure a point's catalog froze: its object's UID and generation and the digest of its
// spec (procedure.SpecDigest).
type FrozenProcedure struct {
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
	Digest     string `json:"digest"`
}

// ProcedureReplacement is a frozen procedure a BackupProcedure or ClusterBackupProcedure declares replaced
// (spec.replaces), by its UID and generation, by its UID alone for every generation before the declaring one, by the
// digest of its spec, or every earlier generation of its name (AllEarlier): a point frozen with it restores with the declaring procedure's actions instead. Reason says why.
type ProcedureReplacement struct {
	// AllEarlier replaces every older frozen generation of a procedure of the declaring one's kind, namespace and name:
	// of the same object, or of one gone before it was created.
	AllEarlier bool   `json:"allEarlier,omitempty"`
	UID        string `json:"uid,omitempty"`
	Generation int64  `json:"generation,omitempty"`
	Digest     string `json:"digest,omitempty"`
	Reason     string `json:"reason"`
}

// StepRuntime is the image a step ran in place of the frozen one, and why.
type StepRuntime struct {
	Digest   string `json:"digest"`
	Replaces string `json:"replaces"`
	Reason   string `json:"reason"`
	// Spec and ReplacesSpec are the digests of the declaration that ran and of the frozen one it replaced (the SHA-256
	// of each spec as JSON with sorted keys), which differ also when a runtime replaced its own earlier declaration of
	// the same image.
	Spec         string `json:"spec,omitempty"`
	ReplacesSpec string `json:"replacesSpec,omitempty"`
}

// RuntimeReplacement is an image digest a BackupRuntime or ClusterBackupRuntime declares replaced (spec.replaces): a
// point frozen with it runs the declaring runtime's image instead, for every step, as when a later image fixes a defect
// of the earlier one. Reason says which.
type RuntimeReplacement struct {
	Digest string `json:"digest"`
	Reason string `json:"reason"`
}

// MaxAttempts is how many attempts a step keeps: the newest.
const MaxAttempts = 16

// Attempt is one Pod that ran a step, as Kubernetes reported it: where and when it ran and how it ended. Container is
// the container that ended it (a failed init container, else the step's own); ExitCode, Signal and Reason are that
// container's termination (Reason OOMKilled: out of memory), or the reason it waits (ImagePullBackOff), or the Pod's
// own (Evicted, DeadlineExceeded). Message is Kubernetes' message for a waiting container or a failed Pod, never the
// step's report.
type Attempt struct {
	Pod        string       `json:"pod"`
	Node       string       `json:"node,omitempty"`
	StartedAt  *metav1.Time `json:"startedAt,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	Container  string       `json:"container,omitempty"`
	ExitCode   *int32       `json:"exitCode,omitempty"`
	Signal     int32        `json:"signal,omitempty"`
	Reason     string       `json:"reason,omitempty"`
	Message    string       `json:"message,omitempty"`
}

// RestoreStatus is what became of a restore request.
type RestoreStatus struct {
	ObservedGeneration int64     `json:"observedGeneration,omitempty"`
	Phase              string    `json:"phase,omitempty"`
	Run                string    `json:"run,omitempty"`    // the restore's run, as in its record
	Backup             string    `json:"backup,omitempty"` // the run of the backup it restores
	Target             *StoreRef `json:"target,omitempty"` // a beside's new store, which it restored into
	// FinalBackup and FinalPoint are an into's: the Backup the coordinator took of the data set before it restores, and
	// the point it sealed, which the into restores; only the coordinator writes them.
	FinalBackup string             `json:"finalBackup,omitempty"`
	FinalPoint  string             `json:"finalPoint,omitempty"`
	Steps       []Step             `json:"steps,omitempty"`
	Record      string             `json:"record,omitempty"` // the record's key in the records' repository
	Conditions  []metav1.Condition `json:"conditions,omitempty"`
}

// StepReport is the termination message of a step's or a platform Job's container: its result, or why it failed and
// the class of that failure (a class of the failure catalog; empty when the program did not class it).
type StepReport struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Class  string          `json:"class,omitempty"`
}

// ReasonOf turns a step's name (restore, required-tables) into a Kubernetes reason's part (Restore, RequiredTables).
func ReasonOf(name string) string {
	var b strings.Builder
	for _, part := range strings.Split(name, "-") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String()
}

// Decode reads the field at path of an object (spec or status) into out; a missing field leaves out as it is.
func Decode(obj map[string]any, out any, path string) error {
	v, ok := obj[path]
	if !ok || v == nil {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("%s is no object", path)
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(m, out)
}

// Encode turns a spec or status, given by pointer, into the object's field.
func Encode(in any) (map[string]any, error) {
	return runtime.DefaultUnstructuredConverter.ToUnstructured(in)
}
