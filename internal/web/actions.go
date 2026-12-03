package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// The actions a data set's page offers as forms with their own URL (?do=), and the one a running run's page offers.
const (
	doBackup = "backup"
	doTest   = "test"
	doBeside = "beside"
	doStop   = "stop"
)

// actionRight is what an action needs, whether the person has it, and which group holds it ("" when the console is not
// told). Needs is the right in words: "create backups in namespace shop". An action that needs several rights (allOf)
// names them all, and in Lacks those of them the person does not have.
type actionRight struct {
	Needs, Lacks, Holder string
	Allowed              bool
	// Blocked says why the console starts no such run whatever the person's rights: its setup, or the cluster's guards.
	Blocked string
}

// May says whether the person may do the action here and now.
func (r actionRight) May() bool { return r.Allowed && r.Blocked == "" }

// rightOf asks the cluster whether the person may create a resource in a namespace, and names its holder.
func rightOf(ctx context.Context, core kubernetes.Interface, holders RightHolders, namespace, group, resource string) actionRight {
	key := "create " + resource
	if group != "" {
		key += "." + group
	}
	return actionRight{
		Needs:   "create " + resource + " in namespace " + namespace,
		Holder:  holders[key],
		Allowed: mayAccess(ctx, core, authorizationv1.ResourceAttributes{Namespace: namespace, Verb: "create", Group: group, Resource: resource}),
	}
}

// allOf is an action that needs every one of several rights: all of them in words, whether the person has them all,
// and otherwise which they lack and the group that holds those, when one group holds them all.
func allOf(rights ...actionRight) actionRight {
	all := actionRight{Allowed: true}
	var needs, lacks []string
	holders := map[string]bool{}
	for _, r := range rights {
		needs = append(needs, r.Needs)
		if !r.Allowed {
			all.Allowed = false
			lacks = append(lacks, r.Needs)
			holders[r.Holder] = true
			all.Holder = r.Holder
		}
	}
	all.Needs = strings.Join(needs, ", and ")
	if len(lacks) < len(needs) {
		all.Lacks = strings.Join(lacks, ", and ")
	}
	if len(holders) != 1 {
		all.Holder = ""
	}
	return all
}

// storeRights are the rights on a data set's store that the cluster's admission asks of a person who restores it: to
// update the store, for every restore, and to create a store of its kind in its namespace, for a separate copy. The
// console asks the cluster for both as the person, so that a form never offers what admission then refuses. A store
// whose kind the cluster does not serve to the person is one they may not change.
func storeRights(ctx context.Context, core kubernetes.Interface, holders RightHolders, set statusview.DataSet) (update, create actionRight) {
	if set.Binding == nil {
		none := actionRight{Needs: "the data set's store, which it does not name"}
		return none, none
	}
	subject := set.Binding.Subject
	update = actionRight{Needs: "update the store " + subject.Kind + " " + subject.Name}
	create = actionRight{Needs: "create a " + subject.Kind + " beside it"}
	resource := discoverKind(ctx, core, map[string][]metav1.APIResource{}, subject.APIVersion, subject.Kind)
	if resource.Name == "" || subject.Name == "" {
		return update, create
	}
	gv, _ := schema.ParseGroupVersion(subject.APIVersion)
	attrs := authorizationv1.ResourceAttributes{Verb: "update", Group: gv.Group, Version: gv.Version, Resource: resource.Name, Name: subject.Name}
	where := ""
	if resource.Namespaced {
		attrs.Namespace, where = set.Namespace, " in namespace "+set.Namespace
	}
	key := resource.Name
	if gv.Group != "" {
		key += "." + gv.Group
	}
	update = actionRight{Needs: "update " + resource.Name + "/" + subject.Name + where + " (its store)", Holder: holders["update "+key], Allowed: mayAccess(ctx, core, attrs)}
	attrs.Verb, attrs.Name = "create", ""
	create = actionRight{Needs: "create " + resource.Name + where + " (the copy's store)", Holder: holders["create "+key], Allowed: mayAccess(ctx, core, attrs)}
	return update, create
}

