package coordinator

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"

	batch "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The coordinator's own reading of one copy between listings (the procedure's access action): while the listing or
// an earlier reading has shown a copy exposed or could not tell, an access Job reads it every accessEvery, and a
// restore that holds after a step that restricted its copy gets one at once. Each reading is recorded in the copy's
// entry of the ledger, as a listing is, before the coordinator judges the copy's exposure.

var (
	// LabelExternalAccess names, on an access Job, the ExternalPointPolicy whose procedure's access action it runs. It
	// is never LabelExternalPolicy, which marks the Jobs whose report is a listing.
	LabelExternalAccess = api.Key("external-access")
	// labelExternalCopy names, on an access Job, the copy it reads.
	labelExternalCopy = api.Key("external-copy")
	// annotationAccessDataSet, annotationAccessCopyID: the data set whose ledger holds the copy (namespace/name), and
	// the copy's ID the Job reads.
	annotationAccessDataSet = api.Key("data-set")
	annotationAccessCopyID  = api.Key("copy-id")
)

const (
	// accessEvery is how often a copy whose stretch is open is read.
	accessEvery = 10 * time.Second
	// holdContainer starts the name of a restore Pod's container that holds after a step restricting the copy:
	// hold-<n> after restore-<n>.
	holdContainer = "hold-"
	// accessReportContainer is an access Job's last container, whose log is the reading.
	accessReportContainer = listReportContainer
)

// accessJobName names an access Job of one copy: a digest of the policy's and the copy's name, since a Pod's name is
// a DNS label, and what it is for (a slot of the re-reads, or a restore's hold).
func accessJobName(policy, copyName, what string) string {
	return fmt.Sprintf("yoink-access-%x", sha256.Sum256([]byte(policy+"/"+copyName)))[:24] + "-" + what
}

// reads reports whether the policy's procedure reads one copy with an access action.
func reads(proc listProcedure) bool {
	return len(proc.Actions.Access) > 0 && proc.ExternalPoints != nil && proc.ExternalPoints.Copies != nil && proc.ExternalPoints.Copies.Access != nil
}

// accessJobs are the policy's access Jobs.
func (l *Lister) accessJobs(ctx context.Context, policy string) ([]batch.Job, error) {
	jobs, err := l.Kube.BatchV1().Jobs(l.Namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelExternalAccess + "=" + policy})
	if err != nil {
		return nil, err
	}
	return jobs.Items, nil
}

// copyReads is what one policy's access Jobs are started from: its procedure, the copies not dealt with by their
// name with their data set, and which copies a reading runs for.
type copyReads struct {
	proc    listProcedure
	copies  map[string]readCopy
	running map[string]bool
}

// readCopy is a copy not dealt with, with the data set whose ledger holds it.
type readCopy struct {
	ExternalCopy
	dataSet string
}

// copyReadsOf reads what the policy's access Jobs start from; ok is false for a policy whose procedure reads no copy.
func (l *Lister) copyReadsOf(ctx context.Context, policy *unstructured.Unstructured, spec listPolicy) (copyReads, bool, error) {
	proc, err := l.procedure(ctx, spec)
	if err != nil || !reads(proc) {
		return copyReads{}, false, nil // the listing's own pass says why a procedure cannot be read
	}
	jobs, err := l.accessJobs(ctx, policy.GetName())
	if err != nil {
		return copyReads{}, false, err
	}
	r := copyReads{proc: proc, copies: map[string]readCopy{}, running: map[string]bool{}}
	for i := range jobs {
		if done, _ := jobEnded(&jobs[i]); !done {
			r.running[jobs[i].Labels[labelExternalCopy]] = true
		}
	}
	sets, err := l.dataSets(ctx, policy.GetName())
	if err != nil {
		return copyReads{}, false, err
	}
	for i := range sets {
		ds := &sets[i]
		if open, _, _ := unstructured.NestedSlice(ds.Object, "status", "external", "openCopies"); len(open) == 0 {
			continue
		}
		ledger, err := ExternalCopies(ctx, l.Kube, l.Journal, ds.GetNamespace(), ds.GetName())
		if err != nil {
			return copyReads{}, false, err
		}
		for _, c := range ledger {
			if c.ConfirmedGone == "" {
				r.copies[c.CopyName] = readCopy{c, ds.GetNamespace() + "/" + ds.GetName()}
			}
		}
	}
	return r, true, nil
}

