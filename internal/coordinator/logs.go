package coordinator

import (
	"context"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// cutRoom is what keptLog leaves of its limit for the mark of a cut.
const cutRoom = 64

// keptLog reads a log and keeps it whole when it fits limit, or else its first and its last half with the cut marked
// between them, as valid UTF-8 (an invalid byte becomes U+FFFD) of at most limit bytes. It returns how many bytes the
// log had.
func keptLog(r io.Reader, limit int) (string, int64, error) {
	headLimit := limit / 2
	tailLimit := limit - headLimit
	var head, tail []byte
	var original int64
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		original += int64(n)
		p := buf[:n]
		if room := headLimit - len(head); room > 0 {
			k := min(room, len(p))
			head, p = append(head, p[:k]...), p[k:]
		}
		if len(p) > 0 {
			tail = append(tail, p...)
			if over := len(tail) - tailLimit; over > 0 {
				tail = append(tail[:0], tail[over:]...)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", original, err
		}
	}
	if original == int64(len(head)+len(tail)) {
		if whole := strings.ToValidUTF8(string(head)+string(tail), "\uFFFD"); len(whole) <= limit {
			return whole, original, nil
		}
	}
	// Only a cut log needs to reserve bytes for its truncation marker.
	half := (limit - cutRoom) / 2
	first, fromHead := validPrefix(head, half)
	last, fromTail := validSuffix(tail, half)
	return first + fmt.Sprintf("\n[… %d bytes cut …]\n", original-int64(fromHead+fromTail)) + last, original, nil
}

// validPrefix is the longest start of b as valid UTF-8 of at most n bytes, an invalid byte as U+FFFD and a rune that
// b cuts off left out, and how many bytes of b it holds.
func validPrefix(b []byte, n int) (string, int) {
	if prefix := b[:min(n, len(b))]; utf8.Valid(prefix) {
		return string(prefix), len(prefix)
	}
	var out strings.Builder
	out.Grow(min(n, len(b)))
	i := 0
	for i < len(b) && utf8.FullRune(b[i:]) {
		r, size := utf8.DecodeRune(b[i:])
		if out.Len()+utf8.RuneLen(r) > n {
			break
		}
		out.WriteRune(r)
		i += size
	}
	return out.String(), i
}

// validSuffix is the longest end of b as valid UTF-8 of at most n bytes, an invalid byte as U+FFFD, and how many bytes
// of b it holds.
func validSuffix(b []byte, n int) (string, int) {
	if suffix := b[max(0, len(b)-n):]; utf8.Valid(suffix) {
		return string(suffix), len(suffix)
	}
	out := make([]byte, n)
	i, start := len(b), len(out)
	for i > 0 {
		r, consumed := utf8.DecodeLastRune(b[:i])
		width := utf8.RuneLen(r)
		if width > start {
			break
		}
		start -= width
		utf8.EncodeRune(out[start:], r)
		i -= consumed
	}
	return string(out[start:]), len(b) - i
}

// noLog reports an answer that leaves no log to keep: the Pod is gone, or the container never ran (the kubelet answers
// BadRequest while it waits to start, as in ImagePullBackOff or after a failed init container).
func noLog(err error) bool {
	return apierrors.IsNotFound(err) || apierrors.IsBadRequest(err)
}

// keepLogs copies the log of container from each attempt's Pod into a StepLog of the archive API (archive.StepLog), in
// the run's namespace, once: the Pods go with the run, and the log can quote the data, so the archive API shows it only
// to a person who may read the namespace's Pod logs. It copies the attempts that ended, or all when the run ends now;
// a Pod that is gone or a container that never ran left nothing to copy. Keeping a log never holds up a run: while a
// step runs, an answer that may change on the next pass is retried then, and anything else, or anything at the run's
// end, is logged and skipped. The coordinator may not read StepLogs, so it remembers the attempts it handled until
// the run ends; after a restart, the archive API's AlreadyExists says an attempt's log is kept.
func (r *Runner) keepLogs(ctx context.Context, run *unstructured.Unstructured, step, container string, attempts []api.Attempt, all bool) error {
	for _, a := range attempts {
		name := archive.Name(string(run.GetUID()), step, a.Pod)
		if r.handled(run, name) || (!all && a.FinishedAt == nil && a.ExitCode == nil) {
			continue
		}
		err := r.keepLog(ctx, run, step, container, a)
		switch {
		case err == nil:
		case !all && transient(err):
			return err
		default:
			r.Log.Warn("could not keep a step's log", "namespace", run.GetNamespace(), "pod", a.Pod, "container", container, "error", err)
		}
		r.handle(run, name)
	}
	return nil
}

// handled reports whether keepLogs handled the attempt's log of this name already.
func (r *Runner) handled(run *unstructured.Unstructured, name string) bool {
	r.logsMu.Lock()
	defer r.logsMu.Unlock()
	return r.keptLogs[string(run.GetUID())][name]
}

func (r *Runner) handle(run *unstructured.Unstructured, name string) {
	r.logsMu.Lock()
	defer r.logsMu.Unlock()
	if r.keptLogs == nil {
		r.keptLogs = map[string]map[string]bool{}
	}
	uid := string(run.GetUID())
	if r.keptLogs[uid] == nil {
		r.keptLogs[uid] = map[string]bool{}
	}
	r.keptLogs[uid][name] = true
}

// forgetLogs drops what keepLogs remembers of a run that ends.
func (r *Runner) forgetLogs(run *unstructured.Unstructured) {
	r.logsMu.Lock()
	defer r.logsMu.Unlock()
	delete(r.keptLogs, string(run.GetUID()))
}

// keepLog copies one attempt's container log into its StepLog; an attempt without a log has none.
func (r *Runner) keepLog(ctx context.Context, run *unstructured.Unstructured, step, container string, a api.Attempt) error {
	ns, uid := run.GetNamespace(), string(run.GetUID())
	stream, err := r.Kube.CoreV1().Pods(ns).GetLogs(a.Pod, &core.PodLogOptions{Container: container}).Stream(ctx)
	if noLog(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the log of %s: %w", a.Pod, err)
	}
	log, original, err := keptLog(stream, archive.MaxLog)
	stream.Close()
	if err != nil {
		return fmt.Errorf("read the log of %s: %w", a.Pod, err)
	}
	kept := archive.StepLog{
		TypeMeta: metav1.TypeMeta{APIVersion: archive.GroupVersion.String(), Kind: "StepLog"},
		ObjectMeta: metav1.ObjectMeta{Name: archive.Name(uid, step, a.Pod), Namespace: ns,
			Labels: map[string]string{archive.LabelRun: uid, archive.LabelStep: step, archive.LabelAttempt: a.Pod}},
		Spec: archive.StepLogSpec{Run: archive.RunReference{Kind: run.GetKind(), Name: run.GetName(), UID: uid}, Step: step, Pod: a.Pod,
			Node: a.Node, Container: container, Bytes: int64(len(log)), Original: original},
		Log: log,
	}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&kept)
	if err != nil {
		return err
	}
	_, err = r.Platform.Resource(archive.StepLogs).Namespace(ns).Create(ctx, &unstructured.Unstructured{Object: object}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil // kept already
	}
	return err
}

