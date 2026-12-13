package procedure

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/stream"
)

// directoryFixture is a fixture tool's command of a directory artifact: "dir-capture" writes a tar of two files and
// carries every file the listing YOINK_CARRYABLE names; "dir-read" reads the read-back and checks its members.
func directoryFixture(command string) {
	switch command {
	case "dir-capture":
		raw, err := os.ReadFile(os.Getenv("YOINK_CARRYABLE"))
		if err != nil {
			os.Exit(20)
		}
		var listed dirtar.Listing
		if json.Unmarshal(raw, &listed) != nil {
			os.Exit(21)
		}
		w := tar.NewWriter(os.Stdout)
		for _, f := range listed.Files {
			if w.WriteHeader(dirtar.CarryHeader(f)) != nil {
				os.Exit(22)
			}
		}
		for _, name := range []string{"objects/b", "index.json"} {
			body := "body of " + name
			if w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: int64(len(body)), Mode: 0o600}) != nil {
				os.Exit(22)
			}
			_, _ = io.WriteString(w, body)
		}
		if w.Close() != nil {
			os.Exit(22)
		}
	case "dir-read":
		r := tar.NewReader(os.Stdin)
		var names []string
		for {
			h, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				os.Exit(23)
			}
			b, _ := io.ReadAll(r)
			names = append(names, h.Name+"="+string(b))
		}
		if strings.Join(names, ",") != "index.json=body of index.json,objects/b=body of objects/b" {
			os.Exit(24)
		}
	default:
		os.Exit(13)
	}
	os.Exit(0)
}

func TestDirectoryFixtureTool(t *testing.T) {
	if os.Getenv("YOINK_FIXTURE") != "dir" {
		return
	}
	directoryFixture(os.Args[3])
}

func dirStep(phase string, argv ...string) Step {
	exe, _ := os.Executable()
	return Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: phase, Timeout: "30s", Env: map[string]string{"YOINK_FIXTURE": "dir"},
		Argv: append([]string{exe, "-test.run=^TestDirectoryFixtureTool$", "--"}, argv...)}
}

// A capture step of a directory artifact reads the files it may carry from the listing the stream server gives, and
// its result records the directory's read-back length and listing digest, which the server must agree with.
func TestACaptureOfADirectoryCarriesWhatItsServerListsAndReportsTheListing(t *testing.T) {
	carryable := dirtar.File{Path: "objects/a", Size: 5, Digest: digest([]byte("apple"))}
	var requests []stream.Request
	var took []dirtar.File
	seal := serveStreams(t, func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		requests = append(requests, req)
		if req.Direction == stream.Carryable {
			raw, _ := json.Marshal(dirtar.Listing{Files: []dirtar.File{carryable}})
			_, _ = pipe.Write(raw)
			return stream.Result{Bytes: int64(len(raw))}
		}
		files, err := dirtar.Read(pipe, func(_ dirtar.File, _ bool, body io.Reader) error {
			if body != nil {
				_, err := io.Copy(io.Discard, body)
				return err
			}
			return nil
		})
		if err != nil {
			return stream.Result{Error: err.Error()}
		}
		took = files
		return stream.Result{Bytes: dirtar.Size(files), Digest: dirtar.ListingDigest(files)}
	})
	s := dirStep("capture", "dir-capture")
	s.Stdout, s.StdoutDirectory = "/point/repository", true
	attempt, work := t.TempDir(), t.TempDir()
	if err := runStep(t.Context(), s, digest([]byte("fixture")), seal, work, attempt); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 || requests[0].Direction != stream.Carryable || requests[1] != (stream.Request{Direction: stream.Capture, Path: "/point/repository", Directory: true}) {
		t.Fatalf("the step asked %+v", requests)
	}
	want := []dirtar.File{{Path: "index.json", Size: 18, Digest: digest([]byte("body of index.json"))}, carryable, {Path: "objects/b", Size: 17, Digest: digest([]byte("body of objects/b"))}}
	if fmt.Sprint(took) != fmt.Sprint(want) {
		t.Errorf("the seal took %v", took)
	}
	var r result
	raw, _ := os.ReadFile(filepath.Join(attempt, "result.json"))
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	if r.Stdout == nil || *r.Stdout != (Input{Path: "/point/repository", Bytes: dirtar.Size(want), Digest: dirtar.ListingDigest(want), Directory: true}) {
		t.Errorf("the step reported %+v", r.Stdout)
	}
	if left, _ := os.ReadDir(work); len(left) != 0 {
		t.Errorf("the listing stayed in /work: %v", left)
	}
}

// A seal that took another listing than the step wrote fails the capture as data that is not what its record says.
func TestACaptureOfADirectoryTheSealListedOtherwiseFails(t *testing.T) {
	seal := serveStreams(t, func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		if req.Direction == stream.Carryable {
			_, _ = io.WriteString(pipe, `{"files":[]}`)
			return stream.Result{}
		}
		_, _ = io.Copy(io.Discard, pipe)
		return stream.Result{Bytes: 3072, Digest: digest([]byte("another listing"))}
	})
	s := dirStep("capture", "dir-capture")
	s.Stdout, s.StdoutDirectory = "/point/repository", true
	if err := runStep(t.Context(), s, digest([]byte("fixture")), seal, t.TempDir(), t.TempDir()); failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("%v (%q)", err, failure.ClassOf(err))
	}
}

// A step that reads a directory artifact gets its read-back, checked against the point's listing digest.
func TestARestoreStepReadsADirectoryAsItsReadBackCheckedAgainstTheListing(t *testing.T) {
	files := []dirtar.File{{Path: "objects/b", Size: 17, Digest: digest([]byte("body of objects/b"))}, {Path: "index.json", Size: 18, Digest: digest([]byte("body of index.json"))}}
	var readBack bytes.Buffer
	if err := dirtar.Write(&readBack, files, func(f dirtar.File, w io.Writer) error { _, err := io.WriteString(w, "body of "+f.Path); return err }); err != nil {
		t.Fatal(err)
	}
	var asked stream.Request
	fetch := serveStreams(t, func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		asked = req
		_, _ = pipe.Write(readBack.Bytes())
		return stream.Result{Bytes: int64(readBack.Len()), Digest: dirtar.ListingDigest(files)}
	})
	s := dirStep("restore", "dir-read")
	s.Stdin = &Input{Path: "/point/repository", Bytes: dirtar.Size(files), Digest: dirtar.ListingDigest(files), Directory: true}
	if err := runStep(t.Context(), s, digest([]byte("fixture")), fetch, t.TempDir(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if asked != (stream.Request{Direction: stream.Restore, Path: "/point/repository", Directory: true}) {
		t.Errorf("the step asked %+v", asked)
	}
	s.Stdin.Digest = dirtar.ListingDigest(files[:1])
	if err := runStep(t.Context(), s, digest([]byte("fixture")), fetch, t.TempDir(), t.TempDir()); failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("another listing was taken: %v (%q)", err, failure.ClassOf(err))
	}
}