// startRead starts one access Job of a copy, named for what it is for, and records it as running.
func (l *Lister) startRead(ctx context.Context, policy *unstructured.Unstructured, spec listPolicy, r copyReads, c readCopy, id, what string) error {
	job, files, err := l.accessJob(ctx, policy, spec, r.proc, accessJobName(policy.GetName(), c.CopyName, what), c.dataSet, id, c.CopyName)
	if err == nil {
		_, err = l.start(ctx, job, files)
	}
	if err != nil {
		return fmt.Errorf("the access Job of %s: %w", c.CopyName, err)
	}
	r.running[c.CopyName] = true
	return nil
}

// readCopies starts the policy's access Jobs that are due: one at once for each restore that holds after a step that
// restricted its copy, and one per accessEvery for each copy whose stretch is open. A copy never has two at once.
func (l *Lister) readCopies(ctx context.Context, policy *unstructured.Unstructured, spec listPolicy) error {
	l.reading.Lock()
	defer l.reading.Unlock()
	r, ok, err := l.copyReadsOf(ctx, policy, spec)
	if err != nil || !ok {
		return err
	}
	errs := []error{l.readHolds(ctx, policy, spec, r)}
	// the re-reads of each copy whose stretch is open, one per slot
	slot := strings.ToLower(l.Now().UTC().Truncate(accessEvery).Format("20060102t150405z"))
	for _, name := range slices.Sorted(maps.Keys(r.copies)) {
		c := r.copies[name]
		id := cmp.Or(c.ID, c.ObservedID)
		if c.ObservedExposedSince == "" || id == "" || r.running[name] {
			continue
		}
		errs = append(errs, l.startRead(ctx, policy, spec, r, c, id, slot))
	}
	return errors.Join(errs...)
}

// ReadHolds starts, for every policy whose copies the listing watches, the reading of each restore that holds after a
// step that restricted its copy. The coordinator runs it every few seconds beside its passes, since a pass can take
// longer than a hold lasts (restrictHold); the pass starts the same readings, and neither starts one twice.
func (l *Lister) ReadHolds(ctx context.Context) error {
	policies, err := l.Platform.Resource(Policies).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list ExternalPointPolicies: %w", err)
	}
	l.reading.Lock()
	defer l.reading.Unlock()
	var errs []error
	for i := range policies.Items {
		policy := &policies.Items[i]
		var spec listPolicy
		if err := api.Decode(policy.Object, &spec, "spec"); err != nil {
			continue // the policy's own pass reports it
		}
		watching, err := l.watching(ctx, policy, spec)
		if err != nil || !watching {
			errs = append(errs, err)
			continue
		}
		r, ok, err := l.copyReadsOf(ctx, policy, spec)
		if err != nil || !ok {
			errs = append(errs, err)
			continue
		}
		if err := l.readHolds(ctx, policy, spec, r); err != nil {
			errs = append(errs, fmt.Errorf("ExternalPointPolicy %s: %w", policy.GetName(), err))
		}
	}
	return errors.Join(errs...)
}

// readHolds starts one reading for each of the policy's restores that holds after a step that restricted its copy,
// while the copy is stable at its maker's: once per hold, and never beside a reading of the copy that runs.
func (l *Lister) readHolds(ctx context.Context, policy *unstructured.Unstructured, spec listPolicy, r copyReads) error {
	holds, err := l.holds(ctx, policy.GetName())
	if err != nil {
		return err
	}
	var errs []error
	for _, h := range holds {
		c, ok := r.copies[h.copy.Name]
		if !ok || r.running[c.CopyName] || (cmp.Or(c.ID, c.ObservedID) != "" && cmp.Or(c.ID, c.ObservedID) != h.copy.ID) {
			continue
		}
		name := accessJobName(policy.GetName(), c.CopyName, "hold-"+h.step)
		if _, err := l.Kube.BatchV1().Jobs(l.Namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
			continue // read for this hold already
		} else if !apierrors.IsNotFound(err) {
			return err
		}
		errs = append(errs, l.startRead(ctx, policy, spec, r, c, h.copy.ID, "hold-"+h.step))
	}
	return errors.Join(errs...)
}

