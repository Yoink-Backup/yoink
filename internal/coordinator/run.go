package coordinator

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/dispatch"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
)

// Resources the coordinator reads and writes on the platform API.
var (
	Backups = api.Backups
	Grants  = schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "clusterbackupgrants"}
	Formats = schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "clusterbindingformats"}
)

// Run phases of a Backup.
const (
	PhaseRunning   = api.RunRunning
	PhaseCaptured  = api.RunCaptured
	PhaseSucceeded = api.RunSucceeded
	PhaseFailed    = api.RunFailed
	PhaseStopped   = api.RunStopped
	// PhaseSubjectNotReady: the first slot passed while the Backup waited for its subject (subject_ready.go).
	PhaseSubjectNotReady = api.RunSubjectNotReady
)

// StepServiceAccount is the identity of every step Pod in an application namespace. It holds no permission there; the
// journal namespace lets it claim only tickets annotated with its name.
const StepServiceAccount = "yoink-step"

// PrepareAccount is the identity of a Restore's prepare steps, which make its target's key material from a live
// credential before the target starts and never mount the run volume. It claims its tickets as the step account does;
// what else it reaches, its namespace's own network policy says.
const PrepareAccount = "yoink-prepare"

// Registrations is what the coordinator needs from enrollment: the frozen catalog, the live source check the
// dispatcher repeats, and the binding source.
type Registrations interface {
	FreezeCapture(ctx context.Context, namespace, name string) (enrollment.CaptureCatalog, error)
	CaptureSubject(ctx context.Context, namespace, name string, pins map[string]enrollment.InputPin) (enrollment.RestoreSource, error)
	RestoreSubject(ctx context.Context, namespace, name string) (enrollment.RestoreSource, error)
	BindingSource(ctx context.Context, namespace, apiVersion, kind, name string, uid types.UID) (*unstructured.Unstructured, error)
	// StoreResource is the namespaced resource of a store kind the cluster serves, which a beside creates its new store
	// of.
	StoreResource(apiVersion, kind string) (schema.GroupVersionResource, error)
}

// Runner advances capture runs. Each call to Reconcile makes the next safe move of one Backup and records it before
// acting on it, so a restarted coordinator continues every run where its records end.
type Runner struct {
	// WorkloadPriorityClassName selects the host PriorityClass for newly created workloads.
	WorkloadPriorityClassName string
	Cluster                   string
	Kube                      kubernetes.Interface
	Platform                  dynamic.Interface
	Registrations             Registrations
	// Catalogs reads a point's frozen catalog for its restores.
	Catalogs Catalogs
	// Chains reads where the points of a chained procedure (spec.chain) start and end.
	Chains Chains
	// Journal is the platform's protected namespace for catalogs, approvals and step tickets.
	Journal string
	// HoldNamespace is the namespace of the restore hold's ConfigMap RestoreHold, the platform's own; "" reads none.
	HoldNamespace string
	// DrillTarget says that the cluster is a drill target (the chart's switchover.drillTarget): only then does an
	// into from an import replace what its store holds (spec.import.replace), and only in a namespace the restore
	// hold keeps.
	DrillTarget   bool
	PlatformImage string
	// Broker is the broker's address for seal Jobs.
	Broker       string
	StorageClass string
	RunVolume    resource.Quantity
	StepDeadline time.Duration
	// PlacementDeadline is how long a run's stream server and the step Pods beside it may stay unschedulable before
	// the server moves or the run fails (server_placement.go); DefaultPlacementDeadline when zero.
	PlacementDeadline time.Duration
	StepResources     core.ResourceRequirements
	// TransferResources bound the seal, stream and fetch workers' containers; the package's TransferResources when
	// they bound nothing
	TransferResources core.ResourceRequirements
	// Isolation is what every target's isolation check tries to reach.
	Isolation TargetIsolation
	// APIAudiences are the API server's token audiences, which no grant's token may have: a step signs in to a store,
	// never to the cluster.
	APIAudiences []string
	Now          func() time.Time
	Log          *slog.Logger
	// Events reports each step's start and end and each run's start and outcome on the run and its DataSet; nil
	// reports none.
	Events record.EventRecorder
	// CaptureRefused says why the platform refuses a new capture of a data set now, "" when it does not
	// (Storage.CaptureRefused): a Backup of such a data set, a person's request included, fails before it starts.
	CaptureRefused func(namespace, name string) string
	// External runs the actions of the Restores of external points, in the platform's namespace for them; nil
	// restores none.
	External *Lister

	// logsMu guards keptLogs, the StepLogs keepLogs handled per running run (its UID).
	logsMu   sync.Mutex
	keptLogs map[string]map[string]bool
	// recorded says that RecordFinished wrote the record of every Restore that ended before this Runner started;
	// only the pass, one at a time, reads and writes it.
	recorded bool
}

type runSpec struct {
	DataSetRef struct {
		Name string `json:"name"`
	} `json:"dataSetRef"`
	Stop     *api.RunStop     `json:"stop"`
	Trigger  string           `json:"trigger"`
	Schedule *api.RunSchedule `json:"schedule"`
}

// RunStatus is the status of a Backup. Reason is a failed run's class in the failure catalog (internal/failure).
type RunStatus struct {
	Phase   string       `json:"phase,omitempty"`
	Message string       `json:"message,omitempty"`
	Reason  string       `json:"reason,omitempty"`
	Catalog string       `json:"catalog,omitempty"`
	Steps   []StepStatus `json:"steps,omitempty"`
	Point   *PointStatus `json:"point,omitempty"`
	// RuntimeImages are the images of the runtimes the run's frozen catalog names: what its point needs to replay,
	// which the recovery bundle must hold (bundle.go).
	RuntimeImages []RuntimeImage `json:"runtimeImages,omitempty"`
	// Runtimes are the runtimes the run's catalog froze, each with its image, which a later runtime of the same kind,
	// namespace and name may replace (replacements.go).
	Runtimes []FrozenRuntime `json:"runtimes,omitempty"`
	// Procedure is the generation of the procedure the run's catalog froze, which a later procedure may replace
	// (replacements.go).
	Procedure *FrozenProcedure `json:"procedure,omitempty"`
	// ProcedureDigest and StepImage are what the run's steps run with: the content digest (contentdigest) of its frozen
	// catalog's procedure and runtimes with the platform image, and that image, a change test's step image or the
	// coordinator's own; recorded before the first step starts.
	ProcedureDigest string       `json:"procedureDigest,omitempty"`
	StepImage       string       `json:"stepImage,omitempty"`
	StartedAt       *metav1.Time `json:"startedAt,omitempty"`
	FinishedAt      *metav1.Time `json:"finishedAt,omitempty"`
	// NotReadyAtFailure says, of a failed run, which of its DataSet's subject and readiness refs was not Ready when it
	// failed and why (subject_ready.go); empty when all were, or when that could not be read. A change test retries
	// a capture that failed while one was not.
	NotReadyAtFailure string `json:"notReadyAtFailure,omitempty"`
	// AvoidedNodes are the nodes the run's stream server moved off because a step found no room beside it there
	// (server_placement.go).
	AvoidedNodes []string `json:"avoidedNodes,omitempty"`
}

// RuntimeImage is one runtime image by its pinned manifest digest and platform.
type RuntimeImage struct {
	Digest   string `json:"digest"`
	Platform string `json:"platform"`
}

// FrozenRuntime is a runtime a run froze: its kind, namespace (a BackupRuntime's), name and image digest.
type FrozenRuntime struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Digest    string `json:"digest"`
}

// FrozenProcedure is the procedure a run froze: its kind, namespace, name, UID, generation and the SHA-256 of its spec.
type FrozenProcedure struct {
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
	Digest     string `json:"digest"`
}

// frozenProcedure is the procedure of a frozen catalog, nil when it names none.
func frozenProcedure(raw []byte) *FrozenProcedure {
	var c enrollment.CaptureCatalog
	if json.Unmarshal(raw, &c) != nil || c.Procedure == nil {
		return nil
	}
	digest, err := procedure.SpecDigest(c.Procedure)
	if err != nil {
		return nil
	}
	p := c.Procedure
	return &FrozenProcedure{Kind: p.GetKind(), Namespace: p.GetNamespace(), Name: p.GetName(), UID: string(p.GetUID()), Generation: p.GetGeneration(), Digest: digest}
}

// frozenRuntimes are a frozen catalog's runtimes with their images, sorted.
func frozenRuntimes(raw []byte) []FrozenRuntime {
	var c enrollment.CaptureCatalog
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	var out []FrozenRuntime
	for _, rt := range c.Runtimes {
		if rt == nil {
			continue
		}
		digest, _, _ := unstructured.NestedString(rt.Object, "spec", "image", "digest")
		if digest == "" {
			continue
		}
		f := FrozenRuntime{Kind: rt.GetKind(), Namespace: rt.GetNamespace(), Name: rt.GetName(), Digest: digest}
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, b FrozenRuntime) int {
		return strings.Compare(a.Kind+"/"+a.Namespace+"/"+a.Name+"@"+a.Digest, b.Kind+"/"+b.Namespace+"/"+b.Name+"@"+b.Digest)
	})
	return out
}

