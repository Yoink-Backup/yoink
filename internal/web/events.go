package web

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// The live-update model: a page opens one server-sent event stream scoped like itself (its clusters and namespace). The
// console watches the records the page shows with the person's own token and tells the page that a cluster changed; the
// page then reads itself again and patches what differs in place (live.js). Nothing is polled.

// followedResource is a resource a page's stream watches, limited to the objects a label selector and a field selector
// match; a cluster-wide one in every namespace whatever the page's.
type followedResource struct {
	resource        schema.GroupVersionResource
	selector, field string
	clusterWide     bool
}

// eventsResource is Kubernetes' Events, which a run's page follows for its run.
var eventsResource = schema.GroupVersionResource{Version: "v1", Resource: "events"}

// followed are the resources a page's stream watches, by the name its cursors use: the records the lists show, and the
// Jobs that run the coordinator's steps, whose attempts a run's page shows.
var followed = map[string]followedResource{
	"datasets":    {resource: api.DataSets},
	"restores":    {resource: api.Restores},
	"backups":     {resource: api.Backups},
	"runstepjobs": {resource: schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}, selector: api.Key("run")},
}

// liveEvent is what a cluster's watches tell a page: "change" (read yourself again) or "access" (the person's sign-in
// no longer works there).
type liveEvent struct{ Cluster, Kind string }

// follower watches one cluster's records in a namespace (or every one) from the page's cursors, by resource, and the
// page's own extra resources (a run's Events) from now, until ctx ends, and reports to send. It calls ready once every
// resource is followed.
type follower func(ctx context.Context, token, namespace string, since map[string]string, extra []followedResource, send func(kind string), ready func())

// followCluster is a cluster console's follower over its API with the caller's client.
func followCluster(client func(token string) (dynamic.Interface, error)) follower {
	return func(ctx context.Context, token, namespace string, since map[string]string, extra []followedResource, send func(string), ready func()) {
		dyn, err := client(token)
		if err != nil {
			ready()
			return
		}
		var group, started sync.WaitGroup
		follow := func(f followedResource, version string) {
			started.Add(1)
			var resource dynamic.ResourceInterface = dyn.Resource(f.resource)
			if !f.clusterWide {
				resource = dyn.Resource(f.resource).Namespace(namespace)
			}
			group.Go(func() {
				followResource(ctx, resource, f.selector, f.field, version, send, started.Done)
			})
		}
		for name, f := range followed {
			follow(f, since[name])
		}
		for _, f := range extra {
			follow(f, "")
		}
		started.Wait()
		ready()
		group.Wait()
	}
}

