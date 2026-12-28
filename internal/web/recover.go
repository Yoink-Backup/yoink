// A recover through the console: the plan, the confirmed stop of the writers and request of the Restore, where it
// stands, and the start of the writers once it passed. All it keeps lies in the cluster: the Restore, and on each
// stopped workload why it is stopped, so a dropped connection, an expired token or a restarted console loses nothing.
package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/online"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/shell"
)

// doRecover names a recover as a form (?do=) and as a confirmation's action; doRecoverFinish the form that starts the
// stopped workloads.
const (
	doRecover       = "recover"
	doRecoverFinish = "recover-finish"
)

// recoverStopTimeout is how long the console waits for stopped workloads to run no Pod, below the server's time to
// answer a request.
const recoverStopTimeout = 4 * time.Minute

// maxRecoverReason is the length of a Restore's reason the CRD takes.
const maxRecoverReason = 1024

// planReason stands for the person's reason in the dry run that asks admission, which stores nothing.
const planReason = "plan of a recover, not yet confirmed"

// storeResource discovers the resource of a store's kind.
func storeResource(ctx context.Context, core kubernetes.Interface, apiVersion, kind string) metav1.APIResource {
	return discoverKind(ctx, core, map[string][]metav1.APIResource{}, apiVersion, kind)
}

// recoverTarget is the point a recover writes into the data set's store.
type recoverTarget struct {
	Namespace, DataSet, Point string
}

// recovery is what a recover would do now, and the state that says so.
type recovery struct {
	plan          online.RecoverPlan
	name, state   string
	dataSetUID    string
	generation    int64
	age           time.Duration
	stoppedBefore []string
	Confirmation  string
	Expires       time.Time
}

// text is the plan as the person reads it before they confirm.
func (r recovery) text() string {
	var b strings.Builder
	b.WriteString(r.plan.TextFor("the console"))
	if r.age > 0 {
		fmt.Fprintf(&b, "The point is %s old.\n", strings.TrimSuffix(r.age.Round(time.Minute).String(), "0s"))
	}
	if len(r.stoppedBefore) > 0 {
		fmt.Fprintf(&b, "An earlier attempt stopped %s already; they start again with the replicas named above.\n", strings.Join(r.stoppedBefore, ", "))
	}
	return b.String()
}

// recoverName is the Restore's name, the same for every recover planned while the data set has the same earlier ones:
// of two confirmed from the same state, the API server takes one.
func recoverName(dataSet, uid string, earlier []online.RecoverRun) string {
	h := sha256.New()
	h.Write([]byte(uid))
	for _, r := range earlier {
		h.Write([]byte("\x00" + r.Name + "\x00" + r.UID))
	}
	return online.PreservationName(dataSet, "recover-"+hex.EncodeToString(h.Sum(nil)[:6]))
}

