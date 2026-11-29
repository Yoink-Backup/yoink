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
)

func TestMCPToolsAskForAReasonWhereAPersonMustGiveOne(t *testing.T) {
	var got []jobRequest
	h := statusMCP(nil, func(_ context.Context, _ string, req jobRequest) (string, int) {
		got = append(got, req)
		return "r", http.StatusCreated
	})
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
		t.Fatalf("a drill of the newest point names no empty point: %s", out)
	}
	if len(got) != 1 || got[0].Point != "" || got[0].RequestName != "check" || got[0].Reason != "after the upgrade" {
		t.Fatalf("a drill of the newest point with a reason: %+v", got)
	}
}

func TestAJobThatNeedsAReasonIsABadRequestWithoutOne(t *testing.T) {
	start := manualJobs("cell", "", nil, func(string) *http.Client { return nil }, false)
	if _, code := start(context.Background(), "token", jobRequest{Namespace: "shop", DataSet: "orders", Kind: requestPointBeside, Point: "p", RequestName: "copy"}); code != http.StatusBadRequest {
		t.Fatalf("a point restore beside without a reason: %d", code)
	}
}

// Every console form that can restore beside the live data asks for the person's reason.
func TestEveryFormThatRestoresBesideAsksForAReason(t *testing.T) {
	forms := 0
	for _, page := range []string{"records.html"} {
		raw, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, form := range strings.Split(string(raw), "<form")[1:] {
			form, _, _ = strings.Cut(form, "</form>")
			if strings.Contains(form, `value="`+requestPointBeside+`"`) {
				forms++
				if !strings.Contains(form, `name="reason"`) {
					t.Errorf("a form of %s restores beside without a reason field", page)
				}
			}
		}
	}
	if forms != 1 {
		t.Fatalf("want the point restore form of the data sets, found %d", forms)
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
