package worker_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/stream"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// dirCatalog is the frozen catalog of a procedure whose capture step writes the directory artifact repository.
const dirCatalog = `{"version":1,"procedure":{"spec":{"artifacts":{"repository":{"path":"/point/repository","directory":true}},` +
	`"actions":{"capture":[{"exec":["capture"],"stdout":{"artifact":"repository"}}]}}}}`

// member is one member of a capture step's directory tar: a file with its bytes, or one it carries. A broken member
// ends the step's tar within the file's bytes, as a step does that fails or is killed while it writes; a member with
// a wait only waits for it before the step writes on.
type member struct {
	name   string
	body   []byte
	carry  *dirtar.File
	broken bool
	wait   func()
}

// captureDirectory asks for the files it may carry and writes members as a capture step's runner does; it answers
// the listing the step read and its evidence.
func captureDirectory(t *testing.T, streams string, members func(carryable []dirtar.File) []member) ([]dirtar.File, procedure.Input, error) {
	t.Helper()
	ep := stream.Dir(streams)
	in, err := ep.Open(t.Context(), stream.Request{Direction: stream.Carryable, Path: "/point/repository", Directory: true})
	if err != nil {
		return nil, procedure.Input{}, err
	}
	raw, err := io.ReadAll(in)
	_ = in.Close()
	if err != nil {
		return nil, procedure.Input{}, err
	}
	var listed dirtar.Listing
	if err := json.Unmarshal(raw, &listed); err != nil {
		return nil, procedure.Input{}, err
	}
	out, err := ep.Open(t.Context(), stream.Request{Direction: stream.Capture, Path: "/point/repository", Directory: true})
	if err != nil {
		return nil, procedure.Input{}, err
	}
	counted := dirtar.NewCounter()
	w := tar.NewWriter(io.MultiWriter(out, counted))
	var werr error
	broken := false
	for _, m := range members(listed.Files) {
		if m.wait != nil {
			m.wait()
			continue
		}
		if m.broken {
			// the header promises more bytes than follow, and the tar never ends
			werr = errors.Join(werr, w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: m.name, Size: int64(len(m.body)) + 1<<20, Mode: 0o600}))
			_, e := w.Write(m.body)
			werr, broken = errors.Join(werr, e), true
			break
		}
		if m.carry != nil {
			werr = errors.Join(werr, w.WriteHeader(dirtar.CarryHeader(*m.carry)))
			continue
		}
		werr = errors.Join(werr, w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: m.name, Size: int64(len(m.body)), Mode: 0o600}))
		_, e := w.Write(m.body)
		werr = errors.Join(werr, e)
	}
	if !broken {
		werr = errors.Join(werr, w.Close())
	}
	_ = out.Close()
	res, _, err := out.Result(t.Context())
	if err = errors.Join(werr, err, res.Err()); err != nil {
		return listed.Files, procedure.Input{}, err
	}
	wrote, err := counted.Result()
	if err != nil {
		return listed.Files, procedure.Input{}, err
	}
	if res.Bytes != wrote.Bytes || res.Digest != wrote.Digest {
		return listed.Files, procedure.Input{}, fmt.Errorf("the seal took %+v of %+v", res, wrote)
	}
	return listed.Files, procedure.Input{Path: "/point/repository", Bytes: wrote.Bytes, Digest: wrote.Digest, Directory: true}, nil
}

// sealDirectory serves one Backup's capture of the directory and seals it.
func sealDirectory(t *testing.T, p *platform, backup string, members func([]dirtar.File) []member) ([]dirtar.File, worker.Sealed, error) {
	t.Helper()
	return sealDirectoryAs(t, p, p.job(t, "web-app-seal"), backup, members)
}

// sealDirectoryAs serves one Backup's capture of the directory with the seal Job and seals it.
func sealDirectoryAs(t *testing.T, p *platform, seal *worker.Job, backup string, members func([]dirtar.File) []member) ([]dirtar.File, worker.Sealed, error) {
	t.Helper()
	v := newVolume(t, "point", "streams", "records")
	stop := serving(t, func(ctx context.Context) error {
		return seal.ServeCapture(ctx, worker.StreamInput{Backup: backup, Streams: v.path("streams"), Records: v.path("records")})
	})
	listed, artifact, err := captureDirectory(t, v.path("streams"), members)
	if stopErr := stop(); err == nil {
		err = stopErr
	}
	if err != nil {
		return listed, worker.Sealed{}, err
	}
	sealed, err := seal.Seal(t.Context(), worker.SealInput{Backup: backup, Point: v.path("point"), Records: v.path("records"),
		Catalog: []byte(dirCatalog), Evidence: []procedure.Input{artifact}})
	return listed, sealed, err
}