// readRecover reads what a recover would do, and refuses it where the caller lacks a right or another recover of the data
// set has not ended. It writes nothing: admission is asked by a dry run.
func (g *guarded) readRecover(ctx context.Context, c caller, t recoverTarget) (recovery, error) {
	var r recovery
	if err := validTarget(t.Namespace, t.DataSet, t.Point); err != nil {
		return r, err
	}
	if err := require(ctx, c.core, authorizationv1.ResourceAttributes{Namespace: t.Namespace, Verb: "create", Group: api.Group, Resource: "restores"}); err != nil {
		return r, err
	}
	earlier, err := online.Recovers(ctx, c.dyn, t.Namespace, t.DataSet)
	if err != nil {
		return r, err
	}
	for _, run := range earlier {
		if run.Unfinished {
			return r, refuse(http.StatusConflict, "Restore "+t.Namespace+"/"+run.Name+" recovers this data set and has not ended: one recover of a data set at a time. recover_status says where it stands.")
		}
	}
	if r.plan, err = online.PlanRecover(ctx, c.core, c.dyn, t.Namespace, t.DataSet, t.Point, true); err != nil {
		return r, err
	}
	workloads, err := online.ReadWorkloads(ctx, c.core, t.Namespace, r.plan.Stopped)
	if err != nil {
		return r, err
	}
	type workloadState struct {
		Kind, Name        string
		Replicas, Restart int32
	}
	var states []workloadState
	for _, w := range workloads {
		resource := strings.ToLower(w.Kind) + "s"
		if err := require(ctx, c.core, authorizationv1.ResourceAttributes{Namespace: t.Namespace, Verb: "patch", Group: "apps", Resource: resource, Name: w.Name}); err != nil {
			return r, err
		}
		s := workloadState{Kind: w.Kind, Name: w.Name, Replicas: w.Replicas, Restart: w.Replicas}
		if w.Replicas == 0 && w.Record != nil {
			s.Restart = w.Record.Replicas
			r.plan.Running = append(r.plan.Running, online.StoppedWorkload{Kind: w.Kind, Name: w.Name, Replicas: s.Restart})
			r.stoppedBefore = append(r.stoppedBefore, w.Kind+" "+w.Name)
		}
		states = append(states, s)
	}
	if r.dataSetUID, r.generation, err = datasetIdentity(ctx, c.dyn, t.Namespace, t.DataSet); err != nil {
		return r, err
	}
	r.name = recoverName(t.DataSet, r.dataSetUID, earlier)
	request := online.PointRequest{ExpectedCluster: g.expected, Namespace: t.Namespace, DataSet: t.DataSet, Name: r.name, Point: t.Point,
		Mode: api.ModeRecover, Reason: planReason, DataSetUID: r.dataSetUID, DataSetGeneration: r.generation}
	bound, err := request.Preview(ctx, c.dyn)
	if err != nil {
		return r, err
	}
	resource := g.resourceOf(ctx, c.core, bound.Store.APIVersion, bound.Store.Kind)
	gv, err := schema.ParseGroupVersion(bound.Store.APIVersion)
	if err != nil || resource.Name == "" {
		return r, refuse(http.StatusConflict, "The cluster does not serve you the store's kind "+bound.Store.Kind+".")
	}
	stores := c.dyn.Resource(gv.WithResource(resource.Name))
	var reader = stores.Namespace(t.Namespace).Get
	if !resource.Namespaced {
		reader = stores.Get
	}
	store, err := reader(ctx, bound.Store.Name, metav1.GetOptions{})
	if err != nil {
		return r, fmt.Errorf("the store %s %s: %w", bound.Store.Kind, bound.Store.Name, err)
	}
	if string(store.GetUID()) != bound.SubjectUID {
		return r, refuse(http.StatusConflict, "The store was replaced while the plan was read. Plan again.")
	}
	if run, err := repository.RunTime(r.plan.Run); err == nil {
		r.age = g.confirm.now().Sub(run)
	}
	r.state, err = digest(struct {
		DataSetUID        string
		DataSetGeneration int64
		StoreUID          string
		StoreGeneration   int64
		Store             api.StoreRef
		Name, Overwrites  string
		Workloads         []workloadState
	}{r.dataSetUID, r.generation, bound.SubjectUID, store.GetGeneration(), bound.Store, r.name, r.plan.Overwrites, states})
	return r, err
}

// planRecover only reads: the plan of a recover and its confirmation.
func (g *guarded) planRecover(ctx context.Context, token string, t recoverTarget) (recovery, error) {
	ctx, cancel := context.WithTimeout(ctx, guardedTimeout)
	defer cancel()
	c, err := g.caller(ctx, token)
	if err != nil {
		return recovery{}, err
	}
	r, err := g.readRecover(ctx, c, t)
	if err != nil {
		return recovery{}, err
	}
	r.Confirmation, r.Expires, err = g.confirm.issue(confirmation{binding: g.binding(c, doRecover, t.Namespace, t.DataSet, t.Point), State: r.state})
	return r, err
}

// recover does what a plan showed, once: it stops the writers and requests the Restore. It goes on when the caller's
// connection drops.
func (g *guarded) recover(ctx context.Context, token string, t recoverTarget, confirmed, reason string) (string, error) {
	if err := validReason(reason, maxRecoverReason); err != nil {
		return "", err
	}
	read, cancel := context.WithTimeout(ctx, guardedTimeout)
	defer cancel()
	c, err := g.caller(read, token)
	if err != nil {
		return "", err
	}
	bound, err := g.confirm.verify(confirmed, g.binding(c, doRecover, t.Namespace, t.DataSet, t.Point))
	if err != nil {
		return "", err
	}
	key := t.Namespace + "/" + t.DataSet
	if _, busy := g.working.LoadOrStore(key, true); busy {
		return "", refuse(http.StatusConflict, "The console works on a recover of this data set now: one at a time. recover_status says where it stands.")
	}
	defer g.working.Delete(key)
	r, err := g.readRecover(read, c, t)
	if err != nil {
		return "", err
	}
	if r.state != bound.State {
		return "", refuse(http.StatusConflict, "The data set, its store or its workloads changed since the plan. Plan again.")
	}
	if err := g.confirm.redeem(bound); err != nil {
		return "", err
	}
	write, done := context.WithTimeout(context.WithoutCancel(ctx), g.stopTimeout+guardedTimeout)
	defer done()
	request := online.PointRequest{ExpectedCluster: g.expected, Namespace: t.Namespace, DataSet: t.DataSet, Name: r.name, Point: t.Point,
		Mode: api.ModeRecover, Reason: reason, DataSetUID: r.dataSetUID, DataSetGeneration: r.generation}
	err = request.Request(write, online.RecoverRequest{Core: c.core, Dyn: c.dyn, Running: r.plan.Running, Timeout: g.stopTimeout, Console: true})
	if err != nil {
		return "", g.notRequested(t.Namespace, r.name, r.plan.Running, err)
	}
	return r.name, nil
}

