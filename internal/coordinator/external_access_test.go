package coordinator

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// readsAccess lets the fake provider's procedure read one copy between listings: its access action reads the copy by
// its ID with the list credential, and copies.access maps what it read.
func readsAccess(spec map[string]any) {
	restrictedProcedure(spec)
	listsCopyACLs(spec)
	spec["actions"].(map[string]any)["access"] = []any{
		map[string]any{"exec": []any{"cli", "instance", "get", "$(copy.id)", "project=$(source.project)"}, "stdout": map[string]any{"file": "/work/instance.json"}},
		map[string]any{"exec": []any{"cli", "acl", "list", "instance-id=$(copy.id)"}, "env": map[string]any{"NAME": "$(copy.name)"}, "stdout": map[string]any{"file": "/work/acl.json"}},
	}
	spec["externalPoints"].(map[string]any)["copies"].(map[string]any)["access"] = map[string]any{"from": "instance.json", "id": "id", "name": "name",
		"public": map[string]any{"items": "endpoints", "path": "public"}, "restricted": map[string]any{"from": "acl.json", "address": "ip"}}
}

func newAccessEnv(t *testing.T) *copyRestoreEnv {
	t.Helper()
	e := newCopyRestoreEnv(t, api.ModeDrill, readsAccess)
	// a container's log by its Pod and container: a hold's line lies under the hold container, a report under the Pod
	e.lister.Logs = func(_ context.Context, _, pod, container string) (io.ReadCloser, error) {
		if log, ok := e.reports[pod+"/"+container]; ok {
			return io.NopCloser(strings.NewReader(log)), nil
		}
		return io.NopCloser(strings.NewReader(e.reports[strings.TrimSuffix(pod, "-x")])), nil
	}
	return e
}

func (e *copyRestoreEnv) accessJobs() []batch.Job {
	var out []batch.Job
	for _, job := range e.jobs() {
		if strings.HasPrefix(job.Name, "yoink-access-") {
			out = append(out, job)
		}
	}
	slices.SortFunc(out, func(a, b batch.Job) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (e *copyRestoreEnv) runningAccess() []batch.Job {
	return slices.DeleteFunc(e.accessJobs(), func(j batch.Job) bool { done, _ := jobEnded(&j); return done })
}

// accessed ends the copy's one running access Job, as the Job controller would, with the reading its report printed;
// a failed Job prints none.
func (e *copyRestoreEnv) accessed(a externalpoints.Access, ok bool) {
	e.t.Helper()
	running := e.runningAccess()
	if len(running) != 1 {
		e.t.Fatalf("%d access Jobs run: %v", len(running), e.jobNames())
	}
	job := running[0]
	raw, _ := json.Marshal(a)
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: listNamespace, Name: job.Name + "-x", Labels: map[string]string{"job-name": job.Name}}}
	if _, err := e.kube.CoreV1().Pods(listNamespace).Create(e.t.Context(), pod, metav1.CreateOptions{}); err != nil {
		e.t.Fatal(err)
	}
	at := metav1.NewTime(e.now)
	condition := batch.JobComplete
	if !ok {
		condition = batch.JobFailed
	}
	job.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue, LastTransitionTime: at}}
	if ok {
		job.Status.CompletionTime = &at
		e.reports[job.Name] = "yoink-access " + string(raw) + "\n"
	}
	if _, err := e.kube.BatchV1().Jobs(listNamespace).UpdateStatus(e.t.Context(), &job, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
}

var (
	readRestricted = externalpoints.Access{ID: "copy-1", Name: restoreCopy, Known: true, Public: true, Restricted: true}
	readOpen       = externalpoints.Access{ID: "copy-1", Name: restoreCopy, Known: true, Public: true}
)

// holds starts the restore Pod's hold after its restore step n, whose log names the copy, as the hold program does.
func (e *copyRestoreEnv) holds(n string, id string) {
	e.t.Helper()
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: listNamespace, Name: shortName(restoreUID, "x-restore") + "-p",
		Labels: map[string]string{api.Key(labelExternalRestore): "database-snapshots", api.Key("run"): restoreUID, api.Key("component"): "external-restore"}},
		Status: core.PodStatus{Phase: core.PodPending, InitContainerStatuses: []core.ContainerStatus{
			{Name: "restore-" + n, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
			{Name: "hold-" + n, State: core.ContainerState{Running: &core.ContainerStateRunning{StartedAt: metav1.NewTime(e.now)}}},
		}}}
	if _, err := e.kube.CoreV1().Pods(listNamespace).Create(e.t.Context(), pod, metav1.CreateOptions{}); err != nil {
		e.t.Fatal(err)
	}
	raw, _ := json.Marshal(externalpoints.HoldCopy{ID: id, Name: restoreCopy})
	e.reports[pod.Name+"/hold-"+n] = "yoink-hold " + string(raw) + "\n"
}

