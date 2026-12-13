package procedure

import (
	"encoding/json"
	"fmt"
	"path"
)

// IsStreamed tells whether the point's file at p (/point/...) is a streamed artifact or a file of a streamed directory
// artifact, by the paths StreamedPaths answered.
func IsStreamed(streamed map[string]bool, p string) bool {
	for ; p != "/point" && p != "/" && p != "."; p = path.Dir(p) {
		if streamed[p] {
			return true
		}
	}
	return false
}

// StreamedPaths are the paths of a frozen catalog's artifacts that a capture step's standard output writes: they
// stream into the seal and out of the fetch and never lie on a run volume. A file a capture step writes into /point
// itself is fetched onto the run volume of its restore, where the steps read it by its path.
func StreamedPaths(catalog []byte) (map[string]bool, error) {
	var c struct {
		Procedure *struct {
			Spec struct {
				Artifacts map[string]struct {
					Path string `json:"path"`
				} `json:"artifacts"`
				Actions struct {
					Capture []struct {
						Stdout *struct {
							Artifact string `json:"artifact"`
						} `json:"stdout"`
					} `json:"capture"`
				} `json:"actions"`
			} `json:"spec"`
		} `json:"procedure"`
	}
	if err := json.Unmarshal(catalog, &c); err != nil {
		return nil, fmt.Errorf("the point's catalog: %w", err)
	}
	if c.Procedure == nil {
		return nil, fmt.Errorf("the point's catalog names no procedure")
	}
	out := map[string]bool{}
	for i, a := range c.Procedure.Spec.Actions.Capture {
		if a.Stdout == nil || a.Stdout.Artifact == "" {
			continue
		}
		art, ok := c.Procedure.Spec.Artifacts[a.Stdout.Artifact]
		if !ok || !pointPath.MatchString(art.Path) {
			return nil, fmt.Errorf("capture step %d writes the undeclared artifact %s", i+1, a.Stdout.Artifact)
		}
		out[art.Path] = true
	}
	return out, nil
}