// runtimeImages are the images of a frozen catalog's runtimes, once each, sorted.
func runtimeImages(raw []byte) []RuntimeImage {
	var c struct {
		Runtimes []struct {
			Spec struct {
				Image RuntimeImage `json:"image"`
			} `json:"spec"`
		} `json:"runtimes"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	var out []RuntimeImage
	for _, rt := range c.Runtimes {
		if image := rt.Spec.Image; image.Digest != "" && !slices.Contains(out, image) {
			out = append(out, image)
		}
	}
	slices.SortFunc(out, func(a, b RuntimeImage) int { return strings.Compare(a.Digest+a.Platform, b.Digest+b.Platform) })
	return out
}

// PointStatus names the sealed point: its ID (the manifest's SHA-256, what a Restore's recoveryPointRef names), the
// repository run that holds it and its plaintext size.
type PointStatus struct {
	ID    string `json:"id"`
	Run   string `json:"run"`
	Bytes int64  `json:"bytes"`
}

// StepStatus records one frozen step of a run and what it produced: when it was released and when it ended, a failed
// step's class in the failure catalog (Reason), and the attempts, the Pods of its Job that ran it.
type StepStatus struct {
	Phase      string            `json:"phase"`
	Index      int               `json:"index"`
	Attempt    int               `json:"attempt"`
	Job        string            `json:"job"`
	Digest     string            `json:"digest,omitempty"`
	State      string            `json:"state"`
	Stdout     *procedure.Input  `json:"stdout,omitempty"`
	Outputs    map[string]string `json:"outputs,omitempty"`
	Message    string            `json:"message,omitempty"`
	Reason     string            `json:"reason,omitempty"`
	StartedAt  *metav1.Time      `json:"startedAt,omitempty"`
	FinishedAt *metav1.Time      `json:"finishedAt,omitempty"`
	Attempts   []api.Attempt     `json:"attempts,omitempty"`
	// Secrets are a finished prepare step's secret outputs, encrypted to its run's recipient; never recorded.
	Secrets map[string]string `json:"-"`
}

// end gives the step its final state and message and the time it ended.
func (s *StepStatus) end(state, message string, now time.Time) {
	t := metav1.NewTime(now)
	s.State, s.Message, s.FinishedAt = state, message, &t
}

// failed ends the step as failed with the class of its failure.
func (s *StepStatus) failed(class failure.Class, message string, now time.Time) {
	s.end(StepFailed, message, now)
	s.Reason = string(class)
}

// Step states.
const (
	StepPrepared  = "Prepared"
	StepReleased  = "Released"
	StepSucceeded = "Succeeded"
	StepFailed    = "Failed"
	StepStopped   = api.RunStopped
)

func terminal(phase string) bool {
	return phase == PhaseSucceeded || phase == PhaseFailed || phase == PhaseStopped || phase == PhaseSubjectNotReady
}

func runName(uid types.UID, index, attempt int) string {
	return fmt.Sprintf("yk-%.12s-c%d-a%d", uid, index, attempt)
}

// Reconcile makes the next move of one capture run.
func (r *Runner) Reconcile(ctx context.Context, backup *unstructured.Unstructured) error {
	var spec runSpec
	var status RunStatus
	if err := api.Decode(backup.Object, &spec, "spec"); err != nil {
		return err
	}
	if err := api.Decode(backup.Object, &status, "status"); err != nil {
		return err
	}
	if terminal(status.Phase) || backup.GetDeletionTimestamp() != nil {
		return nil
	}
	if err := r.adopt(ctx, backup, spec.DataSetRef.Name); err != nil {
		return err
	}
	// a stop ends a run in any phase, unless its seal Job has finished and so may have committed the point: then the run
	// records it
	if spec.Stop != nil {
		committed, err := r.sealFinished(ctx, backup, status)
		if err != nil {
			return err
		}
		if !committed {
			return r.stop(ctx, backup, status, *spec.Stop)
		}
	}
	ns := backup.GetNamespace()
	if status.Phase == "" {
		// one Backup of a DataSet runs at a time: a delta procedure's points must follow each other, and two captures of
		// one store at once only cost twice
		holder, err := r.runningBackup(ctx, backup, spec.DataSetRef.Name)
		if err != nil {
			return err
		}
		if holder == "" {
			if holder, err = r.runningRecover(ctx, backup, spec.DataSetRef.Name); err != nil {
				return err
			}
			if holder != "" {
				message := fmt.Sprintf("waits for Restore %s, which recovers data set %s: no Backup reads the store while a recover overwrites it", holder, spec.DataSetRef.Name)
				if status.Message == message {
					return nil
				}
				status.Message = message
				return r.writeStatus(ctx, backup, status)
			}
		}
		if holder != "" {
			message := fmt.Sprintf("waits for Backup %s of data set %s, which has not finished: one Backup of a data set runs at a time", holder, spec.DataSetRef.Name)
			if status.Message == message {
				return nil
			}
			status.Message = message
			return r.writeStatus(ctx, backup, status)
		}
		if r.CaptureRefused != nil {
			if why := r.CaptureRefused(ns, spec.DataSetRef.Name); why != "" {
				return r.fail(ctx, backup, status, failure.Classed(failure.StorageQuotaExceeded, errors.New(why)))
			}
		}
		if waits, err := r.awaitSubject(ctx, backup, spec, &status); waits || err != nil {
			return err
		}
		now := metav1.NewTime(r.Now())
		status.Phase, status.StartedAt, status.Message, status.Reason = PhaseRunning, &now, "", ""
	}
	catalog, err := r.catalog(ctx, backup, spec.DataSetRef.Name, &status)
	if err != nil {
		if transient(err) {
			return fmt.Errorf("freeze the registered declarations: %w", err)
		}
		return r.fail(ctx, backup, status, fmt.Errorf("freeze the registered declarations: %w", err))
	}
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(catalog, &c); err != nil {
		return err
	}
	var proc procedureSpec
	if err := api.Decode(c.Procedure.Object, &proc, "spec"); err != nil {
		return err
	}
	if status.StepImage == "" {
		// what the steps run with, recorded once before the first of them starts
		status.StepImage = r.platformImageOf(backup)
		if status.ProcedureDigest, err = catalogContentDigest(c, status.StepImage); err != nil {
			r.Log.Warn("no content digest of the run's procedure", "namespace", ns, "backup", backup.GetName(), "error", err)
		}
		if err := r.writeStatus(ctx, backup, status); err != nil {
			return err
		}
	}
	// whatever keeps a run, it never runs without end: past the bound of every wait it may have, it fails
	if limit := r.runDeadline(len(proc.Actions.Capture)); status.Phase == PhaseRunning && status.StartedAt != nil && r.Now().Sub(status.StartedAt.Time) > limit {
		return r.fail(ctx, backup, status, failure.Classed(failure.Timeout, fmt.Errorf("the run did not end within %s, the bound of its steps' deadlines, "+
			"their inputs' waits and its stream server's placement", limit)))
	}
	if err := r.ensureRunVolume(ctx, backup); err != nil {
		return err
	}
	if err := r.ensureClaimAccount(ctx, ns, StepServiceAccount); err != nil {
		return err
	}
	if status.Phase == PhaseCaptured {
		return r.seal(ctx, backup, spec.DataSetRef.Name, c, catalog, proc, status)
	}
	// the capture's stream server runs before the first step that streams and while the steps run
	streams, err := proc.streams()
	if err != nil {
		return r.fail(ctx, backup, status, err)
	}
	if streams {
		if err := r.captureServer(ctx, backup, c, proc, status.AvoidedNodes); err != nil {
			if transient(err) {
				return err
			}
			return r.fail(ctx, backup, status, err)
		}
		moved, err := r.placeCaptureServer(ctx, backup, &status)
		if failure.ClassOf(err) == failure.Unschedulable {
			return r.fail(ctx, backup, status, err)
		}
		if err != nil || moved {
			return err
		}
	}
	index := 1 + len(slices.DeleteFunc(slices.Clone(status.Steps), func(s StepStatus) bool { return s.Phase != "capture" || s.State != StepSucceeded }))
	if index > len(proc.Actions.Capture) {
		status.Phase, status.Message = PhaseCaptured, "every capture step succeeded; sealing the point"
		return r.writeStatus(ctx, backup, status)
	}
	traits, err := actionTraits("capture", proc.Actions.Capture, StepServiceAccount)
	if err != nil {
		return r.fail(ctx, backup, status, declaration(err))
	}
	// the step runs in one Pod with the steps around it that share its security context
	g := groupOf(groupSteps(traits), index-1)
	job := runName(backup.GetUID(), g.Start+1, 1)
	added := false
	for i := g.Start + 1; i <= g.End; i++ {
		if !slices.ContainsFunc(status.Steps, func(s StepStatus) bool { return s.Phase == "capture" && s.Index == i }) {
			status.Steps = append(status.Steps, StepStatus{Phase: "capture", Index: i, Attempt: 1, Job: job, State: StepPrepared})
			added = true
		}
	}
	if added {
		if err := r.writeStatus(ctx, backup, status); err != nil {
			return err
		}
	}
	var members []*StepStatus
	for i := range status.Steps {
		if s := &status.Steps[i]; s.Phase == "capture" && s.Index > g.Start && s.Index <= g.End {
			members = append(members, s)
		}
	}
	slices.SortFunc(members, func(a, b *StepStatus) int { return a.Index - b.Index })
	if members[0].State == StepPrepared {
		if err := r.prepare(ctx, backup, c, catalog, proc, status.Steps, members); err != nil {
			if transient(err) {
				// every object of the steps is stored before it is used: the next pass continues with the same ones
				return fmt.Errorf("capture steps %d-%d: %w", g.Start+1, g.End, err)
			}
			class := classOf(err, failure.PlatformError)
			// a granted input that does not exist yet, such as the Secret a store's provisioner writes once the store
			// is ready, is waited for within the step deadline from when the steps became due; each pass looks again
			if class == failure.InputMissing {
				if r.Now().Sub(due(status)) <= r.StepDeadline {
					message := fmt.Sprintf("capture step %d waits for its input: %v", members[0].Index, err)
					if status.Message == message {
						return nil
					}
					status.Message = message
					return r.writeStatus(ctx, backup, status)
				}
				err = fmt.Errorf("did not appear within %s: %w", r.StepDeadline, err)
			}
			for _, m := range members {
				m.failed(class, err.Error(), r.Now())
			}
			return r.fail(ctx, backup, status, failure.Classed(class, fmt.Errorf("capture step %d: %w", members[0].Index, err)))
		}
		released := metav1.NewTime(r.Now())
		for _, m := range members {
			m.State, m.StartedAt = StepReleased, &released
		}
		status.Message = ""
		return r.writeStatus(ctx, backup, status)
	}
	seen := make([]StepStatus, len(members))
	for i, m := range members {
		seen[i] = *m
	}
	labels := make([]string, len(members))
	for i, m := range members {
		labels[i] = fmt.Sprintf("capture-%d", m.Index)
	}
	done, err := r.observe(ctx, backup, job, labels, members)
	if err != nil {
		return err
	}
	if !done {
		if slices.EqualFunc(seen, members, func(a StepStatus, b *StepStatus) bool { return reflect.DeepEqual(a, *b) }) {
			return nil
		}
		return r.writeStatus(ctx, backup, status)
	}
	// what the steps were granted ends with their Job's run, not with the retained Job
	if err := r.releaseGranted(ctx, ns, job); err != nil {
		return err
	}
	for _, m := range members {
		if m.State == StepFailed {
			return r.fail(ctx, backup, status, failure.Classed(failure.Class(m.Reason), fmt.Errorf("capture step %d: %s", m.Index, m.Message)))
		}
	}
	return r.writeStatus(ctx, backup, status)
}

// runDeadline bounds a capture run of this many capture steps from its start until it is captured: each step may run
// for the step deadline and wait as long for its inputs, and its stream server may wait for its placement once more
// than it may move (server_placement.go). The seal that follows has a deadline of its own.
func (r *Runner) runDeadline(steps int) time.Duration {
	return r.StepDeadline*time.Duration(2*steps) + r.placementDeadline()*(MaxServerMoves+1)
}

// due is when the run's next capture steps became due: when the last of its finished steps ended, else when it started.
func due(status RunStatus) time.Time {
	var since time.Time
	if status.StartedAt != nil {
		since = status.StartedAt.Time
	}
	for _, s := range status.Steps {
		if s.FinishedAt != nil && s.FinishedAt.After(since) {
			since = s.FinishedAt.Time
		}
	}
	return since
}

type procedureSpec struct {
	CaptureBindings map[string]struct {
		From      string `json:"from"`
		GrantRef  string `json:"grantRef"`
		ConfigRef string `json:"configRef"`
	} `json:"captureBindings"`
	Artifacts map[string]struct {
		Path string `json:"path"`
	} `json:"artifacts"`
	Actions struct {
		Capture []json.RawMessage `json:"capture"`
	} `json:"actions"`
	Chain *chainSpec `json:"chain"`
}

// chainSpec names the capture outputs that bound a delta point of a chained procedure (spec.chain).
type chainSpec struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// catalog freezes the registered declarations once per run and keeps the bytes in the journal. A restarted run reads
// the same bytes back by their recorded digest.
func (r *Runner) catalog(ctx context.Context, backup *unstructured.Unstructured, dataSet string, status *RunStatus) ([]byte, error) {
	secrets := r.Kube.CoreV1().Secrets(r.Journal)
	name := fmt.Sprintf("yk-%s-catalog", backup.GetUID())
	if status.Catalog != "" {
		s, err := secrets.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		raw := s.Data["catalog.json"]
		if digest(raw) != status.Catalog || s.Labels[api.Key("run")] != string(backup.GetUID()) {
			return nil, errors.New("frozen catalog differs from the run's record")
		}
		return raw, nil
	}
	c, err := r.Registrations.FreezeCapture(ctx, backup.GetNamespace(), dataSet)
	if err != nil {
		return nil, declaration(err)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	yes := true
	s, existed, err := getOrCreate(ctx, secrets, &core.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: r.Journal, Labels: map[string]string{api.Key("run"): string(backup.GetUID())}},
		Immutable:  &yes, Type: core.SecretTypeOpaque, Data: map[string][]byte{"catalog.json": raw},
	})
	if err == nil && existed {
		// An earlier pass froze it but could not record it: that catalog is the run's.
		if s.Labels[api.Key("run")] != string(backup.GetUID()) {
			return nil, errors.New("catalog belongs to another run")
		}
		raw, err = s.Data["catalog.json"], nil
	}
	if err != nil {
		return nil, err
	}
	status.Catalog = digest(raw)
	status.RuntimeImages, status.Runtimes, status.Procedure = runtimeImages(raw), frozenRuntimes(raw), frozenProcedure(raw)
	return raw, r.writeStatus(ctx, backup, *status)
}

// transient reports an answer that a later attempt with the same objects can overcome: a conflicting concurrent update,
// a timeout, throttling, an unavailable server or storage behind it, a broker that could not be reached, or no answer
// at all.
func transient(err error) bool {
	var retryable Retryable
	return errors.As(err, &retryable) || apierrors.IsConflict(err) || apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) ||
		apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) ||
		storageUnavailable(err) || unanswered(err)
}

// storageUnavailable reports an answer of the API server whose cause is its storage not answering in time, whatever
// status it came with: the API server answers some writes with a status of its own, such as 422 Invalid for a Service
// whose cluster IP it could not allocate, and names etcd's own error in its message. These are etcd's errors for a
// request it did not decide (go.etcd.io/etcd/api/v3/v3rpc/rpctypes); none of them says anything of the object.
func storageUnavailable(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	message := status.Status().Message
	return slices.ContainsFunc(etcdUnavailable, func(cause string) bool { return strings.Contains(message, cause) })
}

// etcdUnavailable are the messages of etcd's errors for a request it did not decide.
var etcdUnavailable = []string{
	"etcdserver: request timed out",
	"etcdserver: leader changed",
	"etcdserver: no leader",
	"etcdserver: too many requests",
	"etcdserver: server stopped",
	"etcdserver: timed out waiting for read index response",
}

func digest(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func owner(backup *unstructured.Unstructured) metav1.OwnerReference {
	yes := true
	return metav1.OwnerReference{APIVersion: backup.GetAPIVersion(), Kind: backup.GetKind(), Name: backup.GetName(), UID: backup.GetUID(), Controller: &yes}
}

func runVolumeName(backup *unstructured.Unstructured) string {
	return fmt.Sprintf("yk-%s-run", backup.GetUID())
}

// ensureRunVolume gives the run its private volume for the point and work files; it ends with the Backup.
func (r *Runner) ensureRunVolume(ctx context.Context, backup *unstructured.Unstructured) error {
	claims := r.Kube.CoreV1().PersistentVolumeClaims(backup.GetNamespace())
	pvc := &core.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: runVolumeName(backup), Namespace: backup.GetNamespace(), OwnerReferences: []metav1.OwnerReference{owner(backup)},
			Labels: map[string]string{api.Key("run"): string(backup.GetUID())}},
		Spec: core.PersistentVolumeClaimSpec{
			AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
			Resources:   core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: r.RunVolume}},
		},
	}
	if r.StorageClass != "" {
		pvc.Spec.StorageClassName = &r.StorageClass
	}
	_, _, err := getOrCreate(ctx, claims, pvc)
	return err
}

// Step identity: the cluster roles the chart installs for a step's claim, bound per application namespace.
const (
	ClaimPodsRole    = "yoink-step-claim-pods"
	ClaimTicketsRole = "yoink-step-claim-tickets"
)

// ensureClaimAccount gives a namespace a step identity, yoink-step or yoink-prepare: a service account without
// automatic token, allowed to read its own Pods and to claim tickets in the journal. Admission there limits it to
// tickets naming that account.
func (r *Runner) ensureClaimAccount(ctx context.Context, ns, account string) error {
	no := false
	labels := map[string]string{api.Key("component"): "procedure-step"}
	if _, _, err := getOrCreate(ctx, r.Kube.CoreV1().ServiceAccounts(ns), &core.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: account, Namespace: ns, Labels: labels}, AutomountServiceAccountToken: &no,
	}); err != nil {
		return err
	}
	subject := []rbac.Subject{{Kind: rbac.ServiceAccountKind, Namespace: ns, Name: account}}
	for _, b := range []rbac.RoleBinding{
		{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: account, Labels: labels}, Subjects: subject,
			RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: ClaimPodsRole}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: r.Journal, Name: account + "-" + ns, Labels: labels}, Subjects: subject,
			RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: ClaimTicketsRole}},
	} {
		if _, _, err := getOrCreate(ctx, r.Kube.RbacV1().RoleBindings(b.Namespace), &b); err != nil {
			return err
		}
	}
	return nil
}

// prepare freezes a group of capture steps, creates their suspended Job and credential, and releases it through the
// dispatcher. The steps that bind share their binding (groupSteps), which only they receive.
func (r *Runner) prepare(ctx context.Context, backup *unstructured.Unstructured, c enrollment.CaptureCatalog, catalog []byte, proc procedureSpec, done []StepStatus, members []*StepStatus) error {
	ns := backup.GetNamespace()
	job := members[0].Job
	binds := make([]string, len(members))
	for i, m := range members {
		var action struct {
			Bind string `json:"bind"`
		}
		if err := json.Unmarshal(proc.Actions.Capture[m.Index-1], &action); err != nil {
			return declaration(err)
		}
		binds[i] = action.Bind
	}
	var granted *grantedBinding
	if bind := cmp.Or(binds...); bind != "" {
		action := struct{ Bind string }{bind}
		b, ok := proc.CaptureBindings[action.Bind]
		if !ok || b.GrantRef == "" || b.ConfigRef == "" {
			return declaration(fmt.Errorf("binding %q has no grant and format", action.Bind))
		}
		source, err := r.bindingSource(ctx, c, b.From)
		if err != nil {
			return declaration(err)
		}
		ref := bindingRef{From: b.From, GrantRef: b.GrantRef, ConfigRef: b.ConfigRef}
		if granted, err = r.grantBinding(ctx, ns, job, action.Bind, ref, source, r.sourceUID(c, b.From)); err != nil {
			return err
		}
	}
	scalars := map[string]string{}
	if proc.Chain != nil {
		previous, err := r.previousEnd(ctx, ns, c.DataSet.GetName())
		if err != nil {
			return err
		}
		scalars["chain.previousTo"] = previous
	}
	for _, d := range done {
		if d.Phase != "capture" || d.State != StepSucceeded {
			continue
		}
		for k, v := range d.Outputs {
			scalars["point.outputs."+k] = v
		}
	}
	nodes, err := r.captureNodes(ctx, backup, c, proc)
	if err != nil {
		return err
	}
	release := stepRelease{Owner: backup, Name: job, RunVolume: runVolumeName(backup), Granted: granted, RequiredNodes: nodes}
	for i, m := range members {
		request := map[string]any{"phase": "capture", "stepIndex": m.Index, "runID": string(backup.GetUID()), "timeout": r.StepDeadline.String()}
		if binds[i] != "" && len(granted.Binding.Env) > 0 {
			request["inheritEnv"] = slices.Sorted(maps.Keys(granted.Binding.Env))
		}
		if len(scalars) > 0 {
			request["scalars"] = scalars
		}
		label := fmt.Sprintf("capture-%d", m.Index)
		release.Steps = append(release.Steps, releaseStep{Label: label, Attempt: fmt.Sprintf("capture-%d-%d", m.Index, m.Attempt), Request: request})
	}
	released, err := r.release(ctx, c, catalog, release)
	for i, rs := range released {
		members[i].Digest = rs.Digest
	}
	return err
}

// stepRelease is a group of frozen steps to release in one Job: the run that owns their plan and Job, the Job's name
// (also its plan's, ticket's and approval's), each step's request, and what binds them all.
type stepRelease struct {
	Owner     *unstructured.Unstructured
	Name      string
	RunVolume string
	Steps     []releaseStep
	// Binding binds restore or verify steps to their target; Granted is capture, prepare or into steps' granted
	// binding, whose copies are issued once their Job exists.
	Binding *Binding
	Granted *grantedBinding
	// Account runs the steps, yoink-step unless set (prepare steps' yoink-prepare); SubjectUID is the binding source's
	// UID their grant pins, the catalog's subject unless set (prepare steps': the store as it is now).
	Account, SubjectUID string
	// RequiredNodes are the nodes the run's Pods must run on (StepJob.RequiredNodes), if any.
	RequiredNodes *core.NodeSelector
}

// releaseStep is one step of a stepRelease: its label (capture-1, also its container's name), its attempt directory
// and its request.
type releaseStep struct {
	Label, Attempt string
	Request        map[string]any
}

// releasedStep is a released step's digest, which its result must carry, and the runtime it runs in place of the frozen
// one, if any.
type releasedStep struct {
	Digest  string
	Runtime *api.StepRuntime
}

// release prepares a group of steps from the frozen catalog, creates their plan and suspended Job, stores its approval
// in the journal and releases it through the dispatcher. Every object is stored before it is used, so a retry continues
// with the same ones: a group whose plan is stored takes its steps' documents from it, as they were prepared then, since
// the live declarations a step's preparation reads (replacements of its procedure or runtime) can change while the run
// goes on. It returns each step's digest, which its result must carry, as far as it got.
func (r *Runner) release(ctx context.Context, c enrollment.CaptureCatalog, catalog []byte, s stepRelease) ([]releasedStep, error) {
	replacements, err := r.runtimeReplacements(ctx, c)
	if err != nil {
		return nil, err
	}
	runtimes := slices.Clone(c.Runtimes)
	for _, rp := range replacements {
		runtimes = append(runtimes, rp.Runtime)
	}
	storedDocs, err := r.storedPlan(ctx, s.Owner, s.Name)
	if err != nil {
		return nil, err
	}
	var released []releasedStep
	var frozenSteps []procedure.Step
	var approved []dispatch.ApprovedStep
	var jobSteps []JobStep
	plan := map[string]string{}
	for _, st := range s.Steps {
		rawRequest, err := json.Marshal(st.Request)
		if err != nil {
			return released, err
		}
		doc, stepDigest, err := r.stepDocument(storedDocs, st.Label, catalog, rawRequest, replacements)
		if err != nil {
			return released, declaration(err)
		}
		frozen, err := procedure.Inspect(doc, stepDigest)
		if err != nil {
			return released, declaration(err)
		}
		// a stored document's runtime resolves its image though the live replacement that named it has changed since
		stepRuntimes := runtimes
		if storedDocs != nil {
			if rt, err := documentRuntime(doc); err != nil {
				return released, declaration(err)
			} else if rt != nil {
				stepRuntimes = append(slices.Clone(runtimes), rt)
			}
		}
		// the step's writable directories are mounts of the same container as its binding's
		if b := s.binding(); b != nil && frozen.Binding != "" {
			if err := distinctMounts(b, frozen.WritablePaths...); err != nil {
				return released, declaration(err)
			}
		}
		image, err := runtimeImage(ctx, stepRuntimes, frozen.RuntimeDigest, r.liveDeclaration)
		if err != nil {
			return released, declaration(err)
		}
		resources, err := stepBounds(frozen, r.StepResources)
		if err != nil {
			return released, declaration(err)
		}
		released = append(released, releasedStep{Digest: stepDigest, Runtime: StepRuntimeOf(doc, frozen.RuntimeDigest, replacements, c.Runtimes)})
		frozenSteps = append(frozenSteps, frozen)
		approved = append(approved, dispatch.ApprovedStep{Container: st.Label, Step: doc, StepDigest: stepDigest})
		jobSteps = append(jobSteps, JobStep{
			Container: st.Label, RuntimeImage: image, StepDigest: stepDigest, Attempt: st.Attempt, Resources: resources, Bound: frozen.Binding != "",
			WritablePaths: frozen.WritablePaths, SeedFromImage: frozen.SeedFromImage, Files: frozen.Files, User: frozen.User, Capabilities: frozen.Capabilities,
		})
		maps.Copy(plan, planData(st.Label, doc, frozen.Files))
	}
	if len(jobSteps) == 0 {
		return released, errors.New("a release needs a step")
	}
	if err := r.ensurePlan(ctx, s.Owner, s.Name, plan); err != nil {
		return released, err
	}
	account := cmp.Or(s.Account, StepServiceAccount)
	// the DataSet's name lets a namespace's network policies give its steps what they reach, and no other DataSet's
	dataSet := c.DataSet.GetName()
	if errs := validation.IsValidLabelValue(dataSet); len(errs) != 0 {
		return released, declaration(fmt.Errorf("DataSet name %q cannot label its steps: %s", dataSet, strings.Join(errs, "; ")))
	}
	var beside map[string]string
	if s.RunVolume != "" {
		if beside, err = r.streamServerOf(ctx, s.Owner); err != nil {
			return released, err
		}
	}
	spec := StepJob{
		Beside:    beside,
		Namespace: s.Owner.GetNamespace(), Name: s.Name, Owner: owner(s.Owner), ServiceAccount: account,
		Labels:        map[string]string{api.Key("run"): string(s.Owner.GetUID()), api.Key("step"): s.Steps[0].Label, api.Key("data-set"): dataSet},
		PlatformImage: r.platformImageOf(s.Owner), PlanConfigMap: s.Name, Journal: r.Journal, Ticket: s.Name, RunVolumeClaim: s.RunVolume,
		Deadline: r.StepDeadline, Binding: s.binding(), Steps: jobSteps, RequiredNodes: s.RequiredNodes,
	}
	job, err := r.ensureJob(ctx, spec)
	if err != nil {
		return released, err
	}
	approval := dispatch.Approval{
		Version: 1, Cluster: r.Cluster, SubjectUID: cmp.Or(s.SubjectUID, string(c.SubjectUID)), Job: *job, Journal: r.Journal, Ticket: s.Name,
		Steps: approved, StepDigest: spec.Digest(), ExpiresAt: r.Now().Add(dispatch.ApprovalLifetime).UTC(),
	}
	switch frozenSteps[0].Phase {
	case "capture":
		approval.CaptureInputs = c.Inputs
	case "prepare", "restore", "verify", "into", "recover":
		identity, err := c.Identity()
		if err != nil {
			return released, declaration(err)
		}
		approval.Identity = &identity
	}
	if g := s.Granted; g != nil {
		pins, err := r.issue(ctx, g, job, approval.StepDigest)
		if err != nil {
			return released, err
		}
		approval.GrantSecret, approval.GrantConfigMap, approval.GrantVolume = pins.Secret, pins.ConfigMap, pins.Volume
		if g.Binding.Token != nil {
			approval.GrantAudience = g.Binding.Token.Audience
		}
	}
	if err := r.withdrawExpiredApproval(ctx, job, s.Name); err != nil {
		return released, err
	}
	raw, err := r.ensureApproval(ctx, s.Name, approval)
	if err != nil {
		return released, err
	}
	// the stored approval alone: decoding into the one just built would merge the live Job's annotations into it
	var stored dispatch.Approval
	if err := json.Unmarshal(raw, &stored); err != nil {
		return released, err
	}
	if err := stored.Validate(frozenSteps); err != nil {
		return released, err
	}
	resolve := func(ctx context.Context, namespace, name string) (enrollment.RestoreSource, error) {
		if frozenSteps[0].Phase == "capture" {
			return r.Registrations.CaptureSubject(ctx, namespace, name, stored.CaptureInputs)
		}
		return r.Registrations.RestoreSubject(ctx, namespace, name)
	}
	return released, stored.Release(ctx, r.Kube, digest(raw), frozenSteps, resolve, r.Now)
}

// binding is the step's binding: its granted one, or its target's.
func (s stepRelease) binding() *Binding {
	if s.Granted != nil {
		return s.Granted.Binding
	}
	return s.Binding
}

// stepBounds are a step container's resources: its procedure action's declaration as the catalog froze it, else the
// coordinator's default.
func stepBounds(frozen procedure.Step, fallback core.ResourceRequirements) (core.ResourceRequirements, error) {
	if frozen.Resources == nil {
		return fallback, nil
	}
	return frozen.Resources.Requirements()
}

func (r *Runner) sourceUID(c enrollment.CaptureCatalog, from string) types.UID {
	if from == "subjectRef" {
		return c.SubjectUID
	}
	if name, ok := cutPrefix(from, "inputs."); ok {
		return c.Inputs[name].UID
	}
	return ""
}

func cutPrefix(s, prefix string) (string, bool) {
	if len(s) > len(prefix) && s[:len(prefix)] == prefix {
		return s[len(prefix):], true
	}
	return "", false
}

func (r *Runner) bindingResources(ctx context.Context, grantRef, configRef string) (Grant, Format, error) {
	var g Grant
	var f Format
	obj, err := r.Platform.Resource(Grants).Get(ctx, grantRef, metav1.GetOptions{})
	if err != nil {
		return g, f, fmt.Errorf("grant %s: %w", grantRef, err)
	}
	if err := api.Decode(obj.Object, &g, "spec"); err != nil {
		return g, f, err
	}
	obj, err = r.Platform.Resource(Formats).Get(ctx, configRef, metav1.GetOptions{})
	if err != nil {
		return g, f, fmt.Errorf("binding format %s: %w", configRef, err)
	}
	return g, f, api.Decode(obj.Object, &f, "spec")
}

func (r *Runner) bindingSource(ctx context.Context, c enrollment.CaptureCatalog, from string) (*unstructured.Unstructured, error) {
	type ref struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Name       string `json:"name"`
	}
	var reg struct {
		Subject ref            `json:"subjectRef"`
		Inputs  map[string]ref `json:"inputs"`
	}
	if err := api.Decode(c.DataSet.Object, &reg, "spec"); err != nil {
		return nil, err
	}
	ns := c.DataSet.GetNamespace()
	if from == "subjectRef" {
		return r.Registrations.BindingSource(ctx, ns, reg.Subject.APIVersion, reg.Subject.Kind, reg.Subject.Name, c.SubjectUID)
	}
	if name, ok := cutPrefix(from, "inputs."); ok {
		in, found := reg.Inputs[name]
		if !found {
			return nil, fmt.Errorf("binding source %s is not a DataSet input", from)
		}
		return r.Registrations.BindingSource(ctx, ns, in.APIVersion, in.Kind, in.Name, c.Inputs[name].UID)
	}
	return nil, fmt.Errorf("unknown binding source %q", from)
}

// StepRuntimeOf is what a step records when it ran a replacement of its frozen runtime, nil when it ran the frozen one:
// the image that ran and the frozen one, why, and the digests of both declarations (procedure.SpecDigest), which tell
// a runtime that replaced its own earlier declaration of the same image apart from the one it replaced.
func StepRuntimeOf(doc []byte, ran string, replacements map[procedure.ReplacementKey]procedure.Replacement, runtimes []*unstructured.Unstructured) *api.StepRuntime {
	frozen, err := procedure.Replaced(doc)
	if err != nil || frozen == "" {
		return nil
	}
	record := &api.StepRuntime{Digest: ran, Replaces: frozen}
	for key, rp := range replacements {
		if key.Digest != frozen || rp.Runtime == nil {
			continue
		}
		var spec struct {
			Image struct {
				Digest string `json:"digest"`
			} `json:"image"`
		}
		if api.Decode(rp.Runtime.Object, &spec, "spec") != nil || spec.Image.Digest != ran {
			continue
		}
		record.Reason = rp.Reason
		record.Spec, _ = procedure.SpecDigest(rp.Runtime)
		for _, rt := range runtimes {
			if rt != nil && rt.GetKind() == key.Kind && rt.GetNamespace() == key.Namespace && rt.GetName() == key.Name {
				record.ReplacesSpec, _ = procedure.SpecDigest(rt)
			}
		}
	}
	return record
}

// runtimeImage is the reference a pod pulls the image with digest by, which one of runtimes names: that digest, which
// pins what runs, from the registry pullRegistry finds for the runtime.
func runtimeImage(ctx context.Context, runtimes []*unstructured.Unstructured, digest string, current procedure.Declarations) (string, error) {
	for _, rt := range runtimes {
		registry, err := pullRegistry(ctx, rt, digest, current)
		if err != nil {
			return "", err
		}
		if registry != "" {
			return registry + "@" + digest, nil
		}
	}
	return "", errors.New("the frozen runtime names no registry source for its image")
}

// pullRegistry is the registry a cluster pulls the image with digest of the runtime rt from, "" when rt names another
// image or no registry. The sources say where a cluster pulls an image from (contentdigest), so the first registry of
// the cluster's live declaration of rt's kind, namespace and name (current, nil for none) comes first when it names the
// same image: a point frozen in one cluster pulls its image from the registry of the cluster it is restored in. The
// frozen runtime's own registry follows.
func pullRegistry(ctx context.Context, rt *unstructured.Unstructured, digest string, current procedure.Declarations) (string, error) {
	if rt == nil {
		return "", nil
	}
	frozen, err := imageRegistry(rt, digest)
	if err != nil || frozen == "" || current == nil {
		return frozen, err
	}
	switch rt.GetKind() {
	case "ClusterBackupRuntime", "BackupRuntime":
	default:
		return frozen, nil
	}
	live, err := current(ctx, rt.GetKind(), rt.GetNamespace(), rt.GetName())
	if err != nil {
		return "", fmt.Errorf("the runtime %s %s: %w", rt.GetKind(), rt.GetName(), err)
	}
	if live == nil {
		return frozen, nil
	}
	// a live declaration the coordinator cannot read leaves the frozen registry, as one of another image does
	if registry, err := imageRegistry(live, digest); err == nil && registry != "" {
		return registry, nil
	}
	return frozen, nil
}

// imageRegistry is the first registry of the runtime rt's image sources when its image has digest, "" otherwise.
func imageRegistry(rt *unstructured.Unstructured, digest string) (string, error) {
	var spec struct {
		Image struct {
			Digest  string `json:"digest"`
			Sources []struct {
				Registry string `json:"registry"`
			} `json:"sources"`
		} `json:"image"`
	}
	if err := api.Decode(rt.Object, &spec, "spec"); err != nil {
		return "", err
	}
	if spec.Image.Digest != digest {
		return "", nil
	}
	for _, s := range spec.Image.Sources {
		if s.Registry != "" {
			return s.Registry, nil
		}
	}
	return "", nil
}

// planData is a step's part of its group's plan: its document (PlanKey) and its runtime's files, each under its own
// key (FileKey).
func planData(container string, doc []byte, files *procedure.Files) map[string]string {
	data := map[string]string{PlanKey(container): string(doc)}
	if files != nil {
		for name, content := range files.Items {
			data[FileKey(container, name)] = content
		}
	}
	return data
}

// storedPlan is the stored plan of the group name of a run (owner), nil when there is none yet. A plan of another run
// under the name is none of this run's: ensurePlan refuses it.
func (r *Runner) storedPlan(ctx context.Context, owner *unstructured.Unstructured, name string) (map[string]string, error) {
	cm, err := r.Kube.CoreV1().ConfigMaps(owner.GetNamespace()).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].UID != owner.GetUID() {
		return nil, nil
	}
	return cm.Data, nil
}

// stepDocument is the frozen document of the step container of a group and its digest: the one its stored plan holds,
// or else the one prepared from the catalog now.
func (r *Runner) stepDocument(stored map[string]string, container string, catalog, request []byte,
	replacements map[procedure.ReplacementKey]procedure.Replacement) ([]byte, string, error) {
	if doc, ok := stored[PlanKey(container)]; ok {
		return []byte(doc), digest([]byte(doc)), nil
	}
	return procedure.Prepare(catalog, digest(catalog), request, replacements)
}

// documentRuntime is the runtime declaration a frozen step document holds, nil when it holds none.
func documentRuntime(doc []byte) (*unstructured.Unstructured, error) {
	var d struct {
		RuntimeResource json.RawMessage `json:"runtimeResource"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, err
	}
	if len(d.RuntimeResource) == 0 {
		return nil, nil
	}
	rt := &unstructured.Unstructured{}
	if err := rt.UnmarshalJSON(d.RuntimeResource); err != nil {
		return nil, err
	}
	return rt, nil
}