// A copy the listing showed open, then the coordinator's own reading of it restricted, is not ended: the stretch ends
// with the reading, which the judgement records first, 37 seconds after it opened.
func TestAnAccessReadingThatShowsTheCopyRestrictedEndsItsStretch(t *testing.T) {
	e := newAccessEnv(t)
	opened := e.watchedOpen()
	e.now = opened.Add(37 * time.Second)
	e.accessed(readRestricted, true)
	e.now = opened.Add(61 * time.Second)
	if st := e.move(); stepState(st, "restore") != api.Running || st.External.ExposedRelease != "" {
		t.Fatalf("a copy read restricted: %+v %+v", st.Steps, st.External)
	}
	if open := e.openCopies(); len(open) != 1 || open[0].ObservedExposedSince != "" || open[0].ObservedExposedSeconds != 37 {
		t.Fatalf("the observation: %+v", open)
	}
}

// Readings that still show the copy open keep the stretch open, and so do readings that tell nothing of it: a failed
// access Job, and a report of another copy. The coordinator ends the restore once the stretch is longer than the
// policy allows, and not before.
func TestAccessReadingsOpenOrUnknownEndTheRestoreAfterAMinute(t *testing.T) {
	for name, read := range map[string]func(e *copyRestoreEnv){
		"open":         func(e *copyRestoreEnv) { e.accessed(readOpen, true) },
		"a failed Job": func(e *copyRestoreEnv) { e.accessed(externalpoints.Access{}, false) },
		"another copy": func(e *copyRestoreEnv) {
			e.accessed(externalpoints.Access{ID: "copy-2", Name: restoreCopy, Known: true, Public: true, Restricted: true}, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAccessEnv(t)
			opened := e.watchedOpen()
			for at := 12 * time.Second; at <= 59*time.Second; at += 12 * time.Second {
				e.now = opened.Add(at)
				if len(e.runningAccess()) == 1 {
					read(e)
				}
				e.pass()
			}
			e.now = opened.Add(59 * time.Second)
			if st := e.move(); stepState(st, "restore") != api.Running || st.External.ExposedRelease != "" {
				t.Fatalf("within the minute: %+v %+v", st.Steps, st.External)
			}
			if open := e.openCopies(); len(open) != 1 || open[0].ObservedExposedSince != stamp(opened) {
				t.Fatalf("the observation: %+v", open)
			}
			e.now = opened.Add(61 * time.Second)
			if st := e.move(); st.External.ExposedRelease == "" || st.Conditions[0].Reason != "TargetNotIsolated" {
				t.Fatalf("past the minute: %+v %+v", st.Steps, st.External)
			}
		})
	}
}

// While a copy's stretch is open, the coordinator reads it every 10 seconds, never with two readings at once, and
// stops once a reading shows it restricted.
func TestAccessReadingsComeEveryTenSecondsUntilTheCopyReadsRestricted(t *testing.T) {
	e := newAccessEnv(t)
	e.restricts()
	e.move()
	e.listed()
	e.move()
	e.pass()
	e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true})
	opened := e.now
	e.pass()
	if n := len(e.accessJobs()); n != 1 {
		t.Fatalf("%d access Jobs once the stretch opened: %v", n, e.jobNames())
	}
	e.now = opened.Add(10 * time.Second)
	e.pass()
	if n := len(e.accessJobs()); n != 1 {
		t.Fatalf("%d access Jobs while one runs", n)
	}
	e.now = opened.Add(12 * time.Second)
	e.accessed(readOpen, true)
	e.pass()
	if n, running := len(e.accessJobs()), len(e.runningAccess()); n != 2 || running != 1 {
		t.Fatalf("%d access Jobs, %d running, once the first ended past its slot", n, running)
	}
	e.now = opened.Add(15 * time.Second)
	e.accessed(readOpen, true)
	e.pass()
	if n := len(e.accessJobs()); n != 2 {
		t.Fatalf("%d access Jobs within one slot", n)
	}
	e.now = opened.Add(20 * time.Second)
	e.pass()
	if n := len(e.accessJobs()); n != 3 {
		t.Fatalf("%d access Jobs in the next slot", n)
	}
	e.now = opened.Add(25 * time.Second)
	e.accessed(readRestricted, true)
	e.pass()
	for _, at := range []time.Duration{30, 40, 50} {
		e.now = opened.Add(at * time.Second)
		e.pass()
	}
	if n, running := len(e.accessJobs()), len(e.runningAccess()); n != 3 || running != 0 {
		t.Fatalf("%d access Jobs, %d running, after the copy read restricted", n, running)
	}
	if open := e.openCopies(); len(open) != 1 || open[0].ObservedExposedSince != "" || open[0].ObservedExposedSeconds != 25 {
		t.Fatalf("the observation: %+v", open)
	}
}

