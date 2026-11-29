package permissions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"sigs.k8s.io/yaml"
)

// ChartRules is the Helm chart's generated file of rules (deploy/charts/yoink/templates/_permissions.tpl): per role
// the templates yoink.rules.<role>.cluster and yoink.rules.<role>.namespace, each the role's declared rules as a YAML
// list, which the chart's ClusterRoles and Roles include. A chart role thus grants exactly what the components' tests
// record, and the package's test fails when the file and the declaration differ.
func ChartRules() ([]byte, error) {
	roles, err := Roles()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(roles))
	for name := range roles {
		names = append(names, name)
	}
	slices.Sort(names)
	var out bytes.Buffer
	out.WriteString("{{- /* Generated from internal/permissions/declared by internal/permissions.ChartRules: do not edit. Each role's\n" +
		"rules, as its component's tests record its Kubernetes API requests; YOINK_UPDATE_CHART=1 go test ./internal/permissions\n" +
		"rewrites this file. */ -}}\n")
	for _, name := range names {
		s := roles[name]
		for _, scope := range []struct {
			name  string
			rules []Rule
		}{{"cluster", s.Cluster}, {"namespace", s.Namespace}} {
			fmt.Fprintf(&out, "\n{{- define \"yoink.rules.%s.%s\" -}}\n", name, scope.name)
			if len(scope.rules) == 0 {
				out.WriteString("[]\n")
			} else {
				body, err := yaml.Marshal(scope.rules)
				if err != nil {
					return nil, err
				}
				out.Write(body)
			}
			out.WriteString("{{- end -}}\n")
		}
		fmt.Fprintf(&out, "\n{{- define \"yoink.rules.%s.subjects\" -}}\n%s{{- end -}}\n", name, subjectVerbs(s.Subjects))
	}
	return out.Bytes(), nil
}

// subjectVerbs is a role's verbs on the subject kinds as a JSON list.
func subjectVerbs(verbs []string) string {
	body, err := json.Marshal(append([]string{}, verbs...))
	if err != nil {
		panic(err) // a list of strings always marshals
	}
	return string(body) + "\n"
}
