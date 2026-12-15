package v1alpha2_test

import (
	"strings"
	"testing"
)

// A step's or a recovery service's declared size requests CPU and memory and limits memory; a CPU limit is optional,
// since it throttles the container even on an idle node, and a namespace whose ResourceQuota bounds limits.cpu is the
// reason to declare one. Each request is a positive quantity no larger than its limit.
func TestDeclaredResourcesRequestCPUAndMemoryAndLimitMemory(t *testing.T) {
	procedure := `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: BackupProcedure
metadata: {name: p, namespace: shop}
spec:
  subjectTypes: [{apiVersion: v1, kind: ServiceAccount}]
  runtimeRef: {kind: BackupRuntime, name: r}
  targetProfileRef: t
  artifacts: {objects: {path: /point/objects.tar}}
  actions:
    capture: [{exec: [capture], resources: %s}]
    restore: [{exec: [restore]}]
    verify: [{exec: [verify]}]
`
	service := `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: RecoveryService
metadata: {name: api, namespace: shop}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: kube-apiserver}
  port: 6443
  dataPath: /data
  readiness: {exec: [true], timeout: 5m}
  resources: %s
`
	for file, doc := range map[string]string{
		"backup.yoink-backup.org_backupprocedures.yaml": procedure,
		"backup.yoink-backup.org_recoveryservices.yaml": service,
	} {
		v, s := validator(t, file)
		for size, message := range map[string]string{
			`{requests: {cpu: 100m, memory: 256Mi}, limits: {memory: 512Mi}}`:           "",
			`{requests: {cpu: 100m, memory: 256Mi}, limits: {cpu: "1", memory: 256Mi}}`: "",
			`{requests: {memory: 256Mi}, limits: {cpu: "1", memory: 512Mi}}`:            "requests of cpu and memory",
			`{requests: {cpu: 100m}, limits: {memory: 512Mi}}`:                          "requests of cpu and memory",
			`{limits: {cpu: "1", memory: 512Mi}}`:                                       "requests of cpu and memory",
			`{requests: {cpu: 100m, memory: 256Mi}, limits: {cpu: "1"}}`:                "requests of cpu and memory",
			`{requests: {cpu: "0", memory: 256Mi}, limits: {memory: 512Mi}}`:            "requests of cpu and memory",
			`{requests: {cpu: lots, memory: 256Mi}, limits: {memory: 512Mi}}`:           "requests of cpu and memory",
			`{requests: {cpu: "2", memory: 256Mi}, limits: {cpu: "1", memory: 512Mi}}`:  "no larger than its limit",
			`{requests: {cpu: 100m, memory: 1Gi}, limits: {memory: 512Mi}}`:             "no larger than its limit",
			`{requests: {cpu: 100m, memory: 256Mi}, limits: {cpu: "0", memory: 512Mi}}`: "no larger than its limit",
		} {
			got := validate(t, v, s, strings.Replace(doc, "%s", size, 1))
			if message == "" && got != "" {
				t.Errorf("%s: %s refused: %s", file, size, got)
			}
			if message != "" && !strings.Contains(got, message) {
				t.Errorf("%s: %s: got %q, want %q", file, size, got, message)
			}
		}
	}
}