// An access Job runs the access steps with the policy's list credential, never the restore credential, and reads
// the copy by its ID and name and the policy's source alone; its report reads the copy it was started for.
func TestAnAccessJobReadsTheCopyWithTheListCredential(t *testing.T) {
	e := newAccessEnv(t)
	e.watchedOpen()
	jobs := e.accessJobs()
	if len(jobs) != 1 {
		t.Fatalf("%d access Jobs", len(jobs))
	}
	job := &jobs[0]
	if credentialOf(job) != "provider-lister" || job.Labels[LabelExternalPolicy] != "" || job.Labels[LabelExternalAccess] != "database-snapshots" ||
		job.Spec.Template.Spec.ServiceAccountName != ListServiceAccount || *job.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Fatalf("the access Job: %s %v", credentialOf(job), job.Labels)
	}
	steps := plans(t, job)
	if len(steps) != 2 || strings.Join(steps[0].Exec, " ") != "cli instance get copy-1 project=project-1" || steps[1].Env["NAME"] != restoreCopy {
		t.Fatalf("the steps: %+v", steps)
	}
	report := job.Spec.Template.Spec.Containers[0]
	var plan externalpoints.AccessPlan
	if err := json.Unmarshal([]byte(report.Env[0].Value), &plan); err != nil || report.Args[0] != "external-access-report" || len(report.EnvFrom) != 0 ||
		plan.CopyID != "copy-1" || plan.CopyName != restoreCopy || plan.Access.From != "instance.json" || len(plan.Access.AllowedAddresses) != 2 {
		t.Fatalf("the report: %v %+v %v", report.Args, plan, err)
	}
}

// An access step that names a run secret or the point never runs: it would read what no access is given.
func TestAnAccessStepThatNamesARunSecretOrThePointNeverRuns(t *testing.T) {
	for name, arg := range map[string]string{"a run secret": "$(run.password)", "the point": "$(point.id)"} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
				readsAccess(spec)
				step := spec["actions"].(map[string]any)["access"].([]any)[0].(map[string]any)
				step["exec"] = append(step["exec"].([]any), arg)
			})
			e.restricts()
			e.move()
			e.listed()
			e.move()
			e.pass()
			e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true})
			_ = e.lister.Pass(t.Context())
			if n := len(e.accessJobs()); n != 0 {
				t.Fatalf("%d access Jobs", n)
			}
		})
	}
}

// A restore that holds after a step that restricted the copy starts the coordinator's own reading of the copy at
// once, beside a reading that already ended; one that shows the copy restricted, recorded before the restore goes on,
// ends the stretch.
func TestAHoldStartsAnAccessReadingAtOnce(t *testing.T) {
	e := newAccessEnv(t)
	opened := e.watchedOpen()
	e.now = opened.Add(8 * time.Second)
	e.accessed(externalpoints.Access{}, false)
	e.now = opened.Add(9 * time.Second)
	e.holds("4", "copy-1")
	e.pass()
	running := e.runningAccess()
	if len(running) != 1 || !strings.Contains(running[0].Name, "-hold-4") {
		t.Fatalf("the access Jobs once the restore holds: %v", e.jobNames())
	}
	if steps := plans(t, &running[0]); strings.Join(steps[0].Exec, " ") != "cli instance get copy-1 project=project-1" {
		t.Fatalf("the hold's reading: %+v", steps)
	}
	// one reading per hold
	e.now = opened.Add(10 * time.Second)
	e.pass()
	if n := len(e.accessJobs()); n != 2 {
		t.Fatalf("%d access Jobs during the hold", n)
	}
	e.now = opened.Add(14 * time.Second)
	e.accessed(readRestricted, true)
	e.now = opened.Add(61 * time.Second)
	if st := e.move(); stepState(st, "restore") != api.Running || st.External.ExposedRelease != "" {
		t.Fatalf("a copy the hold's reading showed restricted: %+v %+v", st.Steps, st.External)
	}
	if open := e.openCopies(); len(open) != 1 || open[0].ObservedExposedSince != "" || open[0].ObservedExposedSeconds != 14 {
		t.Fatalf("the observation: %+v", open)
	}
}