// kubectl is the program with this cluster and a namespace, for the commands a person finishes by hand with.
func (g *guarded) kubectl(namespace string) string {
	return "kubectl --context " + shell.Word(g.context()) + " -n " + namespace
}

func (g *guarded) context() string {
	if g.kubeContext != "" {
		return g.kubeContext
	}
	return g.cluster
}

// notRequested says why the Restore was not requested, what became of the workloads and how to go on.
func (g *guarded) notRequested(namespace, name string, running []online.StoppedWorkload, err error) error {
	byHand := ""
	if len(running) > 0 {
		byHand = "\nTo start the stopped workloads by hand:\n" + strings.Join(online.ScaleCommands(g.kubectl(namespace), running), "\n")
	}
	var stop online.StopError
	var rejected online.RejectedError
	var unknown online.UnknownError
	code, words := answer(err)
	switch {
	case errors.As(err, &stop):
		words = "No Restore was requested: the workloads could not be stopped: " + stop.Error() + "\nWhat was stopped stays stopped. Plan again to go on." + byHand
	case errors.As(err, &rejected) && rejected.Start == nil:
		words = "The cluster refused the Restore: " + rejected.Error() + "\nThe workloads were started again."
	case errors.As(err, &rejected):
		words = "The cluster refused the Restore: " + rejected.Error() + "\nThe workloads could not be started again: " + rejected.Start.Error() + byHand
	case errors.As(err, &unknown):
		code, words = http.StatusBadGateway, "Nobody knows whether Restore "+namespace+"/"+name+" was created: "+unknown.Check.Error()+
			"\nThe workloads stay stopped while its outcome is unknown. recover_status says where it stands."+byHand
	case errors.Is(err, online.ErrNameTaken):
		code, words = http.StatusConflict, "No Restore was requested: "+err.Error()+". recover_status says where it stands."
	}
	return refuse(code, words)
}

// recoverStatus is where the recover of a data set stands.
type recoverStatus struct {
	// Restore is the newest recover's, nil without one.
	Restore *online.RecoverRun `json:"restore,omitempty"`
	// Stopped are the workloads a recover stopped that still ask for no replica, with the replicas they ran with.
	Stopped []online.StoppedWorkload `json:"stopped,omitempty"`
	// Next says what comes next.
	Next string `json:"next"`
	// ByHand are the commands that start the stopped workloads without the console.
	ByHand []string `json:"byHand,omitempty"`
	// Finishable says that finish_recover starts workloads now.
	Finishable bool `json:"finishable"`
	// start are the workloads finish_recover starts.
	start []online.StoppedWorkload
}

func (s recoverStatus) text() string {
	text := s.Next
	if len(s.ByHand) > 0 {
		text += "\nBy hand:\n" + strings.Join(s.ByHand, "\n")
	}
	return text
}

