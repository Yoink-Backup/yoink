package web

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// A step container's standard error holds two writers' lines: the step program's own records, one JSON object per line
// with its step's identity (internal/procedure/step.go), and the tool's standard error, verbatim. The stored log stays
// as they wrote it; the console only shows it apart: each record as a row, the tool's lines as one block per run of
// them, and a kept log's cut as a divider. steplog.js classifies a live log's new lines the same way, and
// testdata/step-logs.json holds the cases both agree on.

// logField is one field of a record beyond its time, level and message, in the record's order: a string as it is,
// any other value as its JSON.
type logField struct{ Key, Value string }

// logLine is one line of a step's log as the console classifies it: the step program's record, the tool's text, or
// the cut marker of a kept log.
type logLine struct {
	Kind string
	// a record's time, level, message and other fields
	Time           metav1.Time
	Level, Message string
	Fields         []logField
	// the tool's text, the line as it is
	Text string
	// the bytes a kept log's cut left out
	CutBytes int64
}

// recordKeys are the keys every record of the step program has: slog's own and the step's identity.
var recordKeys = []string{"time", "level", "msg", "stepDigest", "phase", "step"}

// cutMarker is the line a kept log has where the platform cut its middle (internal/coordinator/logs.go).
var cutMarker = regexp.MustCompile(`^\[… (\d+) bytes cut …\]$`)

// classifyLogLine says what one line of a step's log is. Only an object with every key of the step program's records,
// a time that is one and a step's identity is a record; anything else, a tool's own JSON included, is the tool's.
func classifyLogLine(line string) logLine {
	if m := cutMarker.FindStringSubmatch(line); m != nil {
		n, _ := strconv.ParseInt(m[1], 10, 64)
		return logLine{Kind: "cut", CutBytes: n}
	}
	tool := logLine{Kind: "tool", Text: line}
	if !strings.HasPrefix(line, "{") {
		return tool
	}
	fields, ok := objectFields(line)
	if !ok {
		return tool
	}
	values := map[string]json.RawMessage{}
	for _, f := range fields {
		values[f.key] = f.raw
	}
	for _, key := range recordKeys {
		if _, found := values[key]; !found {
			return tool
		}
	}
	var at, level, msg, digest, phase string
	var step float64
	decode := func(raw json.RawMessage, into any) bool {
		return string(raw) != "null" && json.Unmarshal(raw, into) == nil
	}
	if !decode(values["time"], &at) || !decode(values["level"], &level) || !decode(values["msg"], &msg) ||
		!decode(values["stepDigest"], &digest) || !decode(values["phase"], &phase) || !decode(values["step"], &step) {
		return tool
	}
	when, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return tool
	}
	r := logLine{Kind: "record", Time: metav1.NewTime(when), Level: level, Message: msg}
	for _, f := range fields {
		switch f.key {
		case "time", "level", "msg":
			continue
		}
		var s string
		if !decode(f.raw, &s) {
			var compact bytes.Buffer
			_ = json.Compact(&compact, f.raw)
			s = compact.String()
		}
		r.Fields = append(r.Fields, logField{f.key, s})
	}
	return r
}

type rawField struct {
	key string
	raw json.RawMessage
}

// objectFields are a JSON object's fields in their order, or false for anything but one object.
func objectFields(line string) ([]rawField, bool) {
	d := json.NewDecoder(strings.NewReader(line))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var fields []rawField
	for d.More() {
		t, err := d.Token()
		key, isKey := t.(string)
		if err != nil || !isKey {
			return nil, false
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			return nil, false
		}
		fields = append(fields, rawField{key, raw})
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, false // more after the object
	}
	return fields, true
}

// logEntry is one entry of a step log's view: a record, a block of the tool's consecutive lines with the program the
// step program last said it started, or a cut.
type logEntry struct {
	logLine
	Program string
	// Cut is the bytes a cut left out, in words
	Cut string
}

// LevelPill is a record's level in the pill of its tone.
func (e logEntry) LevelPill() pill {
	word := strings.ToUpper(e.Level)
	tone := map[string]string{"ERROR": "fail", "WARN": "warn", "WARNING": "warn"}[word]
	if tone == "" {
		tone = "off"
	}
	if word == "" {
		return pill{Tone: tone, Word: "Note"}
	}
	return pill{Tone: tone, Word: word[:1] + strings.ToLower(word[1:])}
}

type stepLogView struct {
	Entries []logEntry
	Program string // the last named program, used by the live stream
}

// LogView groups the step log for display. Live lines start with the cluster timestamp.
// Invalid UTF-8 is replaced in the display.
func (s stepView) LogView() stepLogView {
	var view stepLogView
	if s.Log == "" {
		return view
	}
	log := strings.ToValidUTF8(s.Log, "�")
	var toolLines []string
	flushTool := func() {
		if len(toolLines) > 0 {
			view.Entries = append(view.Entries, logEntry{
				logLine: logLine{Kind: "tool", Text: strings.Join(toolLines, "\n")}, Program: view.Program,
			})
			toolLines = toolLines[:0]
		}
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(log, "\n"), "\n") {
		if !s.Kept {
			if stamp, rest, found := strings.Cut(line, " "); found {
				if _, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
					line = rest
				}
			}
		}
		l := classifyLogLine(line)
		if l.Kind == "tool" {
			toolLines = append(toolLines, l.Text)
			continue
		}
		flushTool()
		entry := logEntry{logLine: l}
		if l.Kind == "cut" {
			entry.Cut = api.ByteSize(l.CutBytes)
		} else {
			for _, f := range l.Fields {
				if f.Key == "program" {
					view.Program = f.Value
				}
			}
		}
		view.Entries = append(view.Entries, entry)
	}
	flushTool()
	return view
}
