// The forms of the actions of two calls: opening one is the first call, which reads and shows the plan, and sending it
// is the second.
package web

import (
	"context"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/shell"
)

// confirmForm is such an action's form on a data set's page.
type confirmForm struct {
	Title, Button, Cancel, Post string
	// Status says where an earlier recover stands.
	Status []string
	// Plan are the plan's paragraphs, as the person reads them before they confirm.
	Plan []string
	// Gap says why there is nothing to confirm.
	Gap string
	// Fields are the hidden fields, the confirmation among them; without them there is nothing to send, or no reason to
	// ask for (NoReason).
	Fields            [][2]string
	NoReason          bool
	ReasonMax         int
	ReasonNote        string
	Expires           time.Time
	Choices           []confirmChoice
	Equivalents       []equivalent
	RunHref, RunLabel string
}

// confirmChoice is one recovery point the form may plan for instead, as a link: a confirmation is of one point.
type confirmChoice struct {
	Label, Href string
	Current     bool
}

// pointChoices are the listed points as links that plan the action for them, and the chosen one: point, else the newest.
func (v *dataSetPage) pointChoices(do, point string) ([]confirmChoice, string) {
	var choices []confirmChoice
	for _, p := range v.Points {
		if p.Spec.ID == "" || p.Spec.Finished == nil {
			continue
		}
		if point == "" {
			point = p.Spec.ID
		}
		label := p.Spec.Finished.UTC().Format("2006-01-02 15:04:05 UTC") + " · " + api.ByteSize(p.Spec.Size)
		choices = append(choices, confirmChoice{label, v.href(v.Tab, do, p.Spec.ID), p.Spec.ID == point})
	}
	return choices, point
}

func paragraphs(text string) []string {
	return slices.DeleteFunc(strings.Split(text, "\n"), func(line string) bool { return strings.TrimSpace(line) == "" })
}

// preserveForm plans the preservation of a point for the person who opens the form.
func (v *dataSetPage) preserveForm(ctx context.Context, g *guarded, token, point, prefix string) *confirmForm {
	d := v.Record
	choices, point := v.pointChoices(doPreserve, point)
	f := &confirmForm{Title: "Preserve a recovery point of " + d.Name, Button: "Preserve point", Cancel: v.TabHref(v.Tab),
		Post: prefix + "/jobs?" + url.Values{"namespace": {d.Namespace}}.Encode(), Choices: choices, ReasonMax: maxPreserveReason,
		ReasonNote: "Why you ask, in your words. It is stored unencrypted beside the copy: no personal data, no secrets."}
	if point == "" {
		f.Gap = "No recovery point of this data set is listed, so there is none to preserve."
		return f
	}
	where := d.Namespace + "/" + d.Name
	f.Equivalents = []equivalent{
		{Tool: "Command line", Text: "yoink preserve " + where + " --cluster " + d.Cluster + " --point " + shell.Word(point) + " --reason '<why>'"},
		{Tool: "MCP (" + d.Place.Prefix() + "/mcp)", Text: mcpCall("plan_preserve", map[string]string{"namespace": d.Namespace, "dataSet": d.Name, "point": point})},
	}
	plan, err := g.planPreserve(ctx, token, preserveTarget{Namespace: d.Namespace, DataSet: d.Name, Point: point})
	if err != nil {
		_, f.Gap = answer(err)
		return f
	}
	f.Plan, f.Expires = paragraphs(plan.Text()), plan.Expires
	f.Fields = [][2]string{{"namespace", d.Namespace}, {"dataSet", d.Name}, {"kind", doPreserve}, {"point", point}, {"confirmation", plan.Confirmation}}
	return f
}

// guardedActions adds the header's actions of two calls, and the form of one the URL opens. A console that starts
// nothing, and points someone else makes, have none.
func (v *dataSetPage) guardedActions(ctx context.Context, client kubernetes.Interface, jobs Jobs, g *guarded, token string, here place, do, point string) {
	if g == nil || jobs.Origin == "" || v.Record.External {
		if do == doPreserve || do == doRecover {
			v.UnknownDo = do
		}
		return
	}
	may := mayAccess(ctx, client, authorizationv1.ResourceAttributes{Namespace: v.Record.Namespace, Verb: "create", Group: api.Group, Resource: "preservations"})
	v.Actions = append(v.Actions, actionButton{"Preserve a point", v.href(v.Tab, doPreserve, ""), may})
	// a recover needs what a restore test needs, and what the plan says
	update, _ := storeRights(ctx, client, jobs.Holders, v.Record.DataSet)
	restores := mayAccess(ctx, client, authorizationv1.ResourceAttributes{Namespace: v.Record.Namespace, Verb: "create", Group: api.Group, Resource: "restores"})
	v.Actions = append(v.Actions, actionButton{"Recover", v.href(v.Tab, doRecover, ""), restores && update.Allowed})
	switch do {
	case doPreserve:
		v.Confirm = v.preserveForm(ctx, g, token, point, here.Prefix())
	case doRecover:
		v.Confirm = v.recoverForm(ctx, g, token, point, here.Prefix())
	}
}

