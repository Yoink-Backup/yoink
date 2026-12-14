package switchover

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/kubeapi"
)

// Where a copy of the run's record lies (SwitchoverSpec.RecordedIn), and the plan's records that writes into both.
const (
	RecordsTarget = "target"
	RecordsSource = "source"
	RecordsBoth   = "both"
)

// DefaultRecordEvery is how often a run writes its record at most while no state changes, and at least while a
// command goes on (Options.RecordEvery).
const DefaultRecordEvery = 20 * time.Second

// recordTimeout bounds one write of the record into one cluster: a cluster that does not answer delays no other copy
// and never the run.
const recordTimeout = 10 * time.Second

// Record is the run's Switchover object: its journal without outputs marked secret, which the journal never holds,
// with each step's latest attempt and allowed time, and where the run stands.
func (e *Engine) Record() *v1alpha2.Switchover {
	j := e.Journal
	r := &v1alpha2.Switchover{
		TypeMeta:   metav1.TypeMeta{APIVersion: api.Group + "/v1alpha2", Kind: "Switchover"},
		ObjectMeta: metav1.ObjectMeta{Name: j.ID},
		Spec: v1alpha2.SwitchoverSpec{
			RunID: j.ID, Mode: j.Mode, Plan: j.Plan.Name, PlanDigest: j.Plan.Digest, Source: j.Source.Cluster,
			Target: j.Target.Cluster, RunBy: e.o.Person, Outcome: j.Outcome, Points: j.Source.Points,
		},
	}
	if j.Retired {
		r.Spec.Outcome = "Retired"
	}
	started := metav1.NewTime(j.Started)
	r.Spec.Started = &started
	if j.Ended != nil {
		ended := metav1.NewTime(*j.Ended)
		r.Spec.Ended = &ended
	}
	for _, p := range j.Phases {
		pr := v1alpha2.SwitchoverPhaseRecord{Name: p.Name, State: p.State}
		if p.State != Pending && p.State != "" {
			r.Spec.Phase = p.Name
		}
		for _, s := range p.Steps {
			sr := v1alpha2.SwitchoverStepRecord{Name: s.Name, Type: s.Type, Action: s.Action, State: s.State, Error: truncate(s.Error, 4096), Attempts: len(s.Attempts)}
			for k, v := range s.Outputs {
				if sr.Outputs == nil {
					sr.Outputs = map[string]v1alpha2.StringUpTo8192{}
				}
				sr.Outputs[k] = v1alpha2.StringUpTo8192(truncate(v, 8192))
			}
			for _, c := range s.Confirmation {
				sr.Confirmations = append(sr.Confirmations, v1alpha2.SwitchoverConfirmation{Point: c.Point, By: c.By, At: metav1.NewTime(c.At)})
			}
			if n := len(s.Attempts); n > 0 {
				a := s.Attempts[n-1]
				at := metav1.NewTime(a.Started)
				sr.Started = &at
				if a.Ended != nil {
					end := metav1.NewTime(*a.Ended)
					sr.Ended = &end
				}
			}
			sr.Timeout = e.stepTimeout(p.Name, s)
			if s.State != Pending && s.State != "" {
				r.Spec.Step = p.Name + "." + s.Name
			}
			pr.Steps = append(pr.Steps, sr)
		}
		r.Spec.Phases = append(r.Spec.Phases, pr)
	}
	return r
}

// stepTimeout is how long an action step may run (its timeout, one hour when unset); nil for any other step.
func (e *Engine) stepTimeout(phase string, s StepRecord) *metav1.Duration {
	if s.Type != "action" {
		return nil
	}
	allowed := time.Hour
	for _, step := range PhaseSteps(e.o.Bundle.Plan, phase) {
		if step.Name == s.Name && step.Timeout != nil && step.Timeout.Duration > 0 {
			allowed = step.Timeout.Duration
		}
	}
	return &metav1.Duration{Duration: allowed}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// recordKey says what changed in a record when it changes: the run's outcome and where it stands, and each phase's and
// step's state, attempts and confirmations. A record whose key did not change waits for the run's interval.
func recordKey(r *v1alpha2.Switchover) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s|%s", r.Spec.Outcome, r.Spec.Phase, r.Spec.Step)
	for _, p := range r.Spec.Phases {
		fmt.Fprintf(&b, "|%s=%s", p.Name, p.State)
		for _, s := range p.Steps {
			fmt.Fprintf(&b, ",%s=%s/%d/%d", s.Name, s.State, s.Attempts, len(s.Confirmations))
		}
	}
	return b.String()
}

// recordPlaces are where the plan's records go (SwitchoverPlanSpec.Records): each place with the API binding that
// reaches it, the target before the source.
func recordPlaces(spec v1alpha2.SwitchoverPlanSpec) []recordPlace {
	var places []recordPlace
	if spec.Records != RecordsSource && spec.Target.APIBinding != "" {
		places = append(places, recordPlace{RecordsTarget, spec.Target.APIBinding})
	}
	if spec.Records != RecordsTarget && spec.Source.APIBinding != "" {
		places = append(places, recordPlace{RecordsSource, spec.Source.APIBinding})
	}
	return places
}

type recordPlace struct{ where, binding string }

// noteRecord hands the record to the writers of its places when a state changed, when the interval since the last one
// passed, or now, as a command ends. A run without a writer writes none. The writers write in the background: a cluster that does not answer or
// refuses delays nothing and never fails the run, and a place whose binding the run does not have yet is left out.
func (e *Engine) noteRecord(now bool) {
	if e.o.Records == nil || e.Journal == nil {
		return
	}
	if e.live == nil {
		e.live = newLiveRecords(e.o.Records, e.o.Err, e.o.Now, e.o.RecordEvery)
	}
	e.live.note(e.Record(), func() []recordCopy {
		var copies []recordCopy
		for _, p := range recordPlaces(e.o.Bundle.Plan.Spec) {
			keys, err := e.Keys(p.binding)
			if err != nil {
				// a target before the step that provides its binding, or a binding not given: no copy there yet
				continue
			}
			copies = append(copies, recordCopy{p, keys})
		}
		return copies
	}, now)
}