func (r *Runner) ensurePlan(ctx context.Context, backup *unstructured.Unstructured, name string, data map[string]string) error {
	configMaps := r.Kube.CoreV1().ConfigMaps(backup.GetNamespace())
	yes := true
	existing, existed, err := getOrCreate(ctx, configMaps, &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: backup.GetNamespace(), OwnerReferences: []metav1.OwnerReference{owner(backup)},
			Labels: map[string]string{api.Key("run"): string(backup.GetUID())}},
		Immutable: &yes, Data: data,
	})
	if err == nil && existed {
		if !maps.Equal(existing.Data, data) {
			return errors.New("a different frozen step already holds this step's name")
		}
		return nil
	}
	return err
}

func (r *Runner) ensureJob(ctx context.Context, spec StepJob) (*batch.Job, error) {
	want, err := spec.Build()
	if err != nil {
		return nil, err
	}
	job, err := r.createOrGetJob(ctx, want, spec.Owner.UID)
	if err != nil {
		return nil, err
	}
	// typed clients receive objects without type metadata; the approval pins the admitted Job with it
	job.TypeMeta = want.TypeMeta
	return job, nil
}

// approvalSuffix ends the name of a step group's approval in the journal; the rest is the group's Job's and plan's name.
const approvalSuffix = "-approval"