// guardedKind says whether a form's kind is one of the actions of two calls.
func guardedKind(kind string) bool {
	return kind == doPreserve || kind == doRecover || kind == doRecoverFinish
}

// sentFields are the fields of each kind's form, each sent once.
var sentFields = map[string][]string{
	doPreserve:      {"namespace", "dataSet", "kind", "point", "confirmation", "reason"},
	doRecover:       {"namespace", "dataSet", "kind", "point", "confirmation", "reason"},
	doRecoverFinish: {"namespace", "dataSet", "kind"},
}

// sent is the second call a form makes: exactly its fields. The handler has checked its origin and token.
func (g *guarded) sent(w http.ResponseWriter, r *http.Request, token string, here place, page *template.Template, who func(context.Context, string) viewer) {
	form := r.PostForm
	do := form.Get("kind")
	fields := sentFields[do]
	for _, field := range fields {
		if len(form[field]) != 1 {
			writeError(w, http.StatusBadRequest)
			return
		}
	}
	namespace, dataSet, point := form.Get("namespace"), form.Get("dataSet"), form.Get("point")
	query, err := url.ParseQuery(r.URL.RawQuery)
	if len(form) != len(fields) || err != nil || len(query) != 1 || len(query["namespace"]) != 1 || query.Get("namespace") != namespace {
		writeError(w, http.StatusBadRequest)
		return
	}
	next := here.dataSetHref(here.Cluster, namespace, dataSet)
	action := url.Values{"do": {do}}
	if point != "" {
		action.Set("point", point)
	}
	back := withQuery(next, action)
	switch do {
	case doPreserve:
		_, err = g.preserve(r.Context(), token, preserveTarget{Namespace: namespace, DataSet: dataSet, Point: point}, form.Get("confirmation"), form.Get("reason"))
	case doRecover:
		_, err = g.recover(r.Context(), token, recoverTarget{Namespace: namespace, DataSet: dataSet, Point: point}, form.Get("confirmation"), form.Get("reason"))
	case doRecoverFinish:
		back = withQuery(next, url.Values{"do": {doRecover}})
		_, _, err = g.finish(r.Context(), token, namespace, dataSet)
	}
	if err != nil {
		code, words := answer(err)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		_ = page.ExecuteTemplate(w, "confirm-refused", confirmRefused{
			Frame: here.frameOf("datasets", here.Cluster, namespace, nil, who(r.Context(), token)), Message: paragraphs(words), Back: back, DataSet: namespace + "/" + dataSet})
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// recoverForm shows where the data set's recover stands and, when none runs, the plan of one to a point.
func (v *dataSetPage) recoverForm(ctx context.Context, g *guarded, token, point, prefix string) *confirmForm {
	d := v.Record
	choices, point := v.pointChoices(doRecover, point)
	f := &confirmForm{Title: "Recover " + d.Name + " to a recovery point", Button: "Overwrite the live store", Cancel: v.TabHref(v.Tab),
		Post: prefix + "/jobs?" + url.Values{"namespace": {d.Namespace}}.Encode(), Choices: choices, ReasonMax: maxRecoverReason,
		ReasonNote: "Why you ask, in your words. The run shows it to everyone who may read it."}
	status, err := g.status(ctx, token, d.Namespace, d.Name)
	if err != nil {
		_, f.Gap = answer(err)
		return f
	}
	if status.Restore != nil {
		f.RunHref, f.RunLabel = v.RunHref(status.Restore.Name), "Restore "+status.Restore.Name
	}
	if status.Restore != nil && status.Restore.Unfinished || len(status.Stopped) > 0 {
		f.Status = paragraphs(status.text())
	}
	switch {
	case status.Restore != nil && status.Restore.Unfinished:
		f.Button = ""
		return f
	case status.Finishable:
		f.Button, f.NoReason, f.Choices = "Start the stopped workloads", true, nil
		f.Fields = [][2]string{{"namespace", d.Namespace}, {"dataSet", d.Name}, {"kind", doRecoverFinish}}
		return f
	case point == "":
		f.Gap = "No recovery point of this data set is listed, so there is none to recover to."
		return f
	}
	where := d.Namespace + "/" + d.Name
	f.Equivalents = []equivalent{
		{Tool: "Command line", Text: "yoink restore " + where + " --cluster " + d.Cluster + " --mode recover --point " + shell.Word(point) + " --request-name <name> --reason '<why>'"},
		{Tool: "MCP (" + d.Place.Prefix() + "/mcp)", Text: mcpCall("plan_recover", map[string]string{"namespace": d.Namespace, "dataSet": d.Name, "point": point})},
	}
	r, err := g.planRecover(ctx, token, recoverTarget{Namespace: d.Namespace, DataSet: d.Name, Point: point})
	if err != nil {
		_, f.Gap = answer(err)
		return f
	}
	f.Plan, f.Expires = paragraphs(r.text()), r.Expires
	f.Fields = [][2]string{{"namespace", d.Namespace}, {"dataSet", d.Name}, {"kind", doRecover}, {"point", point}, {"confirmation", r.Confirmation}}
	return f
}

// confirmRefused is the page of a second call the console refused.
type confirmRefused struct {
	Frame         frame
	Message       []string
	Back, DataSet string
}
