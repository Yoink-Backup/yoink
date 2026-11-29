package serve

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The tofu-state command takes the archive on standard input and its token from the environment only: capture's
// arguments name the source, and a script command takes none.
func TestTheTofuStateCommandChecksItsArguments(t *testing.T) {
	none := func(string) string { return "" }
	for _, args := range [][]string{
		nil, {"push"}, {"capture"}, {"capture", "--url", "http://gitlab"}, {"load-sql", "states.tar"},
	} {
		if err := runTofuState(context.Background(), args, strings.NewReader(""), &bytes.Buffer{}, none); err == nil {
			t.Errorf("%q: no error", args)
		}
	}
	if err := runTofuState(context.Background(), []string{"verify-sql"}, strings.NewReader(""), &bytes.Buffer{}, none); err == nil ||
		!strings.Contains(err.Error(), "no index") {
		t.Errorf("an empty archive: %v", err)
	}
}

// capture reads GitLab with the environment's GITLAB_TOKEN and writes the archive to standard output, which load-sql
// then reads from standard input.
func TestTheTofuStateCommandCapturesAndScripts(t *testing.T) {
	state := `{"version":4,"serial":3,"lineage":"l","encrypted_data":"x"}`
	gitlab := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/graphql":
			fmt.Fprint(w, `{"data":{"project":{"terraformStates":{"nodes":[{"name":"network","latestVersion":{"serial":3}}],"pageInfo":{"hasNextPage":false}}}}}`)
		case "/api/v4/projects/group/project/terraform/state/network/versions/3":
			fmt.Fprint(w, state)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gitlab.Close()
	env := func(k string) string { return map[string]string{"GITLAB_TOKEN": "token"}[k] }
	var archive bytes.Buffer
	args := []string{"capture", "--url", gitlab.URL, "--project", "group/project"}
	if err := runTofuState(context.Background(), args, strings.NewReader(""), &archive, env); err != nil {
		t.Fatal(err)
	}
	if _, err := tar.NewReader(bytes.NewReader(archive.Bytes())).Next(); err != nil {
		t.Fatalf("no archive: %v", err)
	}
	var script bytes.Buffer
	if err := runTofuState(context.Background(), []string{"load-sql"}, bytes.NewReader(archive.Bytes()), &script, env); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script.String(), "INSERT INTO terraform_remote_state.states") {
		t.Errorf("script %s", script.String())
	}
}
