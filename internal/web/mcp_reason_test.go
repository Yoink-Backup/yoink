package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

func TestMCPToolsAskForAReasonWhereAPersonMustGiveOne(t *testing.T) {
	var got []jobRequest
	h := mcpServer{[]*clusterTools{{cluster: "cell", start: func(_ context.Context, _ string, req jobRequest) (string, int) {
		got = append(got, req)
		return "r", http.StatusCreated
	}}}}
	call := func(body string) string {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer staff-operator")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	var listed struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Required []string `json:"required"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(call(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)), &listed); err != nil {
		t.Fatal(err)
	}
	required := map[string][]string{}
	for _, tool := range listed.Result.Tools {
		required[tool.Name] = tool.InputSchema.Required
	}
	if !slices.Contains(required["request_point_beside"], "reason") ||
		slices.Contains(required["start_backup"], "reason") || slices.Contains(required["request_point_drill"], "point") ||
		fmt.Sprint(required["stop_run"]) != "[namespace run]" {
		t.Fatalf("required arguments: %v", required)
	}
	for _, gone := range []string{"start_restore_drill", "start_restore_beside", "prepare_restore_switch", "confirm_restore_switch"} {
		if _, listed := required[gone]; listed {
			t.Errorf("the earlier engine's online restore tool %s is listed", gone)
		}
	}
	for _, reason := range []string{``, `,"reason":"  "`} {
		if out := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"request_point_beside","arguments":{"namespace":"shop","dataSet":"orders","point":"p","requestName":"copy"` + reason + `}}}`); !strings.Contains(out, "needs the person's reason") || len(got) != 0 {
			t.Fatalf("a restore beside without a reason: %s", out)
		}
	}
	out := call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"request_point_drill","arguments":{"namespace":"shop","dataSet":"orders","requestName":"check","reason":"after the upgrade"}}}`)
	if strings.Contains(out, "requestedPoint") || !strings.Contains(out, "newest sealed point") {
		t.Fatalf("a restore test of the newest point names no empty point: %s", out)
	}
	if len(got) != 1 || got[0].Point != "" || got[0].RequestName != "check" || got[0].Reason != "after the upgrade" {
		t.Fatalf("a restore test of the newest point with a reason: %+v", got)
	}
}

func TestAJobThatNeedsAReasonIsABadRequestWithoutOne(t *testing.T) {
	start := manualJobs("cell", "", nil, func(string) *http.Client { return nil }, false)
	if _, code := start(context.Background(), "token", jobRequest{Namespace: "shop", DataSet: "orders", Kind: requestPointBeside, Point: "p", RequestName: "copy"}); code != http.StatusBadRequest {
		t.Fatalf("a point restore beside without a reason: %d", code)
	}
}

// Every form takes the person's reason, and exactly the one that restores beside the live data requires it: the form
// marks the field required and the browser refuses to send it empty.
func TestTheFormThatRestoresBesideRequiresAReason(t *testing.T) {
	v := &dataSetPage{Record: dataSetRecord{DataSet: statusview.DataSet{Namespace: "shop", Name: "orders"}}}
	for kind, required := range map[string]bool{doBackup: false, doTest: false, doBeside: true} {
		f := v.dataSetAction(kind, "", map[string]actionRight{}, "", nil, nil)
		if !f.Reason || f.ReasonRequired != required {
			t.Errorf("the form of %s: reason %t, required %t; want it required: %t", kind, f.Reason, f.ReasonRequired, required)
		}
		if restores := kind != doBackup; (len(f.Choices) == 2) != restores {
			t.Errorf("the form of %s offers %d restores to choose from", kind, len(f.Choices))
		}
		for _, c := range f.Choices {
			if want := map[string]string{testTitle: doTest, besideTitle: doBeside}[c.Title]; c.Current != (want == kind) || !strings.Contains(c.Href, "do="+want) || c.What == "" {
				t.Errorf("the form of %s: choice %+v", kind, c)
			}
		}
	}
	raw, err := os.ReadFile("dataset.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`<span class="field-flag">{{if $f.ReasonRequired}}required{{else}}optional{{end}}</span>`,
		`name="reason" maxlength="1024" autocomplete="off" aria-describedby="action-reason-hint"{{if $f.ReasonRequired}} required{{end}}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the action form lacks %s", want)
		}
	}
}

// A reason of the most characters the CRDs allow fits a request, however it is encoded.
func TestTheLongestReasonFitsARequest(t *testing.T) {
	var got []jobRequest
	h := jobHandler(func(_ context.Context, _ string, req jobRequest) (string, int) {
		got = append(got, req)
		return "r", http.StatusCreated
	}, "", place{}, nil, nil)
	reason := strings.Repeat(`\u00e4`, 1024) // a thousand umlauts, escaped as JSON may
	r := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(`{"namespace":"shop","dataSet":"orders","kind":"request-point-beside","point":"p","requestName":"copy","reason":"`+reason+`"}`))
	r.Header.Set("Authorization", "Bearer staff-operator")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusCreated || len(got) != 1 || utf8.RuneCountInString(got[0].Reason) != 1024 {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	start := manualJobs("cell", "", nil, func(string) *http.Client { return nil }, false)
	if _, code := start(context.Background(), "token", jobRequest{Namespace: "shop", DataSet: "orders", Kind: requestPointBeside, Point: "p", RequestName: "copy", Reason: strings.Repeat("x", 1025)}); code != http.StatusBadRequest {
		t.Fatalf("a reason of 1025 characters: %d", code)
	}
}

// The tool calls a form offers to copy name their cluster, which the console's one MCP server needs.
func TestAFormNamesTheMCPServerThatTakesItsToolCall(t *testing.T) {
	for _, at := range []place{{Cluster: "alpha"}, {Fleet: true, Cluster: "alpha"}} {
		v := &dataSetPage{Record: dataSetRecord{DataSet: statusview.DataSet{Namespace: "shop", Name: "orders"}, Cluster: "alpha", Place: at}}
		for _, kind := range []string{doBackup, doTest, doBeside} {
			f := v.dataSetAction(kind, "", map[string]actionRight{}, "", nil, nil)
			if !slices.ContainsFunc(f.Equivalents, func(e equivalent) bool {
				return e.Tool == "MCP (/mcp)" && strings.Contains(e.Text, `{"cluster": "alpha", "namespace": "shop"`)
			}) {
				t.Errorf("%s of %+v: %+v", kind, at, f.Equivalents)
			}
		}
	}
}