// ensureApproval stores the approval once in the journal. A restarted coordinator releases with the stored bytes, so
// the ticket it may already have issued still matches.
func (r *Runner) ensureApproval(ctx context.Context, name string, a dispatch.Approval) ([]byte, error) {
	secrets := r.Kube.CoreV1().Secrets(r.Journal)
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	yes := true
	s, existed, err := getOrCreate(ctx, secrets, &core.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name + approvalSuffix, Namespace: r.Journal, Labels: map[string]string{api.Key("run"): string(a.Job.OwnerReferences[0].UID)}},
		Immutable:  &yes, Type: core.SecretTypeOpaque, Data: map[string][]byte{"approval.json": raw},
	})
	if err == nil && existed {
		stored := s.Data["approval.json"]
		var prior dispatch.Approval
		if err := json.Unmarshal(stored, &prior); err != nil || prior.Job.UID != a.Job.UID || prior.StepDigest != a.StepDigest {
			return nil, errors.New("stored approval belongs to another Job or step")
		}
		return stored, nil
	}
	return raw, err
}

// withdrawExpiredApproval removes the stored approval of a Job that is still suspended and unreleased once the
// approval has expired, together with its ticket if the dispatcher issued one that nobody claimed. The step can then be
// approved again: the Job cannot run without a release, so nothing of the old approval can still act.
func (r *Runner) withdrawExpiredApproval(ctx context.Context, job *batch.Job, name string) error {
	stored, err := r.Kube.CoreV1().Secrets(r.Journal).Get(ctx, name+approvalSuffix, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var prior dispatch.Approval
	if err := json.Unmarshal(stored.Data["approval.json"], &prior); err != nil {
		return err
	}
	released := job.Spec.Suspend == nil || !*job.Spec.Suspend || job.Annotations[api.Key("dispatch-approval")] != ""
	if r.Now().Before(prior.ExpiresAt) || released {
		return nil
	}
	tickets := r.Kube.CoordinationV1().Leases(r.Journal)
	ticket, err := tickets.Get(ctx, prior.Ticket, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	case ticket.Spec.HolderIdentity != nil || ticket.Spec.AcquireTime != nil:
		return errors.New("an expired approval's ticket was claimed although its Job was never released")
	default:
		precondition := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &ticket.UID, ResourceVersion: &ticket.ResourceVersion}}
		if err := ignoreGone(tickets.Delete(ctx, ticket.Name, precondition)); err != nil {
			return err
		}
	}
	return ignoreGone(r.Kube.CoreV1().Secrets(r.Journal).Delete(ctx, stored.Name, metav1.DeleteOptions{}))
}

