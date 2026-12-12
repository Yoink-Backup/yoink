package coordinator

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/dispatch"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The longest reason and message of an attempt its CRD field takes, in bytes: Kubernetes' own are far shorter.
const (
	maxAttemptReason  = 1024
	maxAttemptMessage = 4096
)

// fit cuts s to at most limit bytes of whole characters, marking the cut.
func fit(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const mark = "…"
	cut := limit - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}

// startingReasons are the reasons of a container that waits only because its Pod is still starting: no news.
var startingReasons = []string{"", "PodInitializing", "ContainerCreating"}

// attemptOf is what a step's Pod says of its run: the node, its start, and the container that ended it or keeps it
// waiting, its reason and message cut to their fields.
func attemptOf(pod core.Pod) api.Attempt {
	a := podAttempt(pod)
	a.Reason, a.Message = fit(a.Reason, maxAttemptReason), fit(a.Message, maxAttemptMessage)
	return a
}

// podAttempt reads the attempt off the Pod. A failed init container ends the Pod before the step's own container runs,
// so it comes first.
func podAttempt(pod core.Pod) api.Attempt {
	a := api.Attempt{Pod: pod.Name, Node: pod.Spec.NodeName}
	if pod.Status.StartTime != nil {
		a.StartedAt = pod.Status.StartTime.DeepCopy()
	}
	statuses := append(slices.Clone(pod.Status.InitContainerStatuses), pod.Status.ContainerStatuses...)
	ended := func(s core.ContainerStatus) bool {
		t := s.State.Terminated
		return t != nil && (t.ExitCode != 0 || slices.ContainsFunc(pod.Status.ContainerStatuses, func(c core.ContainerStatus) bool { return c.Name == s.Name }))
	}
	if i := slices.IndexFunc(statuses, ended); i >= 0 {
		t := statuses[i].State.Terminated
		finished, exit := t.FinishedAt, t.ExitCode
		a.Container, a.ExitCode, a.Signal, a.Reason = statuses[i].Name, &exit, t.Signal, t.Reason
		// a failed platform container's termination message is its log's tail (FallbackToLogsOnError): its last line
		// says why it failed. A step's own message is its report, never its attempt's.
		if exit != 0 && dispatch.PlatformContainer(a.Container) {
			a.Message = failureLine(t.Message)
		}
		if !finished.IsZero() {
			a.FinishedAt = &finished
		}
		return a
	}
	if i := slices.IndexFunc(statuses, func(s core.ContainerStatus) bool {
		return s.State.Waiting != nil && !slices.Contains(startingReasons, s.State.Waiting.Reason)
	}); i >= 0 {
		a.Container, a.Reason, a.Message = statuses[i].Name, statuses[i].State.Waiting.Reason, statuses[i].State.Waiting.Message
		return a
	}
	if pod.Status.Phase == core.PodFailed {
		a.Reason, a.Message = pod.Status.Reason, pod.Status.Message
	}
	// a Pod the scheduler found no node for says why it waits
	if why, waits := unschedulable(&pod); pod.Spec.NodeName == "" && waits {
		a.Reason, a.Message = core.PodReasonUnschedulable, why
	}
	return a
}

// stepAttemptOf is what a group's Pod says of one step's run, the step's container: its start, end, exit code and
// reason once it ran or while it runs, else why the Pod keeps it from running (an earlier container failed or waits),
// as attemptOf says it. A step's report, its termination message, is its result and never its attempt's message.
func stepAttemptOf(pod core.Pod, container string) api.Attempt {
	a := podAttempt(pod)
	for _, s := range append(slices.Clone(pod.Status.InitContainerStatuses), pod.Status.ContainerStatuses...) {
		if s.Name != container {
			continue
		}
		switch st := s.State; {
		case st.Terminated != nil:
			t := st.Terminated
			exit := t.ExitCode
			a.Container, a.ExitCode, a.Signal, a.Reason, a.Message, a.FinishedAt = container, &exit, t.Signal, t.Reason, "", nil
			if !t.StartedAt.IsZero() {
				a.StartedAt = t.StartedAt.DeepCopy()
			}
			if !t.FinishedAt.IsZero() {
				a.FinishedAt = t.FinishedAt.DeepCopy()
			}
		case st.Running != nil:
			a.Container, a.ExitCode, a.Signal, a.Reason, a.Message, a.FinishedAt = container, nil, 0, "", "", nil
			a.StartedAt = st.Running.StartedAt.DeepCopy()
		case st.Waiting != nil && !slices.Contains(startingReasons, st.Waiting.Reason):
			a.Container, a.ExitCode, a.Signal, a.Reason, a.Message, a.FinishedAt = container, nil, 0, st.Waiting.Reason, st.Waiting.Message, nil
		}
	}
	a.Reason, a.Message = fit(a.Reason, maxAttemptReason), fit(a.Message, maxAttemptMessage)
	return a
}

