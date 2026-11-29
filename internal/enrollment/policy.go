// Package enrollment assigns the platform's procedures to resource instances selected by administrator policy.
package enrollment

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Policy is the spec of a cluster BackupEnrollmentPolicy.
type Policy struct {
	Subjects            []Selector `json:"subjects"`
	ProcedureRef        Procedure  `json:"procedureRef"`
	InstanceAnnotation  Annotation `json:"instanceAnnotation"`
	NamespaceAnnotation Annotation `json:"namespaceAnnotation"`
	DefaultEnrollment   Default    `json:"defaultEnrollment"`
	TierAssignment      Tiers      `json:"tierAssignment"`
	// InstanceTierAnnotation and NamespaceTierAnnotation let operators choose the tier of one subject, or of every
	// subject in a namespace, over TierAssignment: the annotation's value names one of the platform's BackupTiers.
	InstanceTierAnnotation  TierAnnotation `json:"instanceTierAnnotation"`
	NamespaceTierAnnotation TierAnnotation `json:"namespaceTierAnnotation"`
}

// Selector locates Kubernetes resources by exact API version and kind.
type Selector struct {
	APIVersion       string `json:"apiVersion"`
	Kind             string `json:"kind"`
	Scope            string `json:"scope"`
	Namespace        string `json:"namespace"`
	Name             string `json:"name"`
	LabelSelector    string `json:"labelSelector"`
	DataSetNamespace string `json:"dataSetNamespace"`
	BindingRef       string `json:"bindingRef"`
}

// Procedure names a shared procedure or one local to its DataSet.
type Procedure struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// Annotation declares the operator's allowed enrollment choices.
type Annotation struct {
	Key    string   `json:"key"`
	Values []string `json:"values"`
}

// ClusterMatch lists the installation identities for a default-on policy.
type ClusterMatch struct {
	ClusterNameIn []string `json:"clusterNameIn"`
}

// Default sets enrollment where operators have supplied no annotation.
type Default struct {
	EnabledWhen ClusterMatch `json:"enabledWhen"`
	Otherwise   string       `json:"otherwise"`
}

// TierAnnotation names the annotation whose value chooses a subject's tier, by a BackupTier's exact name.
type TierAnnotation struct {
	Key string `json:"key"`
}

// Tiers assigns the administrator's tier to subjects according to the installed cluster identity.
type Tiers struct {
	ByCluster map[string]string `json:"byCluster"`
	Otherwise string            `json:"otherwise"`
}

func (p Policy) decide(cluster string, namespace, instance map[string]string) (string, error) {
	for _, input := range []struct {
		rule        Annotation
		annotations map[string]string
	}{
		{p.InstanceAnnotation, instance}, {p.NamespaceAnnotation, namespace},
	} {
		if input.rule.Key == "" {
			continue
		}
		if value, present := input.annotations[input.rule.Key]; present {
			if !slices.Contains(input.rule.Values, value) {
				return "", fmt.Errorf("invalid enrollment annotation %q", input.rule.Key)
			}
			return value, nil
		}
	}
	if slices.Contains(p.DefaultEnrollment.EnabledWhen.ClusterNameIn, cluster) {
		return "enabled", nil
	}
	return p.DefaultEnrollment.Otherwise, nil
}

// tier is a subject's tier: its own tier annotation's, else its namespace's, else the cluster's default, else the
// policy's. An annotation value that names no tier known holds is an error.
func (p Policy) tier(cluster string, namespace, instance map[string]string, known func(string) bool) (string, error) {
	for _, input := range []struct {
		rule        TierAnnotation
		annotations map[string]string
	}{
		{p.InstanceTierAnnotation, instance}, {p.NamespaceTierAnnotation, namespace},
	} {
		if input.rule.Key == "" {
			continue
		}
		if value, present := input.annotations[input.rule.Key]; present {
			if !known(value) {
				return "", fmt.Errorf("invalid tier annotation %q: %q names no tier of the platform", input.rule.Key, value)
			}
			return value, nil
		}
	}
	if tier := p.TierAssignment.ByCluster[cluster]; tier != "" {
		return tier, nil
	}
	return p.TierAssignment.Otherwise, nil
}

// tierAnnotations reports whether the policy lets an annotation choose a tier.
func (p Policy) tierAnnotations() bool {
	return p.InstanceTierAnnotation.Key != "" || p.NamespaceTierAnnotation.Key != ""
}

func (p Policy) validate() error {
	if len(p.Subjects) == 0 || len(validation.IsDNS1123Subdomain(p.ProcedureRef.Name)) != 0 || p.TierAssignment.Otherwise == "" {
		return fmt.Errorf("subjects, a named procedure and a default tier are required")
	}
	switch p.ProcedureRef.Kind {
	case "ClusterBackupProcedure":
		if p.ProcedureRef.Namespace != "" {
			return fmt.Errorf("a cluster procedure cannot name a namespace")
		}
	case "BackupProcedure":
		if len(validation.IsDNS1123Label(p.ProcedureRef.Namespace)) != 0 {
			return fmt.Errorf("a namespaced procedure needs a namespace")
		}
	default:
		return fmt.Errorf("unknown procedure scope %q", p.ProcedureRef.Kind)
	}
	if !slices.Contains([]string{"enabled", "disabled", "explicitDataSet"}, p.DefaultEnrollment.Otherwise) {
		return fmt.Errorf("unknown enrollment default")
	}
	for _, a := range []Annotation{p.InstanceAnnotation, p.NamespaceAnnotation} {
		if a.Key == "" && len(a.Values) == 0 {
			continue
		}
		if len(validation.IsQualifiedName(a.Key)) != 0 || len(a.Values) == 0 {
			return fmt.Errorf("invalid annotation definition")
		}
		for _, v := range a.Values {
			if v != "enabled" && v != "disabled" {
				return fmt.Errorf("unknown enrollment annotation value %q", v)
			}
		}
	}
	for _, a := range []TierAnnotation{p.InstanceTierAnnotation, p.NamespaceTierAnnotation} {
		if a.Key != "" && len(validation.IsQualifiedName(a.Key)) != 0 {
			return fmt.Errorf("invalid tier annotation key %q", a.Key)
		}
	}
	for _, s := range p.Subjects {
		if s.APIVersion == "" || s.Kind == "" {
			return fmt.Errorf("a subject selector requires apiVersion and kind")
		}
		ns := s.Namespace
		switch s.Scope {
		case "", "Namespaced":
			if s.DataSetNamespace != "" {
				return fmt.Errorf("namespaced subjects must use their own namespace")
			}
		case "Cluster":
			if s.Namespace != "" || len(validation.IsDNS1123Label(s.DataSetNamespace)) != 0 {
				return fmt.Errorf("cluster subjects need a DataSet namespace")
			}
			ns = s.DataSetNamespace
		default:
			return fmt.Errorf("unknown subject scope %q", s.Scope)
		}
		if p.ProcedureRef.Kind == "BackupProcedure" && ns != p.ProcedureRef.Namespace {
			return fmt.Errorf("procedure and DataSet namespaces differ")
		}
		if _, err := labels.Parse(s.LabelSelector); err != nil {
			return fmt.Errorf("subject selector: %w", err)
		}
	}
	return nil
}
