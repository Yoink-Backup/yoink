package web

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// logVector is one line of testdata/step-logs.json and what the console makes of it, which steplog.js must make of it
// too (tests/browser/test_step_logs.py).
type logVector struct {
	Name, Line, Kind, Time, Level, Message string
	Fields                                 [][2]string
	Cut                                    int64
}

func logVectors(t *testing.T) []logVector {
	t.Helper()
	raw, err := os.ReadFile("testdata/step-logs.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []logVector
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	return vectors
}

// Each line of a step's log is either one of the step program's own records or the tool's output, whatever it looks
// like; the cut marker of a kept log is a line of its own.
func TestEachStepLogLineIsTheStepProgramsRecordOrTheToolsOutput(t *testing.T) {
	for _, v := range logVectors(t) {
		got := classifyLogLine(v.Line)
		if got.Kind != v.Kind {
			t.Errorf("%s: kind %q, want %q", v.Name, got.Kind, v.Kind)
			continue
		}
		switch v.Kind {
		case "record":
			want, _ := time.Parse(time.RFC3339Nano, v.Time)
			fields := make([][2]string, 0, len(got.Fields))
			for _, f := range got.Fields {
				fields = append(fields, [2]string{f.Key, f.Value})
			}
			if !got.Time.Time.Equal(want) || got.Level != v.Level || got.Message != v.Message || !reflect.DeepEqual(fields, v.Fields) {
				t.Errorf("%s: %+v", v.Name, got)
			}
		case "cut":
			if got.CutBytes != v.Cut {
				t.Errorf("%s: cut %d, want %d", v.Name, got.CutBytes, v.Cut)
			}
		case "tool":
			if got.Text != v.Line {
				t.Errorf("%s: text %q, want the line unchanged", v.Name, got.Text)
			}
		}
	}
}

// A log groups the tool's consecutive lines into one block named after the program the step program last started,
// keeps the records and the cut apart, and replaces bytes that are no UTF-8 instead of dropping the line.
func TestAStepLogGroupsTheToolsLinesUnderItsProgram(t *testing.T) {
	record := func(msg, extra string) string {
		return `{"time":"2026-11-30T00:01:02Z","level":"INFO","msg":"` + msg + `","stepDigest":"d","phase":"verify","step":2` + extra + `}`
	}
	log := strings.Join([]string{
		"before any record",
		record("native command started", `,"program":"psql","argc":3`),
		"",
		"  table orders",
		"",
		`{"level":"info","msg":"the tool's own JSON"}`,
		"bad \xff byte",
		"[… 42 bytes cut …]",
		"after the cut",
		record("native command finished", `,"program":"psql","exitCode":0`),
	}, "\n") + "\n"
	entries := (stepView{Log: log, Kept: true}).LogView().Entries
	var kinds []string
	for _, e := range entries {
		kinds = append(kinds, e.Kind)
	}
	if want := []string{"tool", "record", "tool", "cut", "tool", "record"}; !reflect.DeepEqual(kinds, want) {
		t.Fatalf("kinds %v, want %v", kinds, want)
	}
	if entries[0].Program != "" || entries[2].Program != "psql" || entries[4].Program != "psql" {
		t.Errorf("programs %q %q %q", entries[0].Program, entries[2].Program, entries[4].Program)
	}
	if want := "\n  table orders\n\n{\"level\":\"info\",\"msg\":\"the tool's own JSON\"}\nbad \uFFFD byte"; entries[2].Text != want {
		t.Errorf("block %q, want %q", entries[2].Text, want)
	}
	if entries[3].Cut != "42 bytes" {
		t.Errorf("cut %q", entries[3].Cut)
	}
}

// A live log's lines carry the time the cluster read them before their text: the view reads the line after it, and
// the raw log keeps it.
func TestALiveLogsLinesAreClassifiedAfterTheirTimestamp(t *testing.T) {
	log := "2026-11-30T00:01:02.123456789Z {\"time\":\"2026-11-30T00:01:02Z\",\"level\":\"WARN\",\"msg\":\"slow\",\"stepDigest\":\"d\",\"phase\":\"capture\",\"step\":1}\n" +
		"2026-11-30T00:01:03.000000001Z 2026-11-30 tool line with its own date\n"
	entries := (stepView{Log: log}).LogView().Entries
	if len(entries) != 2 || entries[0].Kind != "record" || entries[0].Level != "WARN" || entries[1].Text != "2026-11-30 tool line with its own date" {
		t.Fatalf("%+v", entries)
	}
	// without the cluster's times, a line is the tool's as it stands
	if kept := (stepView{Log: log, Kept: true}).LogView().Entries; len(kept) != 1 || kept[0].Kind != "tool" {
		t.Fatalf("%+v", kept)
	}
}

// The view of a step's log renders its records as rows with the level's pill, the tool's lines as one block with its
// step and program, text verbatim but escaped for the page, and the cut as a divider; the raw log stays beside it.
func TestTheStepLogViewRendersRecordsToolBlocksAndTheCut(t *testing.T) {
	log := `{"time":"2026-11-30T00:01:02Z","level":"ERROR","msg":"native command started","stepDigest":"d","phase":"verify","step":2,"program":"psql","argc":3}` + "\n" +
		"<script>alert(1)</script>   x\n[… 9 bytes cut …]\n"
	s := stepView{RunStep: statusview.RunStep{Number: 2}, Log: log, Kept: true, LogPod: "pod-1", LogContainer: "step"}
	var out bytes.Buffer
	if err := pages(fleetPlace).ExecuteTemplate(&out, "step-log", map[string]any{"Step": s, "Raw": false, "Toggle": "?logs=raw#step-2"}); err != nil {
		t.Fatal(err)
	}
	page := out.String()
	for _, want := range []string{
		`<span class="badge fail">Error</span>`, `native command started`, `<span class="log-field"><span class="log-key">program</span> psql</span>`,
		`data-program="psql"`, `Step 2 · <code>psql</code>`, `&lt;script&gt;alert(1)&lt;/script&gt;   x`, `class="log-cut"`, `9 bytes cut`,
		`<pre class="log" tabindex="0" aria-label="Log of step 2" data-key="log-pod-1/step" hidden>`, `href="?logs=raw#step-2"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the view lacks %s:\n%s", want, page)
		}
	}
	if strings.Contains(page, "<script>") {
		t.Error("the tool's text reached the page unescaped")
	}
}

func BenchmarkRenderKeptStepLog(b *testing.B) {
	s := stepView{Kept: true, Log: strings.Repeat("copying the next batch\n", 4096)}
	data := map[string]any{"Step": s, "Raw": false, "Toggle": "?logs=raw"}
	page := pages(fleetPlace)
	b.ReportAllocs()
	for b.Loop() {
		if err := page.ExecuteTemplate(io.Discard, "step-log", data); err != nil {
			b.Fatal(err)
		}
	}
}