// discoverKind caches only this caller's discovery within one rendering of the board.
func discoverKind(ctx context.Context, core kubernetes.Interface, cache map[string][]metav1.APIResource, version, kind string) metav1.APIResource {
	gv, err := schema.ParseGroupVersion(version)
	if err != nil || len(validation.IsDNS1123Label(gv.Version)) != 0 || (gv.Group != "" && len(validation.IsDNS1123Subdomain(gv.Group)) != 0) {
		return metav1.APIResource{}
	}
	resources, ok := cache[version]
	if !ok {
		path := "/apis/" + version
		if gv.Group == "" {
			path = "/api/" + gv.Version
		}
		var list metav1.APIResourceList
		if err := core.Discovery().RESTClient().Get().AbsPath(path).Do(ctx).Into(&list); err == nil && list.GroupVersion == version {
			resources = list.APIResources
		}
		cache[version] = resources
	}
	for _, r := range resources {
		if r.Kind == kind && !strings.Contains(r.Name, "/") {
			return r
		}
	}
	return metav1.APIResource{}
}

// actionRights are the rights of a data set's actions: creating its Backups, and for its Restores creating them and
// the rights on its store.
func actionRights(ctx context.Context, core kubernetes.Interface, jobs Jobs, set statusview.DataSet) map[string]actionRight {
	rights := map[string]actionRight{}
	if !jobs.Enabled || jobs.Origin == "" {
		// a console that starts nothing asks the cluster nothing
		readOnly := actionRight{Blocked: "This console starts no runs: it is set up to read only."}
		return map[string]actionRight{doBackup: readOnly, doTest: readOnly, doBeside: readOnly}
	}
	rights[doBackup] = rightOf(ctx, core, jobs.Holders, set.Namespace, api.Group, "backups")
	restores := rightOf(ctx, core, jobs.Holders, set.Namespace, api.Group, "restores")
	update, create := storeRights(ctx, core, jobs.Holders, set)
	rights[doTest] = allOf(restores, update)
	rights[doBeside] = allOf(restores, update, create)
	return rights
}

// actionButton is one action of a data set's header: its link, and whether the person may do it.
type actionButton struct {
	Label, Href string
	May         bool
}

// pointChoice is one sealed point a restore can take, newest first: its ID and its label, which says when it was
// sealed, its size and how its last restore test ended.
type pointChoice struct {
	ID, Label string
	Selected  bool
}

// Shell quotes the point for the command line.
func (p pointChoice) Shell() string { return shellWord(p.ID) }

// YAML formats the point for a restore manifest.
func (p pointChoice) YAML() string { return yamlScalar(p.ID) }

// JSON quotes the point for MCP arguments.
func (p pointChoice) JSON() string { return jsonText(p.ID) }

// restoreChoice is one of the two things a recovery point restores into, as a link that opens its form: what it does
// and what it touches, in one line. Current marks the one the open form is of; a person who may not do it still opens
// the form, which says which right is missing.
type restoreChoice struct {
	Title, What, Href string
	May, Current      bool
}

// The two restores of a recovery point, in the words every page uses for them.
const (
	testTitle   = "Test a restore"
	testWhat    = "Restores the point into a throwaway target without a network address, checks it and deletes it. Live data and the app are not touched."
	besideTitle = "Restore a separate copy"
	besideWhat  = "Restores the point into a new store of its kind beside the live one, checks it and keeps it until someone removes it. The app keeps using the live store. Needs a reason."
)

// restoreChoices are a point's two restores: href is the form of each (doTest, doBeside), may whether the person may
// start it, and current the one whose form is open ("" for none).
func restoreChoices(href func(do string) string, may func(do string) bool, current string) []restoreChoice {
	return []restoreChoice{
		{testTitle, testWhat, href(doTest), may(doTest), current == doTest},
		{besideTitle, besideWhat, href(doBeside), may(doBeside), current == doBeside},
	}
}

// equivalent is the same action from elsewhere: its tool and what to type, or Gap, why the tool cannot yet.
type equivalent struct {
	Tool, Text, Gap string
	// A restore command places the selected point between Text and Tail, quoted in Format.
	Format, Argument, Tail string
}

