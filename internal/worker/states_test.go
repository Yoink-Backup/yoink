package worker_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

const gitlabToken = "glpat-read-only"

// gitlab fakes a GitLab's state API for one project: its states by name (GraphQL lists them a page of one at a time,
// REST serves the listed versions and a newer current version), and the token it accepts. It records the requests' paths and tokens.
type gitlab struct {
	*httptest.Server
	mu     sync.Mutex
	states map[string]string // name => the state's JSON
	order  []string
	seen   []string // "<method> <escaped path> <authorization>"
}

func newGitLab(t *testing.T, states ...string) *gitlab {
	t.Helper()
	g := &gitlab{states: map[string]string{}}
	for i, name := range states {
		g.order = append(g.order, name)
		g.states[name] = fmt.Sprintf(`{"version":4,"serial":%d,"lineage":"l-%d","encrypted_data":"%s"}`, i+7, i, strings.Repeat("x", 300))
	}
	g.Server = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.Close)
	return g
}

func (g *gitlab) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.seen = append(g.seen, r.Method+" "+r.URL.EscapedPath()+" "+r.Header.Get("Authorization"))
	g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+gitlabToken {
		http.Error(w, `{"message":"401 Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/graphql":
		var q struct {
			Variables struct {
				Project string  `json:"project"`
				After   *string `json:"after"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Variables.Project != "group/project" {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		i := 0
		if q.Variables.After != nil {
			_, _ = fmt.Sscanf(*q.Variables.After, "c%d", &i)
		}
		var nodes []any
		if i < len(g.order) {
			nodes = append(nodes, map[string]any{"name": g.order[i], "latestVersion": map[string]any{"serial": i + 7}})
		}
		page := map[string]any{"hasNextPage": i+1 < len(g.order), "endCursor": fmt.Sprintf("c%d", i+1)}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"project": map[string]any{
			"terraformStates": map[string]any{"nodes": nodes, "pageInfo": page},
		}}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.EscapedPath(), "/api/v4/projects/group%2Fproject/terraform/state/"):
		const prefix = "/api/v4/projects/group%2Fproject/terraform/state/"
		path := strings.TrimPrefix(r.URL.EscapedPath(), prefix)
		for i, name := range g.order {
			if path == url.PathEscape(name) {
				// Simulate a write committed after the GraphQL inventory.
				fmt.Fprint(w, `{"encrypted_data":"newer state"}`)
				return
			}
			if path == fmt.Sprintf("%s/versions/%d", url.PathEscape(name), i+7) {
				if state, ok := g.states[name]; ok {
					_, _ = io.WriteString(w, state)
					return
				}
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}
