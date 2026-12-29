package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/report"
	"github.com/Yoink-Backup/yoink/internal/statusview"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

// The formats of the commands that print what they read.
const (
	formatText     = "text"
	formatJSON     = "json"
	formatMarkdown = "markdown"
)

// formatFlag adds --format, which takes one of formats.
func formatFlag(fs *flag.FlagSet, formats ...string) *string {
	var format string
	names := strings.Join(formats[:len(formats)-1], ", ") + " or " + formats[len(formats)-1]
	fs.Func("format", names+" (default: text on a terminal, else json)", func(value string) error {
		if !slices.Contains(formats, value) {
			return fmt.Errorf("expected %s", names)
		}
		format = value
		return nil
	})
	return &format
}

// chosenFormat is the format asked for, else text for a person at a terminal and JSON for a program that reads out.
func chosenFormat(format string, out io.Writer) string {
	if format != "" {
		return format
	}
	if terminal.Interactive(out) {
		return formatText
	}
	return formatJSON
}

// status prints the registered DataSets and retained Restores the caller may list.
func status(ctx context.Context, cluster, kubeconfig, kubeContext, namespace, format string, out, errOut io.Writer, connect Connect) int {
	if cluster == "" {
		return misuse(errOut, "status", errNoCluster)
	}
	env, err := connect(ctx, cluster, kubeconfig, kubeContext)
	if err != nil {
		return fail(errOut, err)
	}
	view, err := statusview.ReadStatus(ctx, env.Dyn, cluster, namespace)
	if err != nil {
		return fail(errOut, err)
	}
	if chosenFormat(format, out) == formatText {
		_, err = io.WriteString(out, statusText(view, env.Now(), terminal.For(out)))
	} else {
		err = terminal.JSON(out).Encode(view)
	}
	if err != nil {
		return fail(errOut, err)
	}
	return ExitOK
}

func count(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}

func title(b *strings.Builder, s terminal.Style, text string) {
	b.WriteString("\n" + s.Paint(terminal.Heading, text) + "\n")
}

// scopeLine names what an output covers.
func scopeLine(s terminal.Style, cluster, namespace, rest string) string {
	scope := "Cluster " + cluster
	if namespace != "" {
		scope += ", namespace " + namespace
	}
	return s.Paint(terminal.Heading, terminal.Clean(scope)) + ": " + rest + "\n"
}

func ago(t *metav1.Time, now time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return terminal.Duration(now.Sub(t.Time)) + " ago"
}

func due(run *api.NextRun, now time.Time) string {
	if run == nil {
		return ""
	}
	if left := run.At.Sub(now); left > 0 {
		return "in " + terminal.Duration(left)
	}
	return "due"
}

// nextBackup is when a data set's next backup is due, or that none is because no schedule starts one.
func nextBackup(schedule api.ScheduleStatus, now time.Time) string {
	if schedule.OnDemand {
		return "on demand"
	}
	return due(schedule.NextBackup, now)
}

// phaseTone is a run's phase as people read it; an unfinished one has no tone.
func phaseTone(phase string) terminal.Tone {
	switch phase {
	case api.Succeeded:
		return terminal.Good
	case api.Failed:
		return terminal.Bad
	case api.RunStopped:
		return terminal.Caution
	}
	return terminal.Plain
}

// stateTone is an enrollment state: registered, not enrolled on purpose, or something that keeps the data unprotected.
func stateTone(state string) terminal.Tone {
	switch state {
	case "Registered", "WouldRegister", enrollment.ExternalObserved:
		return terminal.Good
	case "Disabled", enrollment.ObservedOnly:
		return terminal.Dim
	}
	return terminal.Caution
}