// hold is a restore Pod's hold that runs, with the copy its line names.
type hold struct {
	step string
	copy externalpoints.HoldCopy
}

// holds are the policy's restore Pods that hold after a step that restricted their copy, each with the copy its
// hold's line names under the copy's name the coordinator gave it; a hold whose line names no such copy is none.
func (l *Lister) holds(ctx context.Context, policy string) ([]hold, error) {
	pods, err := l.Kube.CoreV1().Pods(l.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: api.Key(labelExternalRestore) + "=" + policy + "," + api.Key("component") + "=external-restore"})
	if err != nil {
		return nil, err
	}
	var out []hold
	for i := range pods.Items {
		pod := &pods.Items[i]
		uid := pod.Labels[api.Key("run")]
		if uid == "" || pod.DeletionTimestamp != nil {
			continue
		}
		for _, s := range pod.Status.InitContainerStatuses {
			step, ok := strings.CutPrefix(s.Name, holdContainer)
			if !ok || s.State.Running == nil {
				continue
			}
			c, ok, err := l.holdCopy(ctx, pod.Name, s.Name, externalpoints.CopyName(uid))
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, hold{step: step, copy: c})
			}
		}
	}
	return out, nil
}

func (l *Lister) holdCopy(ctx context.Context, pod, container, copyName string) (externalpoints.HoldCopy, bool, error) {
	log, err := l.log(ctx, pod, container)
	if err != nil {
		return externalpoints.HoldCopy{}, false, nil // a hold whose log cannot be read yet is read at the next pass
	}
	defer log.Close()
	c, ok := externalpoints.ReadHold(io.LimitReader(log, maxListReport), copyName)
	return c, ok, nil
}

// accessJob is the Job that reads one copy with the procedure's access action: its steps with the policy's list
// credential and the copy's ID and name and the policy's source alone, and a report of what they read.
func (l *Lister) accessJob(ctx context.Context, policy *unstructured.Unstructured, spec listPolicy, proc listProcedure, name, dataSet, copyID, copyName string) (*batch.Job, map[string]string, error) {
	credential := ""
	if c := spec.Credentials; c != nil {
		credential = c.SecretRef.Name
	}
	scalars := sourceScalars(spec.Source)
	scalars["copy.id"], scalars["copy.name"] = copyID, copyName
	mapping := *proc.ExternalPoints.Copies.Access
	mapping.AllowedAddresses = allowedAddresses(spec)
	job, files, err := l.job(ctx, externalJob{
		Name: name, Labels: map[string]string{LabelExternalAccess: policy.GetName(), labelExternalCopy: copyName, api.Key("component"): "access"},
		Action: externalpoints.ActionAccess, Steps: proc.Actions.Access, Runtime: proc.RuntimeRef, Credential: credential, Command: "list-step",
		Plan: func(i int, step externalStep) (any, error) {
			plan := externalpoints.StepPlan{Stdout: step.Stdout.File, Env: map[string]string{}}
			for _, arg := range step.Exec {
				v, err := expandScalars(arg, externalpoints.ActionAccess, scalars)
				if err != nil {
					return nil, err
				}
				plan.Exec = append(plan.Exec, v)
			}
			for k, value := range step.Env {
				v, err := expandScalars(value, externalpoints.ActionAccess, scalars)
				if err != nil {
					return nil, err
				}
				plan.Env[k] = v
			}
			return plan, nil
		},
		ReportCommand: "external-access-report", Report: externalpoints.AccessPlan{Access: mapping, CopyID: copyID, CopyName: copyName},
	})
	if err != nil {
		return nil, nil, err
	}
	job.Annotations = map[string]string{annotationAccessDataSet: dataSet, annotationAccessCopyID: copyID}
	return job, files, nil
}