// actionForm is an action's form on a page: what will happen, the right it needs, what the platform does not take yet,
// the same from the command line, kubectl and MCP, and its one named button.
type actionForm struct {
	Kind, Title, Button string
	What                string
	Right               actionRight
	// Reason is the person's reason's field: shown when the platform records one, required for what touches live data.
	Reason, ReasonRequired bool
	Equivalents            []equivalent
	// Post is where the form goes, with its fields; Cancel the page without the form.
	Post, Cancel string
	Fields       [][2]string
	// Choices are a restore's two kinds, the form's own marked, each a link to its form; Points the recovery points it
	// can take; PointNote says that the link names a point the data set does not have.
	Choices   []restoreChoice
	Points    []pointChoice
	PointNote string
	// Gap says why the platform cannot do the action at all yet; the button stays disabled.
	Gap string
}

// Disabled says whether the form cannot be sent.
func (f actionForm) Disabled() bool { return f.Gap != "" || !f.Right.May() }

// sealedPoint is a point a restore can take: its ID, when it was sealed, its size and how its newest restore test in
// the cluster ended ("" when the cluster has none).
type sealedPoint struct {
	ID       string
	Finished time.Time
	Bytes    int64
	Tested   string
}

// tested is how the newest restore test of each point ended, by the point's ID, of the runs the cluster still has
// (newest first).
func tested(runs []runView) map[string]string {
	outcomes := map[string]string{}
	for _, r := range runs {
		if r.Kind != statusview.RunTest || r.RequestedPoint == "" || outcomes[r.RequestedPoint] != "" {
			continue
		}
		switch r.Outcome {
		case statusview.OutcomeSucceeded:
			outcomes[r.RequestedPoint] = "restore test passed"
		case statusview.OutcomeFailed:
			outcomes[r.RequestedPoint] = "restore test failed"
		}
	}
	return outcomes
}

// sealedPoints are a procedure-bound data set's sealed points, newest first: those of its Backups in the cluster and
// those the archive API reads from the repositories, which keep a point after its Backup is gone.
func sealedPoints(backups []statusview.Run, points []archive.RecoveryPoint, name string, tested map[string]string) []sealedPoint {
	var found []sealedPoint
	seen := make(map[string]bool)
	for _, b := range backups {
		if b.DataSet == name && b.Point != nil && b.Point.ID != "" && b.Finished != nil {
			seen[b.Point.ID] = true
			found = append(found, sealedPoint{b.Point.ID, b.Finished.Time, b.Point.Bytes, tested[b.Point.ID]})
		}
	}
	for _, p := range points {
		if p.Spec.DataSet.Name == name && p.Spec.ID != "" && p.Spec.Finished != nil && !seen[p.Spec.ID] {
			seen[p.Spec.ID] = true
			found = append(found, sealedPoint{p.Spec.ID, p.Spec.Finished.Time, p.Spec.Size, tested[p.Spec.ID]})
		}
	}
	slices.SortStableFunc(found, func(a, b sealedPoint) int { return b.Finished.Compare(a.Finished) })
	return found
}

// choosePoint fills a form's recovery point choices, the chosen one (point, else the newest) selected, and says when
// the chosen one is none of the data set's points.
func (f *actionForm) choosePoint(sealed []sealedPoint, point string) string {
	chosen := point
	if chosen == "" && len(sealed) > 0 {
		chosen = sealed[0].ID
	}
	for i, p := range sealed {
		label := p.Finished.UTC().Format("2 Jan 2006 15:04") + " UTC · " + api.ByteSize(p.Bytes)
		if i == 0 {
			label += " · newest"
		}
		label += " · " + cmp.Or(p.Tested, "no restore test on record")
		f.Points = append(f.Points, pointChoice{p.ID, label, p.ID == chosen})
	}
	if chosen != "" && !slices.ContainsFunc(f.Points, func(p pointChoice) bool { return p.Selected }) {
		f.Points = append(f.Points, pointChoice{chosen, chosen + " (not a sealed point of this data set)", true})
		f.PointNote = "This link names the point " + chosen + ", which is not among this data set's sealed points."
	}
	if len(f.Points) == 0 {
		f.Gap = "The data set has no sealed point yet, so there is no point to choose."
	}
	return chosen
}

// kubectlCreate is kubectl's create of one object, as the console sends it.
func kubectlCreate(here place, namespace string, object map[string]any) string {
	return here.kubectl(namespace) + " create -f - <<'EOF'\n" + toYAML(object, "") + "EOF"
}