func paths(files []dirtar.File) []string {
	var out []string
	for _, f := range files {
		out = append(out, f.Path)
	}
	return out
}

// A directory artifact's second point carries the unchanged files of the first without their bytes: the seal lists
// them for the capture step, references their chunks and stores only the changed and new files' chunks, and a step
// that reads the second point gets every file, carried ones too, as the directory's read-back.
func TestADirectoryArtifactCarriesUnchangedFilesIntoTheNextPoint(t *testing.T) {
	p := streamPlatform(t)
	p.server.Now = runClock()
	p.server.Sealable = captured{"web-app/orders/orders-20261127t1200z": true, "web-app/orders/orders-20261128t1200z": true}
	big, changed, added := dumpLike(1, 3<<20), dumpLike(2, 1<<20), []byte("new file")
	first, _, err := sealDirectory(t, p, "orders-20261127t1200z", func(carryable []dirtar.File) []member {
		if len(carryable) != 0 {
			t.Errorf("a first point lists %v to carry", carryable)
		}
		return []member{{name: "indices/a/blob", body: big}, {name: "index-1", body: changed}}
	})
	if err != nil || len(first) != 0 {
		t.Fatalf("%v %v", first, err)
	}
	before := storedObjects(p)

	carryable, second, err := sealDirectory(t, p, "orders-20261128t1200z", func(carryable []dirtar.File) []member {
		var ms []member
		for _, f := range carryable {
			if f.Path == "indices/a/blob" {
				ms = append(ms, member{carry: &f})
			}
		}
		changed[0] ^= 0xff
		return append(ms, member{name: "index-1", body: changed}, member{name: "indices/b/new", body: added})
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(carryable); !slices.Equal(got, []string{"index-1", "indices/a/blob"}) {
		t.Errorf("the second capture could carry %v", got)
	}
	if fresh := storedObjects(p) - before; fresh < 1 || fresh > 4 {
		t.Errorf("the second point stored %d chunks for 1 MiB changed and a small new file", fresh)
	}
	if second.Bytes != int64(len(big)+len(changed)+len(added)) {
		t.Errorf("the second point holds %d bytes", second.Bytes)
	}

	// a restore step reads the second point's directory: every file in path order, the carried one whole
	checkReadBack(t, p, second.Point, map[string][]byte{"index-1": changed, "indices/a/blob": big, "indices/b/new": added})
}

// checkReadBack fetches a point as a Restore does and reads its directory artifact as a restore step does: every file
// of bodies in path order, each whole and byte-exact.
func checkReadBack(t *testing.T, p *platform, point string, bodies map[string][]byte) {
	t.Helper()
	p.server.Fetchable = restorable{"web-app/orders/" + point: true}
	restoring := newVolume(t, "point", "fetch", "streams")
	fetch := p.job(t, "web-app-fetch")
	// the fetch counts what the point's evidence lists, as the coordinator does: the directory once, not its files
	if fetched, err := fetch.Fetch(t.Context(), worker.FetchInput{Point: point, Dir: restoring.path("point"), Out: restoring.path("fetch")}); err != nil || fetched.Files != 1 {
		t.Fatalf("%+v %v", fetched, err)
	}
	stopServe := serving(t, func(ctx context.Context) error {
		return fetch.ServeRestore(ctx, point, restoring.path("streams"))
	})
	// the listing a restore step's runner asks first: each file's path, size and SHA-256 as the point records them
	l, err := stream.Dir(restoring.path("streams")).Open(t.Context(), stream.Request{Direction: stream.Listing, Path: "/point/repository", Directory: true})
	if err != nil {
		t.Fatal(err)
	}
	var listed dirtar.Listing
	if err := json.NewDecoder(l).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if lr, ok, err := l.Result(t.Context()); err != nil || !ok || lr.Err() != nil {
		t.Fatalf("the listing stream: %+v %v %v", lr, ok, err)
	}
	s, err := stream.Dir(restoring.path("streams")).Open(t.Context(), stream.Request{Direction: stream.Restore, Path: "/point/repository", Directory: true})
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if _, err := io.Copy(&got, s); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	r, ok, err := s.Result(t.Context())
	if err != nil || !ok || r.Err() != nil {
		t.Fatalf("the restore stream: %+v %v %v", r, ok, err)
	}
	if err := stopServe(); err != nil {
		t.Fatal(err)
	}
	var files []dirtar.File
	for name, body := range bodies {
		files = append(files, dirtar.File{Path: name, Size: int64(len(body)), Digest: digestOf(body)})
	}
	files = dirtar.Sorted(files)
	var want bytes.Buffer
	if err := dirtar.Write(&want, files, func(f dirtar.File, w io.Writer) error { _, err := w.Write(bodies[f.Path]); return err }); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) || r.Bytes != int64(want.Len()) || r.Digest != dirtar.ListingDigest(files) {
		t.Fatalf("the read-back differs: %d bytes, want %d; result %+v", got.Len(), want.Len(), r)
	}
	if fmt.Sprint(listed.Files) != fmt.Sprint(files) {
		t.Fatalf("the fetch listed %v, want %v", listed.Files, files)
	}
}

// A capture step may carry only what its seal listed, with the listed size and SHA-256.
func TestADirectoryCaptureCarriesNothingItsSealDidNotList(t *testing.T) {
	p := streamPlatform(t)
	p.server.Now = runClock()
	p.server.Sealable = captured{"web-app/orders/orders-20261127t1200z": true, "web-app/orders/orders-20261128t1200z": true}
	if _, _, err := sealDirectory(t, p, "orders-20261127t1200z", func([]dirtar.File) []member {
		return []member{{name: "a", body: []byte("first")}}
	}); err != nil {
		t.Fatal(err)
	}
	for name, carry := range map[string]dirtar.File{
		"unlisted":     {Path: "b", Size: 5, Digest: digestOf([]byte("first"))},
		"other digest": {Path: "a", Size: 5, Digest: digestOf([]byte("other"))},
		"other size":   {Path: "a", Size: 6, Digest: digestOf([]byte("first"))},
	} {
		if _, _, err := sealDirectory(t, p, "orders-20261128t1200z", func([]dirtar.File) []member { return []member{{carry: &carry}} }); err == nil {
			t.Errorf("%s: a capture carried %+v", name, carry)
		}
	}
}

func digestOf(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

// A local capture (a replay's) writes a directory artifact's files into the point itself: the seal checks them
// together against the directory's evidence and records the directory, and refuses them when they differ.
func TestASealTakesADirectoryALocalCaptureWroteIntoThePoint(t *testing.T) {
	p := streamPlatform(t)
	p.server.Now = runClock()
	v := newVolume(t, "point/repository/objects")
	bodies := map[string][]byte{"index.json": []byte("{}"), "objects/b": []byte("bee")}
	var files []dirtar.File
	for name, body := range bodies {
		if err := os.WriteFile(v.path("point/repository/"+name), body, 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, dirtar.File{Path: name, Size: int64(len(body)), Digest: digestOf(body)})
	}
	evidence := procedure.Input{Path: "/point/repository", Bytes: dirtar.Size(files), Digest: dirtar.ListingDigest(files), Directory: true}
	seal := p.job(t, "web-app-seal")
	wrong := evidence
	wrong.Digest = dirtar.ListingDigest(files[:1])
	if _, err := seal.Seal(t.Context(), worker.SealInput{Backup: "orders-20261127t1200z", Point: v.path("point"), Catalog: []byte(dirCatalog), Evidence: []procedure.Input{wrong}}); err == nil {
		t.Fatal("a directory that differs from its evidence was sealed")
	}
	sealed, err := seal.Seal(t.Context(), worker.SealInput{Backup: "orders-20261127t1200z", Point: v.path("point"), Catalog: []byte(dirCatalog), Evidence: []procedure.Input{evidence}})
	if err != nil {
		t.Fatal(err)
	}
	if x := indexOf(t, p, sealed); !slices.Equal(x.Directories, []string{"repository"}) || len(x.Files) != 2 {
		t.Errorf("the point's index: %+v", x)
	}
}