// observe reads a released group's Job and brings each of its steps (labels[i] is steps[i]'s, also its container's
// name) up to date: its attempts, the attempts of its own container in the group's Pods, and once its container ended,
// its result from that container's termination message. The logs of ended attempts are kept (keepLogs). When the Job
// failed, the step whose container failed or never ended fails, and the steps after it end as never run. It reports
// whether every step has ended.
func (r *Runner) observe(ctx context.Context, run *unstructured.Unstructured, name string, labels []string, steps []*StepStatus) (bool, error) {
	job, err := r.Kube.BatchV1().Jobs(run.GetNamespace()).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	pods, err := r.jobPods(ctx, job)
	if err != nil {
		return false, err
	}
	finished, failed := jobDone(job)
	var jobMessage string
	if i := slices.IndexFunc(job.Status.Conditions, func(c batch.JobCondition) bool { return c.Type == batch.JobFailed && c.Status == core.ConditionTrue }); i >= 0 {
		jobMessage = job.Status.Conditions[i].Message
	}
	var stoppedBy string
	for i, step := range steps {
		label := labels[i]
		if step.State == StepSucceeded || step.State == StepFailed || step.State == StepStopped {
			continue
		}
		step.Attempts = endAttempts(mergeStepAttempts(step.Attempts, pods, label), job)
		if err := r.keepLogs(ctx, run, label, label, step.Attempts, false); err != nil {
			return false, err
		}
		if stoppedBy != "" {
			step.end(StepStopped, "not run: "+stoppedBy+" failed before it", r.Now())
			continue
		}
		report, reportErr := reportOf(pods, label)
		ended := containerEnded(pods, label)
		switch {
		case ended && reportErr == nil && report.Error == "" && containerSucceeded(pods, label):
			step.succeeded(report, r.Now())
			if step.State == StepFailed {
				stoppedBy = label
			}
		case ended:
			step.failed(stepClass(job, step.Attempts, report.Class, failure.PlatformError), failureOf(report, reportErr, cmp.Or(jobMessage, "the step's container failed")), r.Now())
			stoppedBy = label
		case finished && failed:
			// the Pod ended before this step's container did: an earlier container of the Pod, which says why, or the
			// Job's deadline
			step.failed(stepClass(job, step.Attempts, "", failure.PlatformError), failureOf(report, reportErr, cmp.Or(platformFailure(step.Attempts), jobMessage)), r.Now())
			stoppedBy = label
		case finished:
			step.failed(failure.PlatformError, "the step's container left no report", r.Now())
			stoppedBy = label
		default:
			return false, nil
		}
	}
	return true, nil
}