// followResource watches one resource from version (the page's cursor, or now when it has none) and reports every
// change, re-watching where the API server ends a watch. A resource the person may not read is not followed. While the
// cluster cannot be reached the page learns it once (it then reads the cluster as unavailable) and again when it answers.
func followResource(ctx context.Context, resource dynamic.ResourceInterface, selector, field, version string, send func(string), started func()) {
	// the resource is followed from here on: its first watch is open, or it is not followed at all
	start := sync.OnceFunc(started)
	defer start()
	failing := false
	fail := func() {
		if !failing {
			failing = true
			send("change")
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	for ctx.Err() == nil {
		if version == "" {
			list, err := resource.List(ctx, metav1.ListOptions{LabelSelector: selector, FieldSelector: field, Limit: 1})
			switch {
			case ctx.Err() != nil:
				return
			case apierrors.IsForbidden(err) || apierrors.IsNotFound(err):
				return
			case apierrors.IsUnauthorized(err):
				send("access")
				return
			case err != nil:
				fail()
				continue
			}
			version = list.GetResourceVersion()
		}
		timeout := int64(240)
		w, err := resource.Watch(ctx, metav1.ListOptions{LabelSelector: selector, FieldSelector: field, ResourceVersion: version, AllowWatchBookmarks: true, TimeoutSeconds: &timeout})
		switch {
		case ctx.Err() != nil:
			return
		case apierrors.IsResourceExpired(err) || apierrors.IsGone(err):
			version = ""
			send("change")
			continue
		case apierrors.IsForbidden(err) || apierrors.IsNotFound(err):
			return
		case apierrors.IsUnauthorized(err):
			send("access")
			return
		case err != nil:
			fail()
			continue
		}
		start()
		if failing {
			failing = false
			send("change")
		}
		started, events := time.Now(), 0
		for event := range w.ResultChan() {
			events++
			if event.Type == watch.Error {
				// an expired cursor: the page reads itself again, the watch starts from now
				version = ""
				send("change")
				break
			}
			if object, err := meta.Accessor(event.Object); err == nil && object.GetResourceVersion() != "" {
				version = object.GetResourceVersion()
			}
			if event.Type != watch.Bookmark {
				send("change")
			}
		}
		w.Stop()
		if events == 0 && time.Since(started) < time.Second {
			// a watch that ends at once and empty: not a hot loop
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}

// streamsEndKey is the context key of the channel that closes when the server shuts down.
type streamsEndKey struct{}

// StreamsEnd returns ctx with a channel whose closing ends every live stream, for a server's BaseContext: a shutdown
// waits for requests in flight, and a stream would otherwise hold it until its drain timeout.
func StreamsEnd(ctx context.Context, end <-chan struct{}) context.Context {
	return context.WithValue(ctx, streamsEndKey{}, end)
}

// liveCursors reads a stream's cursors, "<cluster>.<resource>.<version>" each: the page's list versions, so that nothing
// that changed between the page's reading and the stream's start is missed.
func liveCursors(values []string) (map[string]map[string]string, bool) {
	cursors := map[string]map[string]string{}
	for _, value := range values {
		parts := strings.SplitN(value, ".", 3)
		if len(parts) != 3 || parts[2] == "" || len(parts[2]) > 128 || followed[parts[1]].resource.Resource == "" {
			return nil, false
		}
		if cursors[parts[0]] == nil {
			cursors[parts[0]] = map[string]string{}
		}
		cursors[parts[0]][parts[1]] = parts[2]
	}
	return cursors, true
}

// logFollower follows one container's log from a line on (its timestamp, which the page shows last), sending each later
// line, until ctx ends.
type logFollower func(ctx context.Context, token, namespace, pod, container, after string, send func(line string))

// followLog is a cluster console's log follower over its API with the caller's client. A line longer than 64 KiB is cut
// there, and a follow that ends while the page still follows starts again after the last line it sent.
func followLog(client func(token string) (kubernetes.Interface, error)) logFollower {
	return func(ctx context.Context, token, namespace, pod, container, after string, send func(string)) {
		core, err := client(token)
		if err != nil {
			return
		}
		delay := time.Second
		for ctx.Err() == nil {
			options := &corev1.PodLogOptions{Container: container, Follow: true, Timestamps: true}
			if at, err := time.Parse(time.RFC3339Nano, after); err == nil {
				since := metav1.NewTime(at)
				options.SinceTime = &since
			}
			stream, err := core.CoreV1().Pods(namespace).GetLogs(pod, options).Stream(ctx)
			if err == nil {
				after = relayLines(stream, after, send)
				stream.Close()
				delay = time.Second
			} else {
				var status apierrors.APIStatus
				if errors.As(err, &status) {
					code := status.Status().Code
					if code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests {
						return // the Pod is gone or unreadable: the page reads itself on the Job's change
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			if err != nil {
				delay = min(2*delay, 30*time.Second)
			}
		}
	}
}

// relayLines sends each line of a followed log written after the timestamp after, cut at 64 KiB, and returns the
// timestamp of the last line it sent. The server counts from the second, and the page already shows the lines up to
// its last one. A line the stream ends in before its newline is not sent: the next follow sends it whole.
func relayLines(stream io.Reader, after string, send func(string)) string {
	const most = 64 << 10
	reader := bufio.NewReaderSize(stream, most)
	// Only the cursor from before this stream identifies lines already shown.
	// Several new lines can share one timestamp.
	resume, _ := time.Parse(time.RFC3339Nano, after)
	latest := resume
	var line []byte
	for {
		part, err := reader.ReadSlice('\n')
		if len(line) < most {
			line = append(line, part[:min(len(part), most-len(line))]...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue // the rest of a long line
		case err != nil:
			return after
		}
		text := strings.ToValidUTF8(strings.TrimRight(string(line), "\r\n"), "\uFFFD")
		line = line[:0]
		stamp, _, _ := strings.Cut(text, " ")
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err == nil && at.After(resume) {
			send(text)
			if at.After(latest) {
				latest, after = at, stamp
			}
		}
	}
}

// liveEvents are the Events a page follows: a run's page its run's (events=<Kind>/<name>), a list the data sets'
// (events=DataSet).
func liveEvents(query url.Values) ([]followedResource, bool) {
	if !query.Has("events") {
		return nil, true
	}
	if query.Get("events") == "DataSet" && len(query["events"]) == 1 {
		return []followedResource{{resource: eventsResource, field: "involvedObject.kind=DataSet"}}, true
	}
	kind, name, found := strings.Cut(query.Get("events"), "/")
	if !found || len(query["events"]) != 1 || !slices.Contains([]string{"Backup", "Restore", "Job"}, kind) || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return nil, false
	}
	return []followedResource{{resource: eventsResource, field: runEventsSelector(kind, name)}}, true
}

// liveFollows are the further records a page follows: the Switchovers pages the cluster-wide Switchover records
// (follow=switchovers), which their runs write while they run.
func liveFollows(query url.Values) ([]followedResource, bool) {
	if !query.Has("follow") {
		return nil, true
	}
	if query.Get("follow") == "switchovers" && len(query["follow"]) == 1 {
		return []followedResource{{resource: api.Switchovers, clusterWide: true}}, true
	}
	return nil, false
}

// runEventsSelector selects the Events on one run's object.
func runEventsSelector(kind, name string) string {
	return "involvedObject.kind=" + kind + ",involvedObject.name=" + name
}

// liveLog is the container log a run's page follows: log=<pod>/<container>, after=<timestamp of its last line>.
func liveLog(query url.Values) (pod, container, after string, ok bool) {
	if !query.Has("log") {
		return "", "", "", true
	}
	pod, container, found := strings.Cut(query.Get("log"), "/")
	after = query.Get("after")
	valid := found && len(query["log"]) == 1 && len(validation.IsDNS1123Subdomain(pod)) == 0 && len(validation.IsDNS1123Label(container)) == 0 && len(after) <= 40
	return pod, container, after, valid
}

// serveEvents is a page's stream: the clusters of its scope (one, when the query names it), followed in its namespace,
// and on a run's page the log of its running step.
func serveEvents(names []string, follow map[string]follower, logs map[string]logFollower) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		namespace, valid := scopeNamespace(query)
		cursors, validCursors := liveCursors(query["since"])
		cluster := query.Get("cluster")
		pod, container, after, validLog := liveLog(query)
		extra, validEvents := liveEvents(query)
		follows, validFollows := liveFollows(query)
		extra = append(extra, follows...)
		if len(names) == 1 && cluster == "" {
			cluster = names[0]
		}
		if err != nil || !valid || !validCursors || !validLog || !validEvents || !validFollows || len(query["cluster"]) > 1 || (cluster != "" && !slices.Contains(names, cluster)) ||
			(pod != "" && (cluster == "" || namespace == "")) {
			writeError(w, http.StatusBadRequest)
			return
		}
		scope := names
		if cluster != "" {
			scope = []string{cluster}
		}
		control := http.NewResponseController(w)
		// a stream outlives the server's write timeout, which bounds every other answer
		_ = control.SetWriteDeadline(time.Time{})
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		if control.Flush() != nil {
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		if end, ok := r.Context().Value(streamsEndKey{}).(<-chan struct{}); ok {
			go func() {
				select {
				case <-end:
					cancel()
				case <-ctx.Done():
				}
			}()
		}
		events := make(chan liveEvent, 16)
		// once every cluster follows the page, the page reads itself once: what changed between its reading and the
		// start of watches without a cursor of the page's (Jobs, Events) is not lost
		var group, followedAll sync.WaitGroup
		followedAll.Add(len(scope))
		go func() {
			followedAll.Wait()
			select {
			case events <- liveEvent{"", "ready"}:
			case <-ctx.Done():
			}
		}()
		for _, name := range scope {
			group.Go(func() {
				follow[name](ctx, token, namespace, cursors[name], extra, func(kind string) {
					select {
					case events <- liveEvent{name, kind}:
					case <-ctx.Done():
					}
				}, followedAll.Done)
			})
		}
		lines := make(chan string, 64)
		if pod != "" {
			group.Go(func() {
				logs[cluster](ctx, token, namespace, pod, container, after, func(line string) {
					select {
					case lines <- line:
					case <-ctx.Done():
					}
				})
			})
		}
		// the followers end with the stream: cancel them before waiting for them
		defer func() { cancel(); group.Wait() }()
		heartbeat := time.NewTicker(15 * time.Second)
		defer heartbeat.Stop()
		for {
			var message string
			select {
			case <-ctx.Done():
				return
			case line := <-lines:
				message = logEvent(line)
			case <-heartbeat.C:
				// keeps proxies from closing a quiet stream and the browser from waiting on a dead one
				message = ": still here\n\n"
			case event := <-events:
				// a burst of changes is one reading of the page
				pending := map[liveEvent]bool{event: true}
				collect := time.After(150 * time.Millisecond)
			gather:
				for {
					select {
					case more := <-events:
						pending[more] = true
					case <-collect:
						break gather
					case <-ctx.Done():
						return
					}
				}
				for e := range pending {
					message += "event: " + e.Kind + "\ndata: " + e.Cluster + "\n\n"
				}
			}
			if _, err := w.Write([]byte(message)); err != nil || control.Flush() != nil {
				return
			}
		}
	}
}

// logEvent is one log line as an event. A carriage return would end an event's field, so each part of the line it
// separates is a field of its own, which the browser joins again: container output can neither forge a field nor lose
// text.
func logEvent(line string) string {
	parts := strings.Split(strings.ReplaceAll(line, "\r\n", "\r"), "\r")
	return "event: log\ndata: " + strings.Join(parts, "\ndata: ") + "\n\n"
}
