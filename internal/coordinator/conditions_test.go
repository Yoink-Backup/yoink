package coordinator

import (
	"io/fs"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/deploy"
)

// Every condition type the coordinator sets is one its kind's CRD names (backup.yoink-backup.org/condition-types), so
// that switchover plan takes a wait on it and refuses one on a condition nothing sets.
func TestTheCRDsNameTheConditionsTheCoordinatorSets(t *testing.T) {
	named := map[string][]string{}
	files, err := fs.Glob(deploy.CRDs, "*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		raw, err := fs.ReadFile(deploy.CRDs, name)
		if err != nil {
			t.Fatal(err)
		}
		var crd struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		named[crd.Metadata.Name] = strings.Split(crd.Metadata.Annotations["backup.yoink-backup.org/condition-types"], ",")
	}
	for crd, types := range map[string][]string{
		"datasets.backup.yoink-backup.org":                {ConditionCopyUnreleased, ConditionCopyPublic, "RecoveryBundle", ConditionTierKnown},
		"restores.backup.yoink-backup.org":                {Succeeded},
		"clusterbackupimports.backup.yoink-backup.org":    {"Ready"},
		"externalpointpolicies.backup.yoink-backup.org":   {ConditionCredentialFresh},
		"backupruntimes.backup.yoink-backup.org":          {"ReplacementsVerified"},
		"clusterbackupruntimes.backup.yoink-backup.org":   {"ReplacementsVerified"},
		"backupprocedures.backup.yoink-backup.org":        {"ReplacementsVerified"},
		"clusterbackupprocedures.backup.yoink-backup.org": {"ReplacementsVerified"},
	} {
		for _, typ := range types {
			if !slices.Contains(named[crd], typ) {
				t.Errorf("the CRD %s does not name the condition %s the coordinator sets (it names %v)", crd, typ, named[crd])
			}
		}
	}
}
