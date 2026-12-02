package v1alpha2_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	celgo "github.com/google/cel-go/cel"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel/model"
	"k8s.io/apimachinery/pkg/util/version"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
	"sigs.k8s.io/yaml"
)

// Every rule of every CRD also compiles where aggregate literals must be homogeneous, as stricter CEL checkers than
// the API server's require (a list literal that mixes lists and other values is refused there): with the schema's
// types, and with self of no known type, as tools that evaluate the rules as admission policies over the plain object
// see it. So those tools read them all.
func TestEveryRuleCompilesWithHomogeneousLiterals(t *testing.T) {
	base := environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion())
	homogeneous := []celgo.EnvOption{celgo.HomogeneousAggregateLiterals()}
	strict, err := base.Extend(environment.VersionedOptions{IntroducedVersion: version.MajorMinor(1, 0), EnvOptions: homogeneous})
	if err != nil {
		t.Fatal(err)
	}
	untyped, err := strict.Extend(environment.VersionedOptions{IntroducedVersion: version.MajorMinor(1, 0),
		EnvOptions: []celgo.EnvOption{celgo.Variable("self", celgo.DynType), celgo.Variable("oldSelf", celgo.DynType)}})
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := untyped.Env(environment.NewExpressions)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("../../../deploy/charts/yoink/files/crds/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRDs: %v", err)
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		for _, v := range crd.Spec.Versions {
			var internal apiextensions.JSONSchemaProps
			if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v.Schema.OpenAPIV3Schema, &internal, nil); err != nil {
				t.Fatal(err)
			}
			s, err := schema.NewStructural(&internal)
			if err != nil {
				t.Fatal(err)
			}
			var walk func(path string, s *schema.Structural, root bool)
			walk = func(path string, s *schema.Structural, root bool) {
				if len(s.XValidations) > 0 {
					results, err := cel.Compile(s, model.SchemaDeclType(s, root), celconfig.PerCallLimit, strict, cel.NewExpressionsEnvLoader())
					if err != nil {
						t.Fatalf("%s %s: %v", filepath.Base(file), path, err)
					}
					for i, r := range results {
						if r.Error != nil {
							t.Errorf("%s %s: rule %q: %v", filepath.Base(file), path, strings.TrimSpace(s.XValidations[i].Rule), r.Error)
						}
					}
					for _, rule := range s.XValidations {
						if _, iss := dyn.Compile(rule.Rule); iss.Err() != nil {
							t.Errorf("%s %s: rule %q with self of no known type: %v", filepath.Base(file), path, strings.TrimSpace(rule.Rule), iss.Err())
						}
					}
				}
				for name, p := range s.Properties {
					walk(path+"."+name, &p, false)
				}
				if s.Items != nil {
					walk(path+"[]", s.Items, false)
				}
				if s.AdditionalProperties != nil && s.AdditionalProperties.Structural != nil {
					walk(path+"{}", s.AdditionalProperties.Structural, false)
				}
			}
			walk(crd.Name, s, true)
		}
	}
}