// mergeAttempts brings a step's recorded attempts up to date with its Pods: a Pod's attempt is replaced by what it
// says now, the attempt of a Pod that is gone stays as it was last seen, and a new Pod's attempt is added. The
// attempts are in the order they started, those not started yet last, and only the newest MaxAttempts stay, so a pass
// over the same Pods gives the same attempts.
func mergeAttempts(prior []api.Attempt, pods []core.Pod) []api.Attempt {
	return mergeAttemptsBy(prior, pods, attemptOf)
}

// mergeStepAttempts is mergeAttempts for one step of a group's Pods: each attempt as its own container saw it.
func mergeStepAttempts(prior []api.Attempt, pods []core.Pod, container string) []api.Attempt {
	return mergeAttemptsBy(prior, pods, func(p core.Pod) api.Attempt { return stepAttemptOf(p, container) })
}

func mergeAttemptsBy(prior []api.Attempt, pods []core.Pod, attempt func(core.Pod) api.Attempt) []api.Attempt {
	out := slices.Clone(prior)
	for _, p := range pods {
		a := attempt(p)
		if i := slices.IndexFunc(out, func(x api.Attempt) bool { return x.Pod == p.Name }); i >= 0 {
			out[i] = a
		} else {
			out = append(out, a)
		}
	}
	slices.SortStableFunc(out, func(a, b api.Attempt) int {
		switch {
		case a.StartedAt == nil && b.StartedAt == nil:
			return cmp.Compare(a.Pod, b.Pod)
		case a.StartedAt == nil:
			return 1
		case b.StartedAt == nil:
			return -1
		}
		return cmp.Or(a.StartedAt.Compare(b.StartedAt.Time), cmp.Compare(a.Pod, b.Pod))
	})
	if len(out) > api.MaxAttempts {
		out = out[len(out)-api.MaxAttempts:]
	}
	return out
}

// endAttempts ends the attempts a failed Job left open: past its deadline the Job controller deletes its running Pod,
// so the Job's condition is the only account of how that attempt ended.
func endAttempts(attempts []api.Attempt, job *batch.Job) []api.Attempt {
	i := slices.IndexFunc(job.Status.Conditions, func(c batch.JobCondition) bool { return c.Type == batch.JobFailed && c.Status == core.ConditionTrue })
	if i < 0 {
		return attempts
	}
	failed := job.Status.Conditions[i]
	out := slices.Clone(attempts)
	for j := range out {
		if out[j].FinishedAt == nil && out[j].ExitCode == nil {
			end := failed.LastTransitionTime
			out[j].FinishedAt = &end
			out[j].Reason = fit(cmp.Or(out[j].Reason, failed.Reason), maxAttemptReason)
			out[j].Message = fit(cmp.Or(out[j].Message, failed.Message), maxAttemptMessage)
		}
	}
	return out
}

// jobAttempts lists a platform Job's Pods and returns them with its attempts brought up to date.
func (r *Runner) jobAttempts(ctx context.Context, job *batch.Job, prior []api.Attempt) ([]core.Pod, []api.Attempt, error) {
	pods, err := r.jobPods(ctx, job)
	if err != nil {
		return nil, prior, err
	}
	return pods, endAttempts(mergeAttempts(prior, pods), job), nil
}

// jobPods lists a Job's Pods.
func (r *Runner) jobPods(ctx context.Context, job *batch.Job) ([]core.Pod, error) {
	pods, err := r.Kube.CoreV1().Pods(job.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/controller-uid=" + string(job.UID)})
	if err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// failureLine is a platform container's log tail's last line that is not blank: the program logs its failure as JSON
// (serve.Main: {"msg":"<command> failed","error":"..."}), which reads as "<msg>: <error>"; another line as it is.
func failureLine(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var logged struct {
			Msg   string `json:"msg"`
			Error string `json:"error"`
		}
		if json.Unmarshal([]byte(line), &logged) == nil && logged.Error != "" {
			return cmp.Or(logged.Msg, "failed") + ": " + logged.Error
		}
		return line
	}
	return ""
}

// platformFailure is what the newest attempt's failed platform container (the claim, the install) said, as
// "<container>: <its last line>", or nothing.
func platformFailure(attempts []api.Attempt) string {
	if len(attempts) == 0 {
		return ""
	}
	a := attempts[len(attempts)-1]
	if a.Message == "" || a.ExitCode == nil || *a.ExitCode == 0 || !dispatch.PlatformContainer(a.Container) {
		return ""
	}
	return a.Container + ": " + a.Message
}