// Close writes what the run's record still waits for and stops writing it, waiting at most for the timeout, and stops
// renewing the run's leases: a command calls it when it ends.
func (e *Engine) Close(timeout time.Duration) {
	if e.beat != nil {
		e.beat.close()
	}
	if e.live != nil {
		e.live.close(timeout)
	}
}

type recordCopy struct {
	recordPlace
	keys map[string]string
}

// liveRecords writes a run's record into its places while the run goes on: each place by a writer of its own, which
// writes the latest record handed to it and drops the ones before that it had no time for.
type liveRecords struct {
	writer RecordWriter
	err    io.Writer
	now    func() time.Time
	every  time.Duration

	mu      sync.Mutex
	writers map[string]*recordWriter
	last    *v1alpha2.Switchover
	copies  []recordCopy
	key     string
	sent    time.Time
	stop    chan struct{}
	beat    sync.WaitGroup
	closed  bool
}

func newLiveRecords(w RecordWriter, err io.Writer, now func() time.Time, every time.Duration) *liveRecords {
	if every <= 0 {
		every = DefaultRecordEvery
	}
	l := &liveRecords{writer: w, err: err, now: now, every: every, writers: map[string]*recordWriter{}, stop: make(chan struct{})}
	l.beat.Go(l.heartbeat)
	return l
}

// note decides whether r goes out now, and hands it to the writers of its copies when it does.
func (l *liveRecords) note(r *v1alpha2.Switchover, copies func() []recordCopy, now bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	key, at := recordKey(r), l.now()
	if !now && key == l.key && at.Sub(l.sent) < l.every {
		return
	}
	l.last, l.copies, l.key = r, copies(), key
	l.send(at)
}

// send hands the last record, written at at, to the writer of each of its copies.
func (l *liveRecords) send(at time.Time) {
	l.sent = at
	for _, c := range l.copies {
		w := l.writers[c.where]
		if w == nil {
			w = &recordWriter{where: c.where, writer: l.writer, err: l.err, mailbox: make(chan recordJob, 1)}
			w.done.Go(w.run)
			l.writers[c.where] = w
		}
		r := l.last.DeepCopy()
		updated := metav1.NewTime(at.UTC())
		r.Spec.Updated, r.Spec.RecordedIn = &updated, c.where
		w.hand(recordJob{r, c.keys})
	}
}

// heartbeat writes the last record again while a command goes on and nothing changed for the interval, so that its
// time tells a command that runs from one that ended without a word.
func (l *liveRecords) heartbeat() {
	tick := time.NewTicker(l.every / 2)
	defer tick.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-tick.C:
		}
		l.mu.Lock()
		if at := l.now(); l.last != nil && !l.closed && at.Sub(l.sent) >= l.every {
			l.send(at)
		}
		l.mu.Unlock()
	}
}

// close stops the heartbeat and waits, at most for timeout, until every writer wrote the last record handed to it.
func (l *liveRecords) close(timeout time.Duration) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	close(l.stop)
	writers := make([]*recordWriter, 0, len(l.writers))
	for _, w := range l.writers {
		close(w.mailbox)
		writers = append(writers, w)
	}
	l.mu.Unlock()
	l.beat.Wait()
	done := make(chan struct{})
	go func() {
		for _, w := range writers {
			w.done.Wait()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		fmt.Fprintf(l.err, "the Switchover record: not every copy was written within %s\n", timeout)
	}
}

type recordJob struct {
	r    *v1alpha2.Switchover
	keys map[string]string
}

// recordWriter writes the record into one place, the latest handed to it first.
type recordWriter struct {
	where   string
	writer  RecordWriter
	err     io.Writer
	mailbox chan recordJob
	done    sync.WaitGroup
	// said is the failure the writer reported last, so that a cluster that keeps refusing is named once per cause
	said string
}

// hand puts the job into the mailbox in place of one the writer has not taken yet.
func (w *recordWriter) hand(job recordJob) {
	for {
		select {
		case w.mailbox <- job:
			return
		default:
		}
		select {
		case <-w.mailbox:
		default:
		}
	}
}

func (w *recordWriter) run() {
	for job := range w.mailbox {
		ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
		err := w.writer.Write(ctx, job.keys, job.r)
		cancel()
		switch {
		case err == nil && w.said != "":
			fmt.Fprintf(w.err, "the %s's Switchover record is written again\n", w.where)
			w.said = ""
		case err != nil && err.Error() != w.said:
			// a failed write never fails the run: the journal stays its record, and the next write tries again
			fmt.Fprintf(w.err, "the %s gets no Switchover record now: %v\n", w.where, err)
			w.said = err.Error()
		}
	}
}

// KubernetesRecords writes the record as a Switchover object through the cluster's API server.
type KubernetesRecords struct{}

// Write creates the record or replaces the run's earlier one.
func (KubernetesRecords) Write(ctx context.Context, keys map[string]string, r *v1alpha2.Switchover) error {
	cfg, err := kubeapi.RESTConfig(keys)
	if err != nil {
		return err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(raw); err != nil {
		return err
	}
	res := client.Resource(api.Switchovers)
	live, err := res.Get(ctx, r.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = res.Create(ctx, obj, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	obj.SetResourceVersion(live.GetResourceVersion())
	_, err = res.Update(ctx, obj, metav1.UpdateOptions{})
	return err
}
