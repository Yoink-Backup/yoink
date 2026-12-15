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
	"slices"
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
	case "listed-act":
		// trusts the listing YOINK_STDIN_LISTING names for its files' SHA-256 instead of hashing them, reads its input to
		// its end, then acts on it
		path := os.Getenv("YOINK_STDIN_LISTING")
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0o222 != 0 {
			os.Exit(25)
		}
		raw, _ := os.ReadFile(path)
		var listed dirtar.Listing
		if json.Unmarshal(raw, &listed) != nil || len(listed.Files) != 2 || listed.Files[0].Path != "index.json" {
			os.Exit(26)
		}
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			os.Exit(18)
		}
		if err := os.WriteFile("acted", nil, 0o600); err != nil {
			os.Exit(16)
		}
	case "unlisted":
		if _, ok := os.LookupEnv("YOINK_STDIN_LISTING"); ok {
			os.Exit(27)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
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
		if req.Direction == stream.Listing {
			return serveListing(pipe, files)
		}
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

func serveListing(pipe io.Writer, files []dirtar.File) stream.Result {
	raw, _ := json.Marshal(dirtar.Listing{Files: files})
	_, _ = pipe.Write(raw)
	return stream.Result{Bytes: int64(len(raw)), Digest: digest(raw)}
}

func readBackOf(t *testing.T, bodies map[string]string) ([]dirtar.File, []byte) {
	t.Helper()
	var files []dirtar.File
	for path, body := range bodies {
		files = append(files, dirtar.File{Path: path, Size: int64(len(body)), Digest: digest([]byte(body))})
	}
	files = dirtar.Sorted(files)
	var readBack bytes.Buffer
	if err := dirtar.Write(&readBack, files, func(f dirtar.File, w io.Writer) error { _, err := io.WriteString(w, bodies[f.Path]); return err }); err != nil {
		t.Fatal(err)
	}
	return files, readBack.Bytes()
}

// A step that reads a directory artifact gets the listing of its files, path, size and SHA-256, in the read-only file
// YOINK_STDIN_LISTING names, once the runner checked it against the point's record: a program may compare its own
// index with it instead of hashing every file again, since the runner checks every byte it hands on against it.
func TestARestoreStepOfADirectoryGetsItsCheckedListing(t *testing.T) {
	files, readBack := readBackOf(t, map[string]string{"index.json": "body of index.json", "objects/b": "body of objects/b"})
	var asked []stream.Request
	fetch := serveStreams(t, func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		asked = append(asked, req)
		if req.Direction == stream.Listing {
			return serveListing(pipe, files)
		}
		_, _ = pipe.Write(readBack)
		return stream.Result{Bytes: int64(len(readBack)), Digest: dirtar.ListingDigest(files)}
	})
	s := dirStep("restore", "listed-act")
	s.Stdin = &Input{Path: "/point/repository", Bytes: dirtar.Size(files), Digest: dirtar.ListingDigest(files), Directory: true}
	work := t.TempDir()
	if err := runStep(t.Context(), s, digest([]byte("fixture")), fetch, work, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 2 || asked[0] != (stream.Request{Direction: stream.Listing, Path: "/point/repository", Directory: true}) || asked[1].Direction != stream.Restore {
		t.Errorf("the step asked %+v", asked)
	}
	if left, _ := os.ReadDir(work); len(left) != 1 || left[0].Name() != "acted" {
		t.Errorf("/work holds %v", left)
	}
}

// A listing that is not the point's record fails the step before its program starts.
func TestARestoreStepOfADirectoryWhoseListingDiffersFromItsRecordFails(t *testing.T) {
	files, readBack := readBackOf(t, map[string]string{"index.json": "body of index.json", "objects/b": "body of objects/b"})
	other := slices.Clone(files)
	other[1].Digest = digest([]byte("another body"))
	fetch := serveStreams(t, func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		if req.Direction == stream.Listing {
			return serveListing(pipe, other)
		}
		_, _ = pipe.Write(readBack)
		return stream.Result{Bytes: int64(len(readBack)), Digest: dirtar.ListingDigest(files)}
	})
	s := dirStep("restore", "listed-act")
	s.Stdin = &Input{Path: "/point/repository", Bytes: dirtar.Size(files), Digest: dirtar.ListingDigest(files), Directory: true}
	work := t.TempDir()
	if err := runStep(t.Context(), s, digest([]byte("fixture")), fetch, work, t.TempDir()); failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("%v (%q)", err, failure.ClassOf(err))
	}
	if left, _ := os.ReadDir(work); len(left) != 0 {
		t.Errorf("/work holds %v", left)
	}
}

// A byte that changes between the fetch's server and the step, after the server checked it, still fails the step
// before a program that trusts the listing acts on its input: the runner checks every byte it hands on.
func TestACorruptedByteOfADirectoryFailsAProgramThatTrustsTheListing(t *testing.T) {
	files, readBack := readBackOf(t, map[string]string{"index.json": "body of index.json", "objects/b": "body of objects/b"})
	at := bytes.Index(readBack, []byte("body of objects/b"))
	corrupted := bytes.Clone(readBack)
	corrupted[at] ^= 1
	fetch := serveStreams(t, func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		if req.Direction == stream.Listing {
			return serveListing(pipe, files)
		}
		// the server checked its bytes and reports them whole; one changed on the way
		_, _ = pipe.Write(corrupted)
		return stream.Result{Bytes: int64(len(readBack)), Digest: dirtar.ListingDigest(files)}
	})
	s := dirStep("restore", "listed-act")
	s.Stdin = &Input{Path: "/point/repository", Bytes: dirtar.Size(files), Digest: dirtar.ListingDigest(files), Directory: true}
	work := t.TempDir()
	if err := runStep(t.Context(), s, digest([]byte("fixture")), fetch, work, t.TempDir()); failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("%v (%q)", err, failure.ClassOf(err))
	}
	if _, err := os.Stat(filepath.Join(work, "acted")); !os.IsNotExist(err) {
		t.Fatal("the program acted on a corrupted input")
	}
}

// A step that reads one file gets no listing.
func TestARestoreStepOfAFileGetsNoListing(t *testing.T) {
	body := []byte("one file")
	fetch := serveStreams(t, func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		if req.Direction != stream.Restore {
			return stream.Result{Error: "asked " + req.Direction}
		}
		_, _ = pipe.Write(body)
		return stream.Result{Bytes: int64(len(body)), Digest: digest(body)}
	})
	s := dirStep("restore", "unlisted")
	s.Stdin = &Input{Path: "/point/dump", Bytes: int64(len(body)), Digest: digest(body)}
	if err := runStep(t.Context(), s, digest([]byte("fixture")), fetch, t.TempDir(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
}