// keepEndingLogs keeps the logs of a Backup's capture steps that end with the run, before its Pods go.
func (r *Runner) keepEndingLogs(ctx context.Context, backup *unstructured.Unstructured, steps []StepStatus) {
	for _, s := range steps {
		if s.Phase == "capture" && s.State == StepReleased {
			label := fmt.Sprintf("capture-%d", s.Index)
			_ = r.keepLogs(ctx, backup, label, label, s.Attempts, true)
		}
	}
}

// keepEndingRestoreLogs keeps the logs of a Restore's target services and of the steps that end with it, before their
// Pods go.
func (r *Runner) keepEndingRestoreLogs(ctx context.Context, restore *unstructured.Unstructured, steps []api.Step) {
	for _, s := range steps {
		// a step's container is named after it
		container := s.Name
		switch {
		case s.Name == "target":
			container = "service"
		case s.Name == "fetch" || s.Name == BesideStoreStep || (s.State != api.Running && s.State != api.RunStopped):
			continue
		}
		_ = r.keepLogs(ctx, restore, s.Name, container, s.Attempts, true)
	}
}

// deleteStepLogs deletes a pruned run's StepLogs, best effort: a failure is logged and never holds up the prune, and
// an archive API that is not there holds none.
func (s *Scheduler) deleteStepLogs(ctx context.Context, run unstructured.Unstructured) {
	selector := metav1.ListOptions{LabelSelector: archive.LabelRun + "=" + string(run.GetUID())}
	err := s.Platform.Resource(archive.StepLogs).Namespace(run.GetNamespace()).DeleteCollection(ctx, metav1.DeleteOptions{}, selector)
	if err != nil && !apierrors.IsNotFound(err) && s.Log != nil {
		s.Log.Warn("could not delete a pruned run's step logs", "namespace", run.GetNamespace(), "run", run.GetName(), "error", err)
	}
}
