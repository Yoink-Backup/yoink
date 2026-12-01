package v1alpha2_test

import (
	"strings"
	"testing"
)

// Only a quota of scope Namespace names namespaces: a cluster's quota counts every data set and has no list to
// misread.
func TestABackupQuotaNamesNamespacesOnlyForTheNamespaceScope(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_backupquotas.yaml")
	for doc, refused := range map[string]bool{
		`spec: {scope: Cluster, storedBytes: 2Ti}`:                                             false,
		`spec: {scope: Namespace, storedBytes: 200Gi}`:                                         false,
		`spec: {scope: Namespace, namespaces: [shop], storedBytes: 50Gi, enforcement: Refuse}`: false,
		`spec: {scope: Cluster, namespaces: [shop], storedBytes: 50Gi}`:                        true,
	} {
		got := validate(t, v, s, doc)
		if refused != strings.Contains(got, "Only a quota of scope Namespace names namespaces") {
			t.Errorf("%s: %q", doc, got)
		}
	}
}