// succeeded ends a step whose container reported a result: it must be the frozen step's, else the step fails.
func (s *StepStatus) succeeded(report api.StepReport, now time.Time) {
	var result struct {
		StepDigest string            `json:"stepDigest"`
		Stdout     *procedure.Input  `json:"stdout,omitempty"`
		Outputs    map[string]string `json:"outputs,omitempty"`
		Secrets    map[string]string `json:"secrets,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(report.Result))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil || result.StepDigest != s.Digest {
		s.failed(failure.PlatformError, "step result does not belong to the frozen step", now)
		return
	}
	s.Stdout, s.Outputs, s.Secrets = result.Stdout, result.Outputs, result.Secrets
	s.end(StepSucceeded, "", now)
}

// containerStatus is the newest status of a container of the Pods: an init container's or a regular one's.
func containerStatus(pods []core.Pod, container string) *core.ContainerStatus {
	var found *core.ContainerStatus
	for _, p := range pods {
		for _, s := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
			if s.Name == container {
				found = &s
			}
		}
	}
	return found
}

// containerEnded reports whether a container of the Pods ended.
func containerEnded(pods []core.Pod, container string) bool {
	s := containerStatus(pods, container)
	return s != nil && s.State.Terminated != nil
}

// containerSucceeded reports whether a container of the Pods ended with exit code 0.
func containerSucceeded(pods []core.Pod, container string) bool {
	s := containerStatus(pods, container)
	return s != nil && s.State.Terminated != nil && s.State.Terminated.ExitCode == 0
}

// reportOf reads the report a Job's container (an init container's or a regular one's) left in its termination message. A container the runtime could not start
// (reason StartError or ContainerCannotRun) holds the runtime's refusal there instead, and a process that died before
// writing its report may hold anything: both are reported in their own words, never as the JSON decoder's complaint.
func reportOf(pods []core.Pod, container string) (api.StepReport, error) {
	var report api.StepReport
	for _, p := range pods {
		for _, s := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
			if s.Name != container || s.State.Terminated == nil || s.State.Terminated.Message == "" {
				continue
			}
			t := s.State.Terminated
			if t.Reason == "StartError" || t.Reason == "ContainerCannotRun" {
				return report, unreadableReport{fmt.Errorf("the %s container did not start: %s", container, clip(t.Message))}
			}
			if err := json.Unmarshal([]byte(t.Message), &report); err != nil {
				return api.StepReport{}, unreadableReport{fmt.Errorf("the %s container ended (exit %d) without a report: %s", container, t.ExitCode, clip(t.Message))}
			}
			return report, nil
		}
	}
	return report, fmt.Errorf("%s container left no report", container)
}

// unreadableReport is a container's termination message that holds no report: it says more about the failure than the
// Job's own condition, so a failed step reports it.
type unreadableReport struct{ error }

// failureOf is what a failed Job's step reports: its report's error, else why its container left no readable report,
// else the given fallback.
func failureOf(report api.StepReport, err error, fallback string) string {
	var unreadable unreadableReport
	if report.Error == "" && errors.As(err, &unreadable) {
		return unreadable.Error()
	}
	return cmp.Or(report.Error, fallback)
}

// clip keeps a termination message short enough for a status message.
func clip(message string) string {
	const most = 512
	if len(message) <= most {
		return message
	}
	return message[:most] + "…"
}

func (r *Runner) fail(ctx context.Context, backup *unstructured.Unstructured, status RunStatus, cause error) error {
	r.Log.Warn("capture run failed", "namespace", backup.GetNamespace(), "backup", backup.GetName(), "reason", cause)
	r.keepEndingLogs(ctx, backup, status.Steps)
	if err := r.releaseRun(ctx, backup); err != nil {
		return err
	}
	now := metav1.NewTime(r.Now())
	status.Phase, status.Message, status.FinishedAt = PhaseFailed, cause.Error(), &now
	status.Reason = string(classOf(cause, failure.PlatformError))
	status.NotReadyAtFailure = r.notReadyAtFailure(ctx, backup)
	return r.writeStatus(ctx, backup, status)
}

// notReadyAtFailure says which of the subject and readiness refs of a failing Backup's DataSet is not Ready and why,
// by the rules of the first slot's wait (subject_ready.go); "" when all are, the DataSet binds no subject or its
// readiness cannot be read, which the log says.
func (r *Runner) notReadyAtFailure(ctx context.Context, backup *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(backup.Object, "spec", "dataSetRef", "name")
	if name == "" || r.Registrations == nil {
		return ""
	}
	ds, err := r.Platform.Resource(api.DataSets).Namespace(backup.GetNamespace()).Get(ctx, name, metav1.GetOptions{})
	if err == nil && dataSetSubject(ds).Name == "" {
		return ""
	}
	var ready readiness
	if err == nil {
		ready, err = dataSetReadiness(ctx, r.Platform, r.Registrations.StoreResource, ds, r.Now())
	}
	if err != nil {
		if !apierrors.IsNotFound(err) {
			r.Log.Warn("the subject's readiness at the run's failure is unknown", "namespace", backup.GetNamespace(), "backup", backup.GetName(), "reason", err)
		}
		return ""
	}
	if ready.Ready {
		return ""
	}
	return clip(ready.Why)
}

// adopt makes a Backup a person asked for its DataSet's child, as the scheduler's are made, so Argo CD shows it under
// the DataSet and deleting the DataSet removes it. A DataSet that cannot be read yet leaves it as it is: freezing the
// run's declarations reports why.
func (r *Runner) adopt(ctx context.Context, backup *unstructured.Unstructured, dataSet string) error {
	if len(backup.GetOwnerReferences()) != 0 {
		return nil
	}
	ds, err := r.Platform.Resource(api.DataSets).Namespace(backup.GetNamespace()).Get(ctx, dataSet, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"ownerReferences": dataSetOwner(ds)}})
	if err != nil {
		return err
	}
	adopted, err := r.Platform.Resource(Backups).Namespace(backup.GetNamespace()).Patch(ctx, backup.GetName(), types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return err
	}
	backup.Object = adopted.Object
	return nil
}

// sealFinished tells whether a captured run's seal Job has finished successfully, so its point may be committed.
func (r *Runner) sealFinished(ctx context.Context, backup *unstructured.Unstructured, status RunStatus) (bool, error) {
	if status.Phase != PhaseCaptured {
		return false, nil
	}
	job, err := r.Kube.BatchV1().Jobs(backup.GetNamespace()).Get(ctx, sealJobName(backup), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	finished, failed := jobDone(job)
	return finished && !failed, nil
}

// stop honours a person's stop of a Backup in any phase: it removes the Jobs of the steps that were prepared or
// running, the seal Job, and their credential copies, then the run's Pods and volume, ends those steps as stopped and
// records the run as Stopped by the person, without a point. Nothing runs again: a stopped run is final. Objects a
// seal stored already stay in the repository, where the next run's seal reuses them.
func (r *Runner) stop(ctx context.Context, backup *unstructured.Unstructured, status RunStatus, stop api.RunStop) error {
	ns := backup.GetNamespace()
	background := metav1.DeletePropagationBackground
	now := r.Now()
	r.keepEndingLogs(ctx, backup, status.Steps)
	if status.Phase == PhaseCaptured {
		if err := r.removeSeal(ctx, backup); err != nil {
			return err
		}
	}
	for i := range status.Steps {
		step := &status.Steps[i]
		if step.State != StepPrepared && step.State != StepReleased {
			continue
		}
		if err := ignoreGone(r.Kube.BatchV1().Jobs(ns).Delete(ctx, step.Job, metav1.DeleteOptions{PropagationPolicy: &background})); err != nil {
			return err
		}
		if err := r.releaseGranted(ctx, ns, step.Job); err != nil {
			return err
		}
		step.end(StepStopped, "stopped by "+stop.RequestedBy, now)
	}
	if err := r.releaseRun(ctx, backup); err != nil {
		return err
	}
	finished := metav1.NewTime(now)
	status.Phase, status.Message, status.Reason, status.FinishedAt = PhaseStopped, stop.Said(), string(failure.Stopped), &finished
	if status.StartedAt == nil {
		status.StartedAt = &finished
	}
	r.Log.Info("capture run stopped", "namespace", ns, "backup", backup.GetName(), "by", stop.RequestedBy)
	return r.writeStatus(ctx, backup, status)
}

// releaseRun removes what holds a finished run's data in its namespace: its Pods, whose results the coordinator has
// read and whose tool logs it kept as StepLogs (keepLogs), and then its run volume, which a Pod's claim would
// otherwise keep. It runs before a run's final status, since the coordinator does not come back to a finished run.
func (r *Runner) releaseRun(ctx context.Context, run *unstructured.Unstructured) error {
	ns := run.GetNamespace()
	// the stream servers first: their Jobs would start their Pods again
	if err := r.removeStreamServers(ctx, run); err != nil {
		return err
	}
	selector := metav1.ListOptions{LabelSelector: api.Key("run") + "=" + string(run.GetUID())}
	if err := r.Kube.CoreV1().Pods(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, selector); err != nil {
		return err
	}
	r.forgetLogs(run) // the Pods are gone: no log is left to keep
	return ignoreGone(r.Kube.CoreV1().PersistentVolumeClaims(ns).Delete(ctx, runVolumeName(run), metav1.DeleteOptions{}))
}

// writeStatus stores the Backup's status and reports what changed in it as Events.
func (r *Runner) writeStatus(ctx context.Context, backup *unstructured.Unstructured, status RunStatus) error {
	var spec runSpec
	var before RunStatus
	if err := errors.Join(api.Decode(backup.Object, &spec, "spec"), api.Decode(backup.Object, &before, "status")); err != nil {
		return err
	}
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	obj := backup.DeepCopy()
	obj.Object["status"] = m
	updated, err := r.Platform.Resource(Backups).Namespace(obj.GetNamespace()).UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	backup.Object = updated.Object
	r.backupEvents(ctx, backup, spec.DataSetRef.Name, before, status)
	return nil
}

// sealJobName is the name of a run's seal Job and of its ConfigMap.
func sealJobName(backup metav1.Object) string { return fmt.Sprintf("yk-%.12s-seal", backup.GetUID()) }

// removeSeal removes a stopped run's seal Job, whether or not its start was recorded.
func (r *Runner) removeSeal(ctx context.Context, backup *unstructured.Unstructured) error {
	background := metav1.DeletePropagationBackground
	return ignoreGone(r.Kube.BatchV1().Jobs(backup.GetNamespace()).Delete(ctx, sealJobName(backup), metav1.DeleteOptions{PropagationPolicy: &background}))
}

// seal writes the captured point through a seal Job: the platform's program encrypts it in the DataSet's namespace and
// commits it through the broker. The run volume ends with a sealed point; a failed seal keeps it for diagnosis until
// the Backup is deleted.
func (r *Runner) seal(ctx context.Context, backup *unstructured.Unstructured, dataSet string, c enrollment.CaptureCatalog, catalog []byte, proc procedureSpec, status RunStatus) error {
	ns := backup.GetNamespace()
	name := sealJobName(backup)
	// every capture step succeeded, so the stream server stored every stream: its records are on the run volume
	if err := r.removeStreamServers(ctx, backup); err != nil {
		return err
	}
	if err := r.ensureSealAccount(ctx, ns); err != nil {
		return err
	}
	var evidence []procedure.Input
	for _, st := range status.Steps {
		if st.Phase == "capture" && st.State == StepSucceeded && st.Stdout != nil {
			evidence = append(evidence, *st.Stdout)
		}
	}
	rawEvidence, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	tier, every, compression, err := r.tierOf(ctx, c)
	if err != nil {
		if transient(err) {
			return err
		}
		return r.fail(ctx, backup, status, declaration(err))
	}
	rawCompression, err := json.Marshal(compression)
	if err != nil {
		return err
	}
	data := map[string]string{"catalog.json": string(catalog), "evidence.json": string(rawEvidence), "compression.json": string(rawCompression)}
	// the capture's string outputs, which the manifest records for the point's restores (repository.OutputCheckPrefix)
	captured := map[string]string{}
	for _, st := range status.Steps {
		if st.Phase == "capture" && st.State == StepSucceeded {
			maps.Copy(captured, st.Outputs)
		}
	}
	if len(captured) > 0 {
		raw, err := json.Marshal(captured)
		if err != nil {
			return err
		}
		data["outputs.json"] = string(raw)
	}
	if proc.Chain != nil {
		// the chain is decided once, before the seal begins: once it has written the point, that point is the data
		// set's newest, and a later pass would hold it against itself
		decided, err := r.Kube.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
		switch {
		case err == nil && decided.Data["chain.json"] != "":
			data["chain.json"] = decided.Data["chain.json"]
		case err != nil && !apierrors.IsNotFound(err):
			return err
		default:
			chain, err := r.sealChain(ctx, ns, dataSet, *proc.Chain, status)
			if err != nil {
				if transient(err) {
					return err
				}
				return r.fail(ctx, backup, status, err)
			}
			raw, err := json.Marshal(chain)
			if err != nil {
				return err
			}
			data["chain.json"] = string(raw)
		}
	}
	yes := true
	if _, _, err := getOrCreate(ctx, r.Kube.CoreV1().ConfigMaps(ns), &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, OwnerReferences: []metav1.OwnerReference{owner(backup)}, Labels: map[string]string{api.Key("run"): string(backup.GetUID())}},
		Immutable:  &yes, Data: data,
	}); err != nil {
		return err
	}
	want, err := SealJob{
		Namespace: ns, Name: name, Owner: owner(backup), PlatformImage: r.platformImageOf(backup), Broker: r.Broker, DataSet: dataSet, Backup: backup.GetName(),
		Tier: tier, Interval: every, SealConfigMap: name, RunVolumeClaim: runVolumeName(backup), Deadline: r.StepDeadline, Resources: r.transferResources(),
		Labels: map[string]string{api.Key("run"): string(backup.GetUID()), api.Key("step"): "seal", "app.kubernetes.io/name": "yoink-seal"},
	}.Build()
	if err != nil {
		return err
	}
	job, err := r.createOrGetJob(ctx, want, backup.GetUID())
	if err != nil {
		return err
	}
	i := slices.IndexFunc(status.Steps, func(s StepStatus) bool { return s.Phase == "seal" })
	if i < 0 {
		started := metav1.NewTime(r.Now())
		status.Steps = append(status.Steps, StepStatus{Phase: "seal", Index: 1, Attempt: 1, Job: name, State: StepReleased, StartedAt: &started})
		return r.writeStatus(ctx, backup, status)
	}
	step := &status.Steps[i]
	pods, attempts, err := r.jobAttempts(ctx, job, step.Attempts)
	if err != nil {
		return err
	}
	changed := !reflect.DeepEqual(attempts, step.Attempts)
	step.Attempts = attempts
	finished, failed := jobDone(job)
	if !finished {
		if changed {
			return r.writeStatus(ctx, backup, status)
		}
		return nil
	}
	report, reportErr := reportOf(pods, "seal")
	var sealed PointStatus
	if reportErr != nil || failed || report.Error != "" || json.Unmarshal(report.Result, &sealed) != nil || sealed.Run == "" || sealed.ID == "" {
		message := failureOf(report, reportErr, "the seal Job failed")
		step.failed(stepClass(job, step.Attempts, report.Class, failure.PlatformError), message, r.Now())
		return r.fail(ctx, backup, status, failure.Classed(failure.Class(step.Reason), fmt.Errorf("seal: %s", message)))
	}
	if err := r.releaseRun(ctx, backup); err != nil {
		return err
	}
	now := metav1.NewTime(r.Now())
	step.end(StepSucceeded, "", now.Time)
	status.Point, status.Phase, status.FinishedAt, status.Message = &sealed, PhaseSucceeded, &now, "point sealed in the repository"
	return r.writeStatus(ctx, backup, status)
}

// previousEnd is where a chained data set's newest point ends, which its next delta starts at: the empty word before
// its first point.
func (r *Runner) previousEnd(ctx context.Context, namespace, dataSet string) (string, error) {
	if r.Chains == nil {
		return "", declaration(errors.New("the coordinator reads no chains: a chained procedure needs the broker"))
	}
	answer, err := r.Chains.Chain(ctx, namespace, dataSet, "")
	if err != nil {
		return "", err
	}
	if answer.Previous == nil {
		return "", nil
	}
	return answer.Previous.To, nil
}

// sealChain is a captured delta point's bounds from its capture outputs, which must start where the newest point of
// the data set ends: a gap or an overlap fails the Backup before anything is sealed. The first point has no point before
// it and starts where its capture says (a step's output is never empty), as the oldest point a retention keeps does.
func (r *Runner) sealChain(ctx context.Context, namespace, dataSet string, chain chainSpec, status RunStatus) (repository.Chain, error) {
	outputs := map[string]string{}
	for _, st := range status.Steps {
		if st.Phase == "capture" && st.State == StepSucceeded {
			maps.Copy(outputs, st.Outputs)
		}
	}
	from, hasFrom := outputs[chain.From]
	to, hasTo := outputs[chain.To]
	bounds := repository.Chain{From: from, To: to}
	if !hasFrom || !hasTo {
		return bounds, declaration(fmt.Errorf("the capture reported no outputs %s and %s, which bound the delta point", chain.From, chain.To))
	}
	if err := bounds.Validate(); err != nil {
		return bounds, declaration(err)
	}
	previous, err := r.previousEnd(ctx, namespace, dataSet)
	if err != nil {
		return bounds, err
	}
	if previous != "" && from != previous {
		return bounds, failure.Classed(failure.VerifyMismatch, fmt.Errorf("the delta point starts at %s, but the newest point ends at %s: a gap or an overlap in the chain", word(from), word(previous)))
	}
	return bounds, nil
}

// word names a chain bound in a message, the empty word as such.
func word(w string) string {
	if w == "" {
		return "the beginning"
	}
	return w
}

// runningBackup names another Backup of the same DataSet that holds its turn: one that started and has not finished,
// or one that has not started either and is older (by creation, then by name). It names none when the turn is free.
func (r *Runner) runningBackup(ctx context.Context, backup *unstructured.Unstructured, dataSet string) (string, error) {
	list, err := r.Platform.Resource(Backups).Namespace(backup.GetNamespace()).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	created := backup.GetCreationTimestamp()
	for _, other := range list.Items {
		if other.GetName() == backup.GetName() || other.GetDeletionTimestamp() != nil {
			continue
		}
		name, _, _ := unstructured.NestedString(other.Object, "spec", "dataSetRef", "name")
		phase, _, _ := unstructured.NestedString(other.Object, "status", "phase")
		if name != dataSet || terminal(phase) {
			continue
		}
		if _, stopping, _ := unstructured.NestedMap(other.Object, "spec", "stop"); stopping && phase == "" {
			continue // a stop ends a run that never started at its next pass, without a turn
		}
		if reason, _, _ := unstructured.NestedString(other.Object, "status", "reason"); waitsForSubject(RunStatus{Phase: phase, Reason: reason}) {
			continue // a first slot that waits for its subject holds up no other run of the data set
		}
		otherCreated := other.GetCreationTimestamp()
		older := otherCreated.Before(&created) || (otherCreated.Equal(&created) && other.GetName() < backup.GetName())
		if phase != "" || older {
			return other.GetName(), nil
		}
	}
	return "", nil
}

// runningRecover names an unfinished Restore in mode recover of the same DataSet, which holds every Backup of it but the
// final one it takes itself: a capture while the recover overwrites the store would read a store half restored.
func (r *Runner) runningRecover(ctx context.Context, backup *unstructured.Unstructured, dataSet string) (string, error) {
	list, err := r.Platform.Resource(Restores).Namespace(backup.GetNamespace()).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	for _, rs := range list.Items {
		mode, _, _ := unstructured.NestedString(rs.Object, "spec", "mode")
		name, _, _ := unstructured.NestedString(rs.Object, "spec", "dataSetRef", "name")
		phase, _, _ := unstructured.NestedString(rs.Object, "status", "phase")
		if mode != api.ModeRecover || name != dataSet || api.RestoreFinished(phase) || rs.GetDeletionTimestamp() != nil {
			continue
		}
		if backup.GetLabels()[api.Key("restore")] == string(rs.GetUID()) {
			continue // the recover's own final point
		}
		return rs.GetName(), nil
	}
	return "", nil
}

// tierOf reads the tier the enrollment assigns the DataSet now, from the live DataSet that the frozen one still is,
// the tier's capture cadence and the compression of the seal (sealCompression). The frozen catalog holds declarations only,
// never status.
func (r *Runner) tierOf(ctx context.Context, c enrollment.CaptureCatalog) (string, time.Duration, repository.Compression, error) {
	live, err := r.Platform.Resource(api.DataSets).Namespace(c.DataSet.GetNamespace()).Get(ctx, c.DataSet.GetName(), metav1.GetOptions{})
	if err != nil {
		return "", 0, repository.Compression{}, err
	}
	if live.GetUID() != c.DataSet.GetUID() {
		return "", 0, repository.Compression{}, errors.New("the DataSet was replaced after its capture")
	}
	tier, _, err := unstructured.NestedString(live.Object, "status", "enrollment", "tier")
	if err != nil || tier == "" {
		return "", 0, repository.Compression{}, errors.New("the DataSet's enrollment names no tier")
	}
	t, err := r.Platform.Resource(api.BackupTiers).Get(ctx, tier, metav1.GetOptions{})
	if err != nil {
		return "", 0, repository.Compression{}, fmt.Errorf("tier %s: %w", tier, err)
	}
	every, _, err := unstructured.NestedString(t.Object, "spec", "captureEvery")
	if err != nil {
		return "", 0, repository.Compression{}, err
	}
	d, err := api.ParseCadence(every)
	return tier, d, sealCompression(c.DataSet, c.Procedure, t), err
}

// transferResources are the bounds of the seal, stream and fetch workers' containers: nil for the package's
// TransferResources.
func (r *Runner) transferResources() *core.ResourceRequirements {
	if len(r.TransferResources.Limits) == 0 && len(r.TransferResources.Requests) == 0 {
		return nil
	}
	return &r.TransferResources
}
