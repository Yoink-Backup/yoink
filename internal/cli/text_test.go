package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/statusview"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

func TestStatusTextShowsEachDataSetAndWhatNeedsAttention(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(d)); return &t }
	view := statusview.Status{Cluster: "east", DataSets: []statusview.DataSet{{
		Namespace: "shop", Name: "orders", Tier: "t2", Binding: &statusview.ProcedureBinding{State: "Registered"},
		Schedule: api.ScheduleStatus{NextBackup: &api.NextRun{At: *at(2 * time.Hour)}},
		Finished: []statusview.FinishedRestore{{Phase: api.Failed}, {Phase: api.Succeeded, Finished: at(-26 * time.Hour)}},
		Storage:  &statusview.Storage{StoredBytes: 3 << 30, CaptureRefused: "the quota is full"},
	}, {Namespace: "shop", Name: "carts"}, {
		Namespace: "shop", Name: "drafts", Tier: "t2", Binding: &statusview.ProcedureBinding{State: "Registered"},
		Schedule: api.ScheduleStatus{OnDemand: true},
	}}, Restores: []statusview.Restore{{
		Namespace: "shop", Name: "drill-1", DataSet: "orders", Mode: "drill", Phase: api.Failed, Created: *at(-time.Hour),
		Explanation: &failure.Explanation{Summary: "It ran out of memory.", Action: "Raise the limit."},
	}}}
	want := `Cluster east: 3 data sets, 1 retained restore

Data sets
DATA SET     STATE       TIER  NEXT BACKUP  LAST RESTORE        STORED
shop/orders  Registered  t2    in 2h        Succeeded 1d2h ago  3.0 GiB
shop/carts   -           -     -            -                   -
shop/drafts  Registered  t2    on demand    -                   -

Retained restores
RESTORE       DATA SET  MODE   PHASE   REQUESTED
shop/drill-1  orders    drill  Failed  1h ago

Needs attention
  - shop/orders: captures are refused: the quota is full
  - shop/drill-1: It ran out of memory. Raise the limit.
`
	if got := statusText(view, now, terminal.Style{}); got != want {
		t.Errorf("got\n%s", got)
	}
}

func TestEnrollmentTextNamesEveryDecisionAndUnservedKind(t *testing.T) {
	got := enrollmentText(enrollment.PreviewReport{Cluster: "east", ProposedPolicy: "all", BindingAPIServed: true, Unserved: []string{"example.org/v1 Widget"},
		Results: []enrollment.Result{{Namespace: "shop", Name: "orders", State: "WouldRegister", SubjectKind: "Database", SubjectName: "orders-db", Policy: "all", Tier: "t2"}}}, terminal.Style{})
	want := `Cluster east: 1 subject selected; nothing was changed
With the proposed policy all

SUBJECT         KIND      STATE          TIER  POLICY  DATA SET
shop/orders-db  Database  WouldRegister  t2    all     orders

Needs attention
  - The cluster does not serve the subject kind example.org/v1 Widget.
`
	if got != want {
		t.Errorf("got\n%s", got)
	}
}

func TestReportTextGivesTheVerdictAndTheReasonsOfWhatDoesNotHold(t *testing.T) {
	_, _, connect := reportCluster(response{body: []byte(`{"polled":"2029-12-31T23:59:00Z","dataSets":{}}`)})
	var out, errs bytes.Buffer
	code := Report(t.Context(), []string{"--cluster", "lab", "--format", "text"}, &out, &errs, connect, "1.2.3")
	if code != 3 {
		t.Fatalf("exit %d: %s", code, &errs)
	}
	for _, want := range []string{"Cluster lab: 0 compliant, 1 non-compliant", "\nshop/orders  non-compliant\n", "\n  registered under a tier  non-compliant\n      ", "--format markdown"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, &out)
		}
	}
}

// Asking for help is no error: it goes to standard output. A wrong command line names its problem first and does not
// bury it below every option.
func TestHelpAndMisuse(t *testing.T) {
	for _, command := range append(Commands, "report") {
		main := func(args ...string) (int, string, string) {
			var out, errs bytes.Buffer
			if command == "report" {
				code := Report(t.Context(), args, &out, &errs, failConnect, "1.2.3")
				return code, out.String(), errs.String()
			}
			code := Main(t.Context(), append([]string{command}, args...), &out, &errs, failConnect)
			return code, out.String(), errs.String()
		}
		if code, out, errs := main("-h"); code != ExitOK || errs != "" || !strings.Contains(out, "\nOptions\n") || !strings.Contains(out, "--cluster <text>") {
			t.Errorf("%s -h: exit %d, stdout %q, stderr %q", command, code, out, errs)
		}
		if code, out, errs := main("--nonsense"); code != ExitUsage || out != "" || strings.Count(errs, "\n") > 6 ||
			!strings.HasPrefix(errs, "yoink: flag provided but not defined: -nonsense\n") || !strings.Contains(errs, "usage: yoink "+command) {
			t.Errorf("%s --nonsense: exit %d, stdout %q, stderr %q", command, code, out, errs)
		}
	}
}