// recordAccess records an access Job that ended: its reading, or an unknown one for a Job that failed or left none,
// in the copy's entry of the ledger, and marks the Job as recorded.
func (l *Lister) recordAccess(ctx context.Context, job *batch.Job, ok bool) error {
	copyID, copyName := job.Annotations[annotationAccessCopyID], job.Labels[labelExternalCopy]
	a := externalpoints.Access{ID: copyID, Name: copyName, Unknown: "the access Job failed"}
	if ok {
		pods, err := l.Kube.CoreV1().Pods(l.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job.Name})
		if err != nil {
			return err
		}
		a.Unknown = "the access Job's Pod is gone before its reading was read"
		if len(pods.Items) > 0 {
			log, err := l.log(ctx, pods.Items[0].Name, accessReportContainer)
			if err != nil {
				return err
			}
			a = externalpoints.ReadAccessReport(io.LimitReader(log, maxListReport), copyID, copyName)
			log.Close()
		}
	}
	if namespace, dataSet, found := strings.Cut(job.Annotations[annotationAccessDataSet], "/"); found {
		if err := observeAccess(ctx, l, namespace, dataSet, a, ended(job)); err != nil {
			return err
		}
	}
	copy := job.DeepCopy()
	if copy.Annotations == nil {
		copy.Annotations = map[string]string{}
	}
	copy.Annotations[annotationListRecorded] = stamp(l.Now())
	_, err := l.Kube.BatchV1().Jobs(l.Namespace).Update(ctx, copy, metav1.UpdateOptions{})
	return err
}

// observeAccess records in a data set's ledger what a reading at time at showed of one copy. A reading that shows the
// copy restricted or private ends its open stretch at that time; one that shows it exposed, or tells nothing of it,
// opens one if none is open and never ends one. A reading older than the open stretch changes nothing of it.
func observeAccess(ctx context.Context, l *Lister, namespace, dataSet string, a externalpoints.Access, at time.Time) error {
	return changeCopies(ctx, l.Kube, l.Platform, l.Journal, namespace, dataSet, func(copies []ExternalCopy) []ExternalCopy {
		for i := range copies {
			c := &copies[i]
			if c.ConfirmedGone != "" || c.CopyName != a.Name {
				continue
			}
			c.Accessed, c.AccessUnknown = stamp(at), clip(a.Unknown)
			since, err := time.Parse(time.RFC3339, c.ObservedExposedSince)
			switch {
			case a.Exposed() && c.ObservedExposedSince == "":
				c.ObservedExposedSince = stamp(at)
			case !a.Exposed() && err == nil && !at.Before(since):
				c.ObservedExposedSeconds += int64(at.Sub(since) / time.Second)
				c.ObservedExposedSince = ""
			}
		}
		return copies
	})
}

// endedJob is a Job of the policy's that ended and is not recorded yet: a listing, or an access Job's reading.
type endedJob struct {
	job        *batch.Job
	ok, access bool
}

// endedAccess are the policy's access Jobs that ended and are not recorded yet.
func (l *Lister) endedAccess(ctx context.Context, policy string) ([]endedJob, error) {
	jobs, err := l.accessJobs(ctx, policy)
	if err != nil {
		return nil, err
	}
	var out []endedJob
	for i := range jobs {
		job := &jobs[i]
		if done, ok := jobEnded(job); done && job.Annotations[annotationListRecorded] == "" {
			out = append(out, endedJob{job: job, ok: ok, access: true})
		}
	}
	return out, nil
}

// byEnd orders ended Jobs by when they ended, then by when they were made: a listing and a reading are recorded in
// the order of what they observed.
func byEnd(a, b endedJob) int {
	return cmp.Or(ended(a.job).Compare(ended(b.job)), a.job.CreationTimestamp.Compare(b.job.CreationTimestamp.Time))
}