// mcpCall is an MCP tool call with its arguments.
func mcpCall(tool string, args map[string]string) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	// the arguments in the order a person reads them
	order := []string{"namespace", "dataSet", "run", "point", "requestName", "reason"}
	slices.SortFunc(keys, func(a, b string) int { return slices.Index(order, a) - slices.Index(order, b) })
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, `"`+k+`": `+jsonText(args[k]))
	}
	return tool + " {" + strings.Join(parts, ", ") + "}"
}

// restoreChoices are the data set's two restores of a point (the one the link names, else the one the form offers
// first), with the person's rights; current is the one whose form is open.
func (v *dataSetPage) restoreChoices(rights map[string]actionRight, point, current string) []restoreChoice {
	return restoreChoices(func(do string) string {
		return v.href(v.Tab, do, point)
	}, func(do string) bool { return rights[do].May() }, current)
}

// dataSetAction builds a data set's action form.
func (v *dataSetPage) dataSetAction(kind, point string, rights map[string]actionRight, prefix string, backups []statusview.Run, points []archive.RecoveryPoint) *actionForm {
	d := v.Record
	where := d.Namespace + "/" + d.Name
	f := &actionForm{Kind: kind, Right: rights[kind], Cancel: v.TabHref(v.Tab), Post: prefix + "/jobs?" + url.Values{"namespace": {d.Namespace}}.Encode()}
	mcpNote := "on a cluster's own console"
	switch kind {
	case doBackup:
		f.Title, f.Button = "Back up "+d.Name+" now", "Start backup"
		f.What = "Starts one extra backup of " + where + " on " + d.Cluster + ", with the same steps as a scheduled one. It reads the data with the store's read-only login and cannot change live data. The schedule goes on as before; a slot that comes while this backup runs gets none."
		f.Fields = [][2]string{{"namespace", d.Namespace}, {"dataSet", d.Name}, {"kind", api.KindBackup}}
		f.Reason = true
		object := map[string]any{"apiVersion": api.Backups.GroupVersion().String(), "kind": "Backup",
			"metadata": map[string]any{"generateName": api.RunName(d.Name, "r")}, "spec": map[string]any{"dataSetRef": map[string]any{"name": d.Name}, "trigger": "request", "reason": "<why>"}}
		f.Equivalents = []equivalent{
			{Tool: "Command line", Text: "yoink backup " + where + " --cluster " + d.Cluster + " --reason '<why>'"},
			{Tool: "kubectl", Text: kubectlCreate(d.Place, d.Namespace, object)},
		}
		args := map[string]string{"namespace": d.Namespace, "dataSet": d.Name, "reason": "<why>"}
		f.Equivalents = append(f.Equivalents, equivalent{Tool: "MCP (" + mcpNote + ")", Text: mcpCall("start_backup", args)})
	case doTest, doBeside:
		mode, requestKind := api.ModeDrill, requestPointDrill
		f.Title, f.Button = "Test a restore of "+d.Name, "Start restore test"
		if kind == doBeside {
			mode, requestKind = api.ModeBeside, requestPointBeside
			f.Title, f.Button = "Restore a separate copy of "+d.Name, besideTitle
			f.ReasonRequired = true
		}
		f.Reason = true
		chosen := f.choosePoint(sealedPoints(backups, points, d.Name, tested(v.Runs)), point)
		f.Choices = v.restoreChoices(rights, chosen, kind)
		request := api.RequestedRunName(d.Name, kind+"-", time.Now())
		f.Fields = [][2]string{{"namespace", d.Namespace}, {"dataSet", d.Name}, {"kind", requestKind}, {"requestName", request},
			{"sourceUID", d.UID}, {"sourceGeneration", strconv.FormatInt(d.Generation, 10)}}
		f.Equivalents = restoreEquivalents(d, mode, request, chosen, mcpNote)
	}
	return f
}

