package externalpoints

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// MaxOutput bounds a list step's standard output: a listing of some thousand points is a few megabytes.
const MaxOutput = 64 << 20

// StepPlan is what one list step's container runs: the tool's argument vector, the variables it adds to the
// container's environment, and the file under the work directory its standard output becomes.
type StepPlan struct {
	Exec   []string          `json:"exec"`
	Env    map[string]string `json:"env,omitempty"`
	Stdout string            `json:"stdout"`
}

// RunStep runs a list step's tool and keeps its standard output as the plan's file under work, whole and only when
// the tool succeeded; the tool's standard error goes to stderr. It never replaces a file.
func RunStep(ctx context.Context, plan StepPlan, work string, stderr io.Writer) error {
	if len(plan.Exec) == 0 || plan.Exec[0] == "" {
		return errors.New("the list step names no command")
	}
	name, err := workFile(plan.Stdout)
	if err != nil {
		return err
	}
	target := filepath.Join(work, name)
	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("%s exists already", plan.Stdout)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".list-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	cmd := exec.CommandContext(ctx, plan.Exec[0], plan.Exec[1:]...)
	cmd.Env = os.Environ()
	for k, v := range plan.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out := &limited{w: tmp, left: MaxOutput}
	cmd.Stdout, cmd.Stderr = out, stderr
	if err := cmd.Run(); err != nil {
		if out.over {
			return fmt.Errorf("%s printed more than %d bytes", plan.Exec[0], MaxOutput)
		}
		return fmt.Errorf("%s: %w", plan.Exec[0], err)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// workFile is a file's clean path below the work directory, from its name there or its path under /work.
func workFile(name string) (string, error) {
	name = strings.TrimPrefix(name, "/work/")
	if name == "" || !filepath.IsLocal(name) {
		return "", fmt.Errorf("%q is no file of the work directory", name)
	}
	return name, nil
}

// limited writes at most left bytes and fails the write that exceeds them.
type limited struct {
	w    io.Writer
	left int64
	over bool
}

func (l *limited) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		l.over = true
		return 0, errors.New("output limit exceeded")
	}
	l.left -= int64(len(p))
	return l.w.Write(p)
}

// Report maps the files the list steps left under work to a listing and writes it as the listing's report: one JSON
// line per point, one per schedule and a last line that counts and digests the lines before it, so a reader tells a
// whole report from one cut short. It is the list Job's result, which the coordinator reads from the container's log.
func Report(m Mapping, work string, w io.Writer) error {
	files := map[string][]byte{}
	names := []string{m.Points.From}
	if m.Schedule != nil {
		names = append(names, m.Schedule.From)
	}
	for _, from := range names {
		name, err := workFile(from)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(work, name))
		if err != nil {
			return fmt.Errorf("%s: the list action wrote no such file", from)
		}
		files[from] = raw
	}
	l, err := Map(m, files)
	if err != nil {
		return err
	}
	return WriteReport(l, w)
}

// reportLine is one line of a listing's report.
type reportLine struct {
	Point    *Point    `json:"point,omitempty"`
	Schedule *Schedule `json:"schedule,omitempty"`
	End      *struct {
		Lines  int    `json:"lines"`
		SHA256 string `json:"sha256"`
	} `json:"end,omitempty"`
}

// WriteReport writes a listing as its report (Report).
func WriteReport(l Listing, w io.Writer) error {
	sum := sha256.New()
	lines := 0
	line := func(v reportLine) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		raw = append(raw, '\n')
		if v.End == nil {
			sum.Write(raw)
			lines++
		}
		_, err = w.Write(raw)
		return err
	}
	for _, p := range l.Points {
		if err := line(reportLine{Point: &p}); err != nil {
			return err
		}
	}
	for _, s := range l.Schedules {
		if err := line(reportLine{Schedule: &s}); err != nil {
			return err
		}
	}
	end := reportLine{End: &struct {
		Lines  int    `json:"lines"`
		SHA256 string `json:"sha256"`
	}{lines, fmt.Sprintf("%x", sum.Sum(nil))}}
	return line(end)
}

// ReadReport reads a listing back from its report. A report without its last line, or whose lines differ from what
// that line counts and digests, is an error: a log cut short is no listing.
func ReadReport(r io.Reader) (Listing, error) {
	var l Listing
	sum := sha256.New()
	lines := 0
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 1<<20)
	for scan.Scan() {
		raw := scan.Bytes()
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var v reportLine
		if err := json.Unmarshal(raw, &v); err != nil {
			return Listing{}, fmt.Errorf("line %d of the listing's report is no JSON", lines+1)
		}
		switch {
		case v.End != nil:
			if v.End.Lines != lines || v.End.SHA256 != fmt.Sprintf("%x", sum.Sum(nil)) {
				return Listing{}, errors.New("the listing's report differs from what its last line counts")
			}
			return l, nil
		case v.Point != nil:
			l.Points = append(l.Points, *v.Point)
		case v.Schedule != nil:
			l.Schedules = append(l.Schedules, *v.Schedule)
		default:
			return Listing{}, fmt.Errorf("line %d of the listing's report holds neither a point nor a schedule", lines+1)
		}
		sum.Write(raw)
		sum.Write([]byte{'\n'})
		lines++
	}
	if err := scan.Err(); err != nil {
		return Listing{}, err
	}
	return Listing{}, errors.New("the listing's report ends without its last line")
}
