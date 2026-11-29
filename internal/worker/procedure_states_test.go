package worker_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// captureArchive runs the tofu-state procedure's capture against g and returns the archive and how many states it holds.
func captureArchive(t *testing.T, g *gitlab, exclude string) ([]byte, int) {
	t.Helper()
	var out bytes.Buffer
	source := api.Source{URL: g.URL, Project: "group/project", Exclude: exclude}
	n, err := worker.CaptureStates(context.Background(), &out, source, gitlabToken, &http.Client{Timeout: time.Minute}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), n
}

func archiveFiles(t *testing.T, archive []byte) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	r := tar.NewReader(bytes.NewReader(archive))
	for {
		h, err := r.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name] = must(io.ReadAll(r))
	}
}

// The tofu-state procedure's capture writes the same archive a tofu-state backup holds: every state of the project but
// the excluded ones, at the serial GitLab listed, and their index, read with the binding's token only.
func TestTheStateCaptureWritesEveryStateAndItsIndex(t *testing.T) {
	g := newGitLab(t, "network", "production/cluster", "live--sec--vpn")
	archive, n := captureArchive(t, g, "live--sec--.*")
	if n != 2 {
		t.Fatalf("captured %d states", n)
	}
	files := archiveFiles(t, archive)
	for _, name := range []string{"network", "production/cluster"} {
		if got := string(files["states/"+worker.StateFile(name)]); got != g.states[name] {
			t.Errorf("%s: %q", name, got)
		}
	}
	if _, ok := files["states/"+worker.StateFile("live--sec--vpn")]; ok {
		t.Error("the excluded state was captured")
	}
	var index worker.StateIndex
	if err := json.Unmarshal(files["index.json"], &index); err != nil || index.Project != "group/project" || len(index.States) != 2 {
		t.Fatalf("index %+v, %v", index, err)
	}
	for _, s := range g.seen {
		if !strings.HasSuffix(s, "Bearer "+gitlabToken) {
			t.Errorf("request without the token: %s", s)
		}
		if strings.Contains(s, "live--sec--vpn/versions") {
			t.Errorf("the excluded state was read: %s", s)
		}
	}
}

// A capture that finds no state fails: an empty point would pass for a backup.
func TestTheStateCaptureRefusesAProjectWithoutStates(t *testing.T) {
	g := newGitLab(t, "live--sec--vpn")
	source := api.Source{URL: g.URL, Project: "group/project", Exclude: "live--sec--.*"}
	_, err := worker.CaptureStates(context.Background(), io.Discard, source, gitlabToken, &http.Client{Timeout: time.Minute}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "has no state") {
		t.Fatalf("got %v", err)
	}
}

// The load script puts every state of the archive into the schema of OpenTofu's pg backend, each state's bytes as
// base64 so no state can break out of its literal; the verify script compares each restored state's SHA-256 and the
// count with the archive's index.
func TestTheStateScriptsLoadAndCheckEveryIndexedState(t *testing.T) {
	g := newGitLab(t, "network", "production/cluster")
	archive, _ := captureArchive(t, g, "")
	var load, verify bytes.Buffer
	if n, err := worker.StatesLoadSQL(bytes.NewReader(archive), &load); err != nil || n != 2 {
		t.Fatalf("load: %d, %v", n, err)
	}
	if n, err := worker.StatesVerifySQL(bytes.NewReader(archive), &verify); err != nil || n != 2 {
		t.Fatalf("verify: %d, %v", n, err)
	}
	sql := load.String()
	for _, want := range []string{
		"CREATE SCHEMA terraform_remote_state;",
		"CREATE TABLE terraform_remote_state.states",
		"'production/cluster', convert_from(decode('" + base64.StdEncoding.EncodeToString([]byte(g.states["production/cluster"])) + "', 'base64'), 'UTF8')",
		"COMMIT;",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("load script lacks %q:\n%s", want, sql)
		}
	}
	files := archiveFiles(t, archive)
	var index worker.StateIndex
	if err := json.Unmarshal(files["index.json"], &index); err != nil {
		t.Fatal(err)
	}
	check := verify.String()
	for _, e := range index.States {
		if !strings.Contains(check, "('"+e.Name+"', '"+e.SHA256+"')") {
			t.Errorf("verify script lacks %s:\n%s", e.Name, check)
		}
	}
	if !strings.Contains(check, "<> 2 THEN") || !strings.Contains(check, "RAISE EXCEPTION") {
		t.Errorf("verify script does not fail on a wrong count:\n%s", check)
	}
}

// An archive whose state differs from its index yields no script: the point is broken before anything is restored.
func TestTheStateScriptsRefuseAStateThatIsNotAsIndexed(t *testing.T) {
	g := newGitLab(t, "network")
	archive, _ := captureArchive(t, g, "")
	files := archiveFiles(t, archive)
	var broken bytes.Buffer
	tw := tar.NewWriter(&broken)
	for _, name := range []string{"states/" + worker.StateFile("network"), "index.json"} {
		data := files[name]
		if name != "index.json" {
			data = append([]byte(nil), data...)
			data[len(data)-2] = 'y'
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	if _, err := worker.StatesLoadSQL(bytes.NewReader(broken.Bytes()), io.Discard); err == nil || !strings.Contains(err.Error(), "not as indexed") {
		t.Fatalf("load: %v", err)
	}
	if _, err := worker.StatesVerifySQL(bytes.NewReader(broken.Bytes()), io.Discard); err == nil {
		t.Fatal("verify accepted a broken archive")
	}
}