// restoreEquivalents isolates the one changing argument in each command. A NUL marks its place while the
// existing formatters build the command. The point follows all configurable context and namespace arguments.
func restoreEquivalents(d dataSetRecord, mode, request, chosen, mcpNote string) []equivalent {
	const marker = "\x00"
	object := map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Restore", "metadata": map[string]any{"name": request},
		"spec": map[string]any{"mode": mode, "dataSetRef": map[string]any{"name": d.Name}, "recoveryPointRef": map[string]any{"id": marker}, "reason": "<why>"}}
	cmd := "yoink restore " + d.Namespace + "/" + d.Name + " --cluster " + d.Cluster + " --mode " + mode + " --point " + shellWord(marker) + " --request-name " + request + " --reason '<why>'"
	call := mcpCall("request_point_"+mode, map[string]string{"namespace": d.Namespace, "dataSet": d.Name, "point": marker, "requestName": request, "reason": "<why>"})
	argument := func(tool, command, format, placeholder, value string) equivalent {
		i := strings.LastIndex(command, placeholder)
		return equivalent{Tool: tool, Text: command[:i], Format: format, Argument: value, Tail: command[i+len(placeholder):]}
	}
	p := pointChoice{ID: chosen}
	return []equivalent{
		argument("Command line", cmd, "shell", shellWord(marker), p.Shell()),
		argument("kubectl", kubectlCreate(d.Place, d.Namespace, object), "yaml", yamlScalar(marker), p.YAML()),
		argument("MCP ("+mcpNote+")", call, "json", jsonText(marker), p.JSON()),
	}
}

// yamlScalar renders one manifest value in the form used by the copyable kubectl command.
func yamlScalar(value any) string {
	if str, ok := value.(string); ok && plainYAML.MatchString(str) {
		return str
	}
	return jsonText(value)
}

// toYAML writes a manifest's maps and strings as block YAML, keys in Kubernetes' order: apiVersion, kind, metadata,
// spec, then the rest alphabetically.
func toYAML(object map[string]any, indent string) string {
	keys := make([]string, 0, len(object))
	for k := range object {
		keys = append(keys, k)
	}
	first := []string{"apiVersion", "kind", "metadata", "spec"}
	slices.SortFunc(keys, func(a, b string) int {
		i, j := slices.Index(first, a), slices.Index(first, b)
		switch {
		case i >= 0 && j >= 0:
			return i - j
		case i >= 0:
			return -1
		case j >= 0:
			return 1
		}
		return strings.Compare(a, b)
	})
	var out strings.Builder
	for _, k := range keys {
		switch value := object[k].(type) {
		case map[string]any:
			out.WriteString(indent + k + ":\n" + toYAML(value, indent+"  "))
		default:
			out.WriteString(indent + k + ": " + yamlScalar(value) + "\n")
		}
	}
	return out.String()
}

// runStop is the Stop form of a running run's page: the person's stop of a Backup or a procedure Restore, which the
// platform records with who asked and why.
func runStop(v runPage, right actionRight, prefix, cancel string) *actionForm {
	r := v.Run
	f := &actionForm{Kind: doStop, Title: "Stop " + r.Name, Button: "Stop run", Cancel: cancel, Right: right,
		What: "Stops the run where it is: the platform ends its running step, starts no further one, removes what the run made and records you as the one who stopped it."}
	if r.Stop != nil {
		f.Gap = "The platform is stopping this run already: " + r.Stop.Said() + "."
		return f
	}
	f.Reason = true
	f.Post = prefix + "/jobs?" + url.Values{"namespace": {r.Namespace}}.Encode()
	f.Fields = [][2]string{{"namespace", r.Namespace}, {"dataSet", ""}, {"kind", stopRun}, {"run", r.Name}}
	resource := strings.ToLower(r.Resource)
	f.Equivalents = []equivalent{
		{Tool: "Command line", Text: "yoink stop " + r.Namespace + "/" + r.Name + " --cluster " + r.Cluster + " --reason '<why>'"},
		{Tool: "kubectl", Text: v.Run.Place.kubectl(r.Namespace) + " patch " + resource + " " + r.Name + ` --type merge -p '{"spec":{"stop":{"reason":"<why>"}}}'`},
		{Tool: "MCP (on a cluster's own console)", Text: mcpCall("stop_run", map[string]string{"namespace": r.Namespace, "run": r.Name, "reason": "<why>"})},
	}
	return f
}

// pointID is a recovery point's ID: the SHA-256 of its manifest.
var pointID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// plainYAML is a string YAML reads as itself without quotes.
var plainYAML = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// shellWord is a value as one word of a shell command: as it is when it is plain, in single quotes otherwise.
func shellWord(value string) string {
	if plainYAML.MatchString(value) || pointID.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// jsonText is a value as JSON, which YAML reads too, with a placeholder such as <why> left readable.
func jsonText(value any) string {
	var text bytes.Buffer
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.TrimSuffix(text.String(), "\n")
}