// statusText is the inventory for a person: the data sets with their newest finished restore and next backup, the
// retained Restores, and what needs attention in plain words.
func statusText(v statusview.Status, now time.Time, s terminal.Style) string {
	var b strings.Builder
	b.WriteString(scopeLine(s, v.Cluster, v.Namespace, count(len(v.DataSets), "data set")+", "+count(len(v.Restores), "retained restore")))
	var notes []string
	note := func(name, text string) { notes = append(notes, name+": "+text) }
	if len(v.DataSets) > 0 {
		title(&b, s, "Data sets")
		table := terminal.Table{Header: []string{"DATA SET", "STATE", "TIER", "NEXT BACKUP", "LAST RESTORE", "STORED"}}
		for _, d := range v.DataSets {
			name := d.Namespace + "/" + d.Name
			var state, last terminal.Cell
			if d.Binding != nil {
				state = terminal.Cell{Text: d.Binding.State, Tone: stateTone(d.Binding.State)}
			}
			if n := len(d.Finished); n > 0 {
				f := d.Finished[n-1]
				last = terminal.Cell{Text: strings.TrimSpace(f.Phase + " " + ago(f.Finished, now)), Tone: phaseTone(f.Phase)}
			}
			stored := ""
			if d.Storage != nil {
				stored = store.BytesText(d.Storage.StoredBytes)
				if d.Storage.CaptureRefused != "" {
					note(name, "captures are refused: "+d.Storage.CaptureRefused)
				}
			} else if d.ExternalPoints != nil && d.ExternalPoints.StoredBytes > 0 {
				stored = store.BytesText(d.ExternalPoints.StoredBytes)
			}
			if d.ExternalPoints != nil && d.ExternalPoints.ListError != "" {
				note(name, "the newest listing of its external points failed: "+d.ExternalPoints.ListError)
			}
			if r := d.Schedule.RefusedBackup; r != nil {
				note(name, "the scheduled backup was refused: "+r.Message)
			}
			if r := d.Schedule.RefusedRestoreTest; r != nil {
				note(name, "the scheduled restore test was refused: "+r.Message)
			}
			table.Add(terminal.Cell{Text: name}, state, terminal.Cell{Text: d.Tier}, terminal.Cell{Text: nextBackup(d.Schedule, now)}, last, terminal.Cell{Text: stored})
		}
		b.WriteString(table.Render(s))
	}
	if len(v.Restores) > 0 {
		title(&b, s, "Retained restores")
		table := terminal.Table{Header: []string{"RESTORE", "DATA SET", "MODE", "PHASE", "REQUESTED"}}
		for _, r := range v.Restores {
			phase := cmp.Or(r.Phase, "Pending")
			table.Add(terminal.Cell{Text: r.Namespace + "/" + r.Name}, terminal.Cell{Text: r.DataSet}, terminal.Cell{Text: r.Mode},
				terminal.Cell{Text: phase, Tone: phaseTone(phase)}, terminal.Cell{Text: ago(&r.Created, now)})
			if r.Explanation != nil {
				note(r.Namespace+"/"+r.Name, r.Explanation.Summary+" "+r.Explanation.Action)
			}
		}
		b.WriteString(table.Render(s))
	}
	if len(notes) > 0 {
		title(&b, s, "Needs attention")
		for _, n := range notes {
			hanging(&b, s, terminal.Clean(n))
		}
	}
	return b.String()
}

// hanging writes a list's entry, its further lines indented below the first.
func hanging(b *strings.Builder, s terminal.Style, text string) {
	for i, line := range terminal.Wrap(text, s.Prose()-4) {
		b.WriteString([]string{"  - ", "    "}[min(i, 1)] + line + "\n")
	}
}

