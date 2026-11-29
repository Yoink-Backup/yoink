package permissions

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestASectionGrantsByRule(t *testing.T) {
	s := Section{
		Cluster:   []Rule{{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, Verbs: []string{"get"}, ResourceNames: []string{"yoink-step"}}},
		Namespace: []Rule{{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"create"}}},
	}
	cases := []struct {
		own                         bool
		group, resource, verb, name string
		want                        bool
	}{
		{false, "", "serviceaccounts", "get", "yoink-step", true},
		{false, "", "serviceaccounts", "get", "other", false},
		{true, "", "serviceaccounts", "get", "yoink-step", true}, // a cluster rule holds in the own namespace too
		{true, "coordination.k8s.io", "leases", "create", "", true},
		{false, "coordination.k8s.io", "leases", "create", "", false}, // a namespace rule only there
		{false, "", "serviceaccounts", "delete", "yoink-step", false},
	}
	for _, c := range cases {
		if got := s.Grants(c.own, c.group, c.resource, c.verb, c.name); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// The published document names the version first and every declared role's section, as written.
func TestTheDocumentHoldsEveryRoleWithTheVersion(t *testing.T) {
	roles, err := Roles()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := roles["yoink-coordinator"]; !ok {
		t.Fatalf("roles %v", roles)
	}
	doc, err := Document("0.27.0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(doc), "version: 0.27.0\n") {
		t.Errorf("document %q", doc)
	}
	var parsed struct {
		Version string             `json:"version"`
		Roles   map[string]Section `json:"roles"`
	}
	if err := yaml.UnmarshalStrict(doc, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Roles) != len(roles) || len(parsed.Roles["yoink-coordinator"].Namespace) == 0 {
		t.Errorf("roles %v", parsed.Roles)
	}
}

// Every declared role is one some package's tests record (recorded.For or recorded.Account), unless its file says its rules are declared
// by hand: a declaration no test holds to the code would drift from it unseen.
func TestEveryRoleIsRecordedByATest(t *testing.T) {
	roles, err := Roles()
	if err != nil {
		t.Fatal(err)
	}
	recorder := regexp.MustCompile(`recorded\.(?:For|Account)\(([^\n]*)\)`)
	literal := regexp.MustCompile(`"([^"]*)"`)
	named := map[string]bool{}
	err = filepath.WalkDir(filepath.Join("..", ".."), func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(file, "_test.go") {
			return err
		}
		source, err := os.ReadFile(file)
		for _, call := range recorder.FindAllSubmatch(source, -1) {
			for _, name := range literal.FindAllSubmatch(call[1], -1) {
				named[string(name[1])] = true
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for role := range roles {
		raw, err := declared.ReadFile("declared/" + role + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		if !named[role] && !strings.Contains(string(raw), "declared by hand") {
			t.Errorf("no test records role %s, and its declaration does not say it is declared by hand", role)
		}
	}
}
