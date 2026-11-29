package worker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// StateEntry is one state of a StateIndex.
type StateEntry struct {
	Name   string `json:"name"`
	Serial int64  `json:"serial"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"` // hex
}

// gitlab calls a GitLab's API at base with the data set's token.
type gitlab struct {
	base, token string
	http        *http.Client
}

// The payload of a tofu-state backup: a tar archive of index.json, then states/<StateFile(name)> for each
// state of the project, the latest version as GitLab's state API serves it. OpenTofu encrypts the states before GitLab
// holds them, and they stay so: the worker neither needs nor sees their key.
const (
	stateIndex     = "index.json"
	stateDir       = "states/"
	maxState       = 64 << 20 // the largest state the worker holds in memory, one at a time
	stateListQuery = `query($project: ID!, $after: String) { project(fullPath: $project) { ` +
		`terraformStates(first: 100, after: $after) { nodes { name latestVersion { serial } } pageInfo { hasNextPage endCursor } } } }`
)

// StateIndex is index.json of a tofu-state backup: the project and each state the archive holds, with its serial as
// GitLab reported it and the size and SHA-256 of the file.
type StateIndex struct {
	Project string       `json:"project"`
	States  []StateEntry `json:"states"`
}

// states lists the project's states with their latest serials, page by page.
func (g gitlab) states(ctx context.Context, project string) ([]StateEntry, error) {
	var out []StateEntry
	var after *string
	for {
		body, _ := json.Marshal(map[string]any{"query": stateListQuery, "variables": map[string]any{"project": project, "after": after}})
		data, err := g.do(ctx, http.MethodPost, "/api/graphql", body, 16<<20)
		if err != nil {
			return nil, err
		}
		var answer struct {
			Data struct {
				Project *struct {
					TerraformStates struct {
						Nodes []struct {
							Name          string `json:"name"`
							LatestVersion *struct {
								Serial int64 `json:"serial"`
							} `json:"latestVersion"`
						} `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"terraformStates"`
				} `json:"project"`
			} `json:"data"`
			Errors []json.RawMessage `json:"errors"`
		}
		if err := json.Unmarshal(data, &answer); err != nil {
			return nil, fmt.Errorf("GitLab's list of states: %w", err)
		}
		if len(answer.Errors) > 0 || answer.Data.Project == nil {
			return nil, fmt.Errorf("GitLab lists no states of project %s for this token", project)
		}
		ts := answer.Data.Project.TerraformStates
		for _, n := range ts.Nodes {
			if n.LatestVersion == nil {
				continue // a state without a version holds nothing yet
			}
			out = append(out, StateEntry{Name: n.Name, Serial: n.LatestVersion.Serial})
		}
		if !ts.PageInfo.HasNextPage {
			return out, nil
		}
		cursor := ts.PageInfo.EndCursor
		after = &cursor
	}
}

// writeStates writes the archive to w: each state as it is read (step read), filling its entry's size and checksum, and
// then the index (step write).
func writeStates(ctx context.Context, w io.Writer, g gitlab, project string, entries []StateEntry, started time.Time) error {
	tw := tar.NewWriter(w)
	add := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: started}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	for i := range entries {
		data, err := g.state(ctx, project, entries[i])
		if err != nil {
			return at("read", fmt.Errorf("state %s: %w", entries[i].Name, err))
		}
		sum := sha256.Sum256(data)
		entries[i].Size, entries[i].SHA256 = int64(len(data)), hex.EncodeToString(sum[:])
		if err := add(stateDir+StateFile(entries[i].Name), data); err != nil {
			return at("write", err)
		}
	}
	index, _ := json.MarshalIndent(StateIndex{Project: project, States: entries}, "", "  ")
	return at("write", errors.Join(add(stateIndex, index), tw.Close()))
}

// stateFile is what the check learned of one file of an archive while it read it: its size, its SHA-256 and whether it is
// JSON. The file itself is not kept: a check holds no state in memory.
type stateFile struct {
	size int64
	sum  string
	json bool
}

// StateFile is the file name of a state in the archive: its name, path-escaped, since a state's name may hold a slash.
func StateFile(name string) string { return url.PathEscape(name) + ".tfstate" }

// checkStates checks every state of the index: in the archive, of its size and SHA-256, and JSON (OpenTofu's encrypted
// state is too); and the index's count against the manifest's. It returns how many passed.
func checkStates(index StateIndex, files map[string]stateFile, want string) (int, error) {
	var errs []error
	passed := 0
	for _, e := range index.States {
		f, ok := files[stateDir+StateFile(e.Name)]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("state %s is missing", e.Name))
		case f.size != e.Size || f.sum != e.SHA256:
			errs = append(errs, fmt.Errorf("state %s is not as indexed", e.Name))
		case !f.json:
			errs = append(errs, fmt.Errorf("state %s is no JSON", e.Name))
		default:
			passed++
		}
	}
	if fmt.Sprint(len(index.States)) != want {
		errs = append(errs, fmt.Errorf("the index lists %d states, the manifest %s", len(index.States), want))
	}
	if len(index.States) == 0 {
		errs = append(errs, errors.New("the archive holds no state"))
	}
	return passed, errors.Join(errs...)
}

func (g gitlab) do(ctx context.Context, method, path string, body []byte, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(g.base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitLab: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, fmt.Errorf("GitLab: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// the answer is not shown: it may quote what it refused
		return nil, fmt.Errorf("GitLab answered %d", resp.StatusCode)
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("GitLab's answer is larger than %d bytes", max)
	}
	return data, nil
}

// state reads the exact serial whose bytes will be indexed in the backup.
func (g gitlab) state(ctx context.Context, project string, entry StateEntry) ([]byte, error) {
	return g.do(ctx, http.MethodGet, "/api/v4/projects/"+url.PathEscape(project)+"/terraform/state/"+url.PathEscape(entry.Name)+"/versions/"+strconv.FormatInt(entry.Serial, 10), nil, maxState)
}