// readStatus reads where the recover of a data set stands, from the Restores and the workloads alone.
func (g *guarded) readStatus(ctx context.Context, c caller, namespace, dataSet string) (recoverStatus, error) {
	var s recoverStatus
	recovers, err := online.Recovers(ctx, c.dyn, namespace, dataSet)
	if err != nil {
		return s, err
	}
	// the newest, unless an older one still runs: the command line can request two
	if len(recovers) > 0 {
		s.Restore = &recovers[max(0, slices.IndexFunc(recovers, func(r online.RecoverRun) bool { return r.Unfinished }))]
	}
	declared, err := online.StoppedByProcedure(ctx, c.dyn, namespace, dataSet)
	if err != nil {
		return s, err
	}
	workloads, err := online.ReadWorkloads(ctx, c.core, namespace, declared)
	if err != nil {
		return s, err
	}
	var unrequested, ofLatest []online.StoppedWorkload
	for _, w := range workloads {
		if w.Replicas != 0 || w.Record == nil {
			continue
		}
		held := online.StoppedWorkload{Kind: w.Kind, Name: w.Name, Replicas: w.Record.Replicas}
		switch {
		case !slices.ContainsFunc(recovers, func(r online.RecoverRun) bool { return r.Name == w.Record.Restore }):
			unrequested = append(unrequested, held)
		case w.Record.Restore == s.Restore.Name:
			ofLatest = append(ofLatest, held)
		}
	}
	// what the newest Restore keeps as stopped and still asks for no replica, whoever stopped it
	var kept []online.StoppedWorkload
	if s.Restore != nil {
		for _, w := range s.Restore.Stopped {
			if slices.ContainsFunc(workloads, func(now online.WorkloadState) bool {
				return now.Kind == w.Kind && now.Name == w.Name && now.Replicas == 0
			}) {
				kept = append(kept, w)
			}
		}
	}
	_, working := g.working.Load(namespace + "/" + dataSet)
	run := ""
	if s.Restore != nil {
		run = "Restore " + namespace + "/" + s.Restore.Name
	}
	switch {
	case working:
		s.Next = "The console is stopping the workloads and requesting the Restore now. Look again (recover_status)."
	case s.Restore != nil && s.Restore.Unfinished:
		s.Stopped = kept
		s.Next = run + " runs: " + s.Restore.Message + "\nLook again until it ends (recover_status); once it passed, start the stopped workloads (finish_recover, or the button here)."
	case len(unrequested) > 0:
		s.Stopped = unrequested
		s.Next = workloadList(unrequested) + " stopped for a recover that has no Restore. Another console may be requesting it now; if not, to go on, plan the recover again (plan_recover, or choose a point here), or start them by hand."
	case s.Restore != nil && s.Restore.Phase != api.Succeeded && len(kept) > 0:
		s.Stopped = kept
		s.Next = run + " " + strings.ToLower(s.Restore.Phase) + ": " + s.Restore.Message + "\n" + workloadList(kept) +
			" stay stopped: the store may hold a partial restore, and nothing starts writing onto it by itself."
		if s.Restore.FinalPoint != "" {
			s.Next += "\nTo roll back to the final point taken before the overwrite, plan a recover (plan_recover) to the point " + s.Restore.FinalPoint + "."
		} else {
			s.Next += "\nNo final point was taken, so there is nothing to roll back to."
		}
	case s.Restore != nil && s.Restore.Phase == api.Succeeded && len(ofLatest) > 0:
		s.Stopped, s.start, s.Finishable = ofLatest, ofLatest, true
		s.Next = run + " passed. " + workloadList(ofLatest) + " still stopped: start them (finish_recover, or the button here)."
	case s.Restore != nil && len(kept) > 0:
		s.Stopped = kept
		s.Next = run + " passed, and " + workloadList(kept) + " stopped by no console: start them as whoever requested the recover does, or by hand."
	case s.Restore != nil:
		s.Next = run + " " + strings.ToLower(s.Restore.Phase) + ": " + s.Restore.Message + "\nNothing is pending."
	default:
		s.Next = "No recover of this data set was requested. Nothing is pending."
	}
	if len(s.Stopped) > 0 {
		s.ByHand = online.ScaleCommands(g.kubectl(namespace), s.Stopped)
	}
	return s, nil
}

// workloadList names workloads as the subject of a sentence.
func workloadList(workloads []online.StoppedWorkload) string {
	names := make([]string, len(workloads))
	for i, w := range workloads {
		names[i] = w.Kind + " " + w.Name
	}
	if len(names) == 1 {
		return names[0] + " is"
	}
	return strings.Join(names, ", ") + " are"
}

// status reads where the recover of a data set stands.
func (g *guarded) status(ctx context.Context, token, namespace, dataSet string) (recoverStatus, error) {
	if err := validTarget(namespace, dataSet, "-"); err != nil {
		return recoverStatus{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, guardedTimeout)
	defer cancel()
	c, err := g.caller(ctx, token)
	if err != nil {
		return recoverStatus{}, err
	}
	return g.readStatus(ctx, c, namespace, dataSet)
}

// finish starts the workloads this console stopped for the data set's newest recover, once it passed. A second call
// finds none left to start.
func (g *guarded) finish(ctx context.Context, token, namespace, dataSet string) (recoverStatus, []online.StoppedWorkload, error) {
	if err := validTarget(namespace, dataSet, "-"); err != nil {
		return recoverStatus{}, nil, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), guardedTimeout)
	defer cancel()
	c, err := g.caller(ctx, token)
	if err != nil {
		return recoverStatus{}, nil, err
	}
	s, err := g.readStatus(ctx, c, namespace, dataSet)
	if err != nil {
		return s, nil, err
	}
	if s.Restore == nil || s.Restore.Unfinished || s.Restore.Phase != api.Succeeded {
		return s, nil, refuse(http.StatusConflict, "Nothing to start. "+s.text())
	}
	if err := online.StartWorkloads(ctx, c.core, namespace, s.start); err != nil {
		return s, nil, fmt.Errorf("%w\nBy hand:\n%s", err, strings.Join(s.ByHand, "\n"))
	}
	return s, s.start, nil
}
