package deploy

import (
	"io/fs"
	"testing"

	"sigs.k8s.io/yaml"
)

// The binary carries every generated CRD, which the coordinator checks the cluster's against.
func TestTheBinaryCarriesTheGeneratedCRDs(t *testing.T) {
	files, err := fs.Glob(CRDs, "*.yaml")
	if err != nil || len(files) < 19 {
		t.Fatalf("%d CRDs embedded: %v", len(files), err)
	}
}

// Every CRD whose status reports conditions names the condition types its controllers set
// (backup.yoink-backup.org/condition-types), which switchover plan checks a wait on a condition against.
func TestEveryCRDWithConditionsNamesTheirTypes(t *testing.T) {
	files, err := fs.Glob(CRDs, "*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		raw, err := fs.ReadFile(CRDs, name)
		if err != nil {
			t.Fatal(err)
		}
		var crd struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				Versions []struct {
					Schema struct {
						OpenAPIV3Schema struct {
							Properties struct {
								Status struct {
									Properties map[string]any `json:"properties"`
								} `json:"status"`
							} `json:"properties"`
						} `json:"openAPIV3Schema"`
					} `json:"schema"`
				} `json:"versions"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, v := range crd.Spec.Versions {
			_, conditions := v.Schema.OpenAPIV3Schema.Properties.Status.Properties["conditions"]
			if _, named := crd.Metadata.Annotations["backup.yoink-backup.org/condition-types"]; conditions && !named {
				t.Errorf("%s reports conditions and names none of their types: add +kubebuilder:metadata:annotations=\"backup.yoink-backup.org/condition-types=<type>,...\"", name)
			}
		}
	}
}
