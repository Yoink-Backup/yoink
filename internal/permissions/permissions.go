// Package permissions holds every Kubernetes API request the platform's components make, as RBAC rules, one section
// per component named by its role in a deployment (declared/<role>.yaml). The components' tests record the requests
// they see each component make and fail on one its section does not grant (package recorded), `yoink permissions`
// prints all sections with the version, and each release's images hold that document at /permissions.yaml, so a
// deployment's pin step can check its roles against exactly the version it pins.
package permissions

import (
	"embed"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

//go:embed declared/*.yaml
var declared embed.FS

// Section is one component's rules, in the shape of RBAC's: those it needs in every namespace (its ClusterRole), those
// it needs in one namespace alone (its Role of the same name there), and the verbs it needs on the deployment's
// subject and input kinds, which the deployment names (the store kinds).
type Section struct {
	Cluster   []Rule   `json:"cluster,omitempty"`
	Namespace []Rule   `json:"namespace,omitempty"`
	Subjects  []string `json:"subjects,omitempty"`
}

// Rule is one RBAC rule: verbs on resources of API groups, restricted to the named objects when ResourceNames is set.
type Rule struct {
	APIGroups     []string `json:"apiGroups"`
	Resources     []string `json:"resources"`
	Verbs         []string `json:"verbs"`
	ResourceNames []string `json:"resourceNames,omitempty"`
}

// Roles are the sections by role name.
func Roles() (map[string]Section, error) {
	files, err := declared.ReadDir("declared")
	if err != nil {
		return nil, err
	}
	roles := map[string]Section{}
	for _, f := range files {
		raw, err := declared.ReadFile(path.Join("declared", f.Name()))
		if err != nil {
			return nil, err
		}
		var s Section
		if err := yaml.UnmarshalStrict(raw, &s); err != nil {
			return nil, fmt.Errorf("%s: %w", f.Name(), err)
		}
		if len(s.Cluster) == 0 && len(s.Namespace) == 0 {
			return nil, fmt.Errorf("%s declares no rule", f.Name())
		}
		roles[strings.TrimSuffix(f.Name(), ".yaml")] = s
	}
	if len(roles) == 0 {
		return nil, errors.New("no role is declared")
	}
	return roles, nil
}

// Role is one role's section.
func Role(name string) (Section, error) {
	roles, err := Roles()
	if err != nil {
		return Section{}, err
	}
	s, ok := roles[name]
	if !ok {
		return Section{}, fmt.Errorf("role %s is not declared (internal/permissions/declared/%s.yaml)", name, name)
	}
	return s, nil
}

// Document is the declaration as a release publishes it: its version first, then every role's section.
func Document(version string) ([]byte, error) {
	roles, err := Roles()
	if err != nil {
		return nil, err
	}
	body, err := yaml.Marshal(map[string]any{"roles": roles})
	if err != nil {
		return nil, err
	}
	head := "version: " + version + "\n" +
		"# The Kubernetes API requests of each of the platform's components, by its role: `cluster` in every namespace (its\n" +
		"# ClusterRole), `namespace` in one namespace alone (its Role of the same name there) and `subjects`, the verbs on\n" +
		"# the deployment's subject and input kinds (the store kinds).\n"
	return append([]byte(head), body...), nil
}

// Grants reports whether the section allows one request: the cluster rules anywhere, the namespace rules in the
// role's own namespace. A rule with names allows only those objects.
func (s Section) Grants(own bool, group, resource, verb, name string) bool {
	rules := s.Cluster
	if own {
		rules = append(slices.Clone(s.Cluster), s.Namespace...)
	}
	for _, r := range rules {
		if slices.Contains(r.APIGroups, group) && slices.Contains(r.Resources, resource) && slices.Contains(r.Verbs, verb) &&
			(len(r.ResourceNames) == 0 || slices.Contains(r.ResourceNames, name)) {
			return true
		}
	}
	return false
}