// A hold is read without waiting for the lister's pass: ReadHolds, which the coordinator runs every few seconds beside
// its long passes, starts the hold's reading, and the pass that follows starts no second one for the same hold. A
// pass that runs longer than the hold missed it before (stg, 2026-12-07: passes of about two minutes read 4 of 17
// holds of 30 seconds).
func TestAHoldIsReadBetweenPasses(t *testing.T) {
	e := newAccessEnv(t)
	opened := e.watchedOpen()
	e.now = opened.Add(8 * time.Second)
	e.accessed(externalpoints.Access{}, false)
	e.now = opened.Add(9 * time.Second)
	e.holds("4", "copy-1")
	if err := e.lister.ReadHolds(t.Context()); err != nil {
		t.Fatal(err)
	}
	running := e.runningAccess()
	if len(running) != 1 || !strings.Contains(running[0].Name, "-hold-4") {
		t.Fatalf("the access Jobs once the restore holds: %v", e.jobNames())
	}
	if err := e.lister.ReadHolds(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if n := len(e.accessJobs()); n != 2 {
		t.Fatalf("%d access Jobs beside the ended one, for one hold: %v", n, e.jobNames())
	}
	e.now = opened.Add(14 * time.Second)
	e.accessed(readRestricted, true)
	e.now = opened.Add(61 * time.Second)
	if st := e.move(); stepState(st, "restore") != api.Running || st.External.ExposedRelease != "" {
		t.Fatalf("a copy the hold's reading showed restricted: %+v %+v", st.Steps, st.External)
	}
}

// A hold of a policy whose copies are not watched, or a policy without an access action, starts no reading.
func TestReadHoldsReadsOnlyWhatThePassWould(t *testing.T) {
	e := newAccessEnv(t)
	e.restricts()
	e.move()
	e.listed()
	e.move()
	// no copy is open yet in the ledger's data set status: nothing is watched
	e.holds("4", "copy-1")
	if err := e.lister.ReadHolds(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.pass()
	want := len(e.accessJobs())
	if err := e.lister.ReadHolds(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(e.accessJobs()); n != want {
		t.Fatalf("ReadHolds started %d access Jobs where the pass started %d: %v", n, want, e.jobNames())
	}
}

// A hold's reading that shows the copy open ends nothing early: the coordinator ends the restore once the stretch is
// longer than the policy allows. A hold that names another copy's name starts no reading.
func TestAHoldsOpenReadingEndsTheRestoreAfterAMinute(t *testing.T) {
	e := newAccessEnv(t)
	opened := e.watchedOpen()
	e.now = opened.Add(8 * time.Second)
	e.accessed(readOpen, true)
	e.now = opened.Add(9 * time.Second)
	e.holds("4", "copy-1")
	e.pass()
	e.now = opened.Add(14 * time.Second)
	e.accessed(readOpen, true)
	e.now = opened.Add(59 * time.Second)
	if st := e.move(); stepState(st, "restore") != api.Running || st.External.ExposedRelease != "" {
		t.Fatalf("within the minute: %+v %+v", st.Steps, st.External)
	}
	e.now = opened.Add(61 * time.Second)
	if st := e.move(); st.External.ExposedRelease == "" {
		t.Fatalf("past the minute: %+v %+v", st.Steps, st.External)
	}
}

// A hold whose line names no copy under the restore's name starts no reading of anything.
func TestAHoldThatNamesAnotherCopyStartsNoReading(t *testing.T) {
	e := newAccessEnv(t)
	e.restricts()
	e.move()
	e.listed()
	e.move()
	e.holds("4", "copy-1")
	raw, _ := json.Marshal(externalpoints.HoldCopy{ID: "live-1", Name: "orders"})
	e.reports[shortName(restoreUID, "x-restore")+"-p/hold-4"] = "yoink-hold " + string(raw) + "\n"
	e.pass()
	if n := len(e.accessJobs()); n != 0 {
		t.Fatalf("%d access Jobs for a hold naming another object", n)
	}
}