// enrollmentText is the preview for a person: what registration decides for each subject.
func enrollmentText(r enrollment.PreviewReport, s terminal.Style) string {
	var b strings.Builder
	b.WriteString(scopeLine(s, r.Cluster, "", count(len(r.Results), "subject")+" selected; nothing was changed"))
	if r.ProposedPolicy != "" {
		b.WriteString("With the proposed policy " + r.ProposedPolicy + "\n")
	}
	if len(r.Results) > 0 {
		b.WriteString("\n")
		table := terminal.Table{Header: []string{"SUBJECT", "KIND", "STATE", "TIER", "POLICY", "DATA SET"}}
		for _, x := range r.Results {
			table.Add(terminal.Cell{Text: x.Namespace + "/" + x.SubjectName}, terminal.Cell{Text: x.SubjectKind},
				terminal.Cell{Text: x.State, Tone: stateTone(x.State)}, terminal.Cell{Text: x.Tier}, terminal.Cell{Text: x.Policy}, terminal.Cell{Text: x.Name})
		}
		b.WriteString(table.Render(s))
	}
	if !r.BindingAPIServed || len(r.Unserved) > 0 {
		title(&b, s, "Needs attention")
		if !r.BindingAPIServed {
			hanging(&b, s, "The cluster does not serve the v1alpha2 DataSet kind.")
		}
		for _, kind := range r.Unserved {
			hanging(&b, s, terminal.Clean("The cluster does not serve the subject kind "+kind+"."))
		}
	}
	return b.String()
}

// controlNames are the report's controls in words.
var controlNames = map[string]string{
	report.ControlRegistered:  "registered under a tier",
	report.ControlFreshness:   "newest point's age",
	report.ControlRetention:   "retention and locks",
	report.ControlCopies:      "independent copies",
	report.ControlRestoreTest: "restore test",
}

// verdict is a status of the report in words.
func verdict(status report.Status) terminal.Cell {
	switch status {
	case report.Compliant:
		return terminal.Cell{Text: "compliant", Tone: terminal.Good}
	case report.NonCompliant:
		return terminal.Cell{Text: "non-compliant", Tone: terminal.Bad}
	case report.Insufficient:
		return terminal.Cell{Text: "insufficient data", Tone: terminal.Caution}
	}
	return terminal.Cell{Text: string(status)}
}

// reportText is the report's verdicts and reasons for a person; the evidence is in the JSON and Markdown forms.
func reportText(r report.Report, s terminal.Style) string {
	var b strings.Builder
	b.WriteString(scopeLine(s, r.Cluster, r.Scope.Namespace, fmt.Sprintf("%d compliant, %d non-compliant, %d with insufficient data, %d not assessed",
		r.Summary.Compliant, r.Summary.NonCompliant, r.Summary.InsufficientData, r.Summary.NotAssessed)))
	fmt.Fprintf(&b, "Generated %s by yoink %s\n", r.GeneratedAt.Format(time.RFC3339), r.Program)
	for _, d := range r.DataSets {
		v := verdict(d.Status)
		b.WriteString("\n" + s.Paint(terminal.Heading, terminal.Clean(d.Namespace+"/"+d.Name)) + "  " + s.Paint(v.Tone, v.Text) + "\n")
		for _, c := range d.Controls {
			v := verdict(c.Status)
			fmt.Fprintf(&b, "  %-23s  %s\n", cmp.Or(controlNames[c.ID], c.ID), s.Paint(v.Tone, v.Text))
			if c.Status == report.Compliant {
				continue
			}
			for _, line := range terminal.Wrap(terminal.Clean(c.Reason), s.Prose()-6) {
				b.WriteString("      " + line + "\n")
			}
		}
	}
	if len(r.NotAssessed) > 0 {
		title(&b, s, "Not assessed")
		for _, x := range r.NotAssessed {
			hanging(&b, s, terminal.Clean(x.Namespace+"/"+x.Name+": "+x.Reason))
		}
	}
	if slices.ContainsFunc(r.Sources, func(x report.Source) bool { return x.Error != "" }) {
		title(&b, s, "Could not be read")
		for _, x := range r.Sources {
			if x.Error != "" {
				hanging(&b, s, terminal.Clean(x.Name+": "+x.Error))
			}
		}
	}
	b.WriteString("\nThe evidence is in " + s.Paint(terminal.Command, "--format markdown") + " and " + s.Paint(terminal.Command, "--format json") + ".\n")
	return b.String()
}
