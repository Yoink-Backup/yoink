package switchover

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/replay"
)

// imagePlan runs its actions in the stock busybox image: the first writes a secret binding and a plain output, the
// second reads the binding, proves its root read-only and /work and /tmp writable, and its parameters expanded.
const imagePlan = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupRuntime
metadata: {name: busybox}
spec:
  image:
    platform: linux/amd64
    # busybox:1.37.0
    digest: sha256:66a6306db78bf2dbf3487f293aa8d6990d8e506fdffab9cc43fe422becf886e4
    sources: [{registry: docker.io/library/busybox}]
  files:
    mountPath: /procedure
    items:
      make.sh: |
        set -eu
        mkdir -p /work/out/api
        printf https://target.example.com > /work/out/api/server
        printf made > /work/out/summary
        printf '{"made":true}' > /work/record.json
      use.sh: |
        set -eu
        test "$(cat /bindings/api/server)" = https://target.example.com
        if touch /root-is-writable 2>/dev/null; then echo "the root is writable" >&2; exit 1; fi
        touch /tmp/scratch /work/used
        test "$1" = "--name=hello"
        test "$2" = one && test "$3" = two
        printf used > /work/out/summary
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBindingFormat
metadata: {name: kubernetes-api}
spec: {}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: make}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: busybox}
  run: {exec: [/bin/sh, /procedure/make.sh]}
  outputs:
    - {name: api, path: /work/out/api, binding: true, secret: true}
    - {name: summary, path: /work/out/summary}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: use}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: busybox}
  parameters:
    name: {type: string}
    items: {type: list}
  bindings:
    api: {formatRef: kubernetes-api}
  run: {exec: [/bin/sh, /procedure/use.sh, '--name=$(parameters.name)', '$(parameters.items[*])']}
  outputs:
    - {name: summary, path: /work/out/summary}
  idempotent: true
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverPlan
metadata: {name: image}
spec:
  mode: fresh
  source: {cluster: a}
  target: {cluster: b}
  repositories: [{site: s, bucket: region-a/b}]
  bindings:
    - {name: api, formatRef: kubernetes-api, from: {phase: provision, step: make, output: api}}
  phases:
    provision:
      steps:
        - {name: make, type: action, actionRef: make}
        - {name: use, type: action, actionRef: use, with: {name: hello, items: [one, two]}, bind: {api: api}}
`

// The engine runs an action in its runtime's upstream image as the platform runs a step: with podman or docker,
// read-only root, the runtime's files, the work directory, a binding from an earlier step's secret output and the
// parameters expanded. YOINK_PROCEDURE_IMAGES=1 runs it (the pipeline's procedures job).
func TestAnActionRunsInItsRuntimesImage(t *testing.T) {
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to run the actions in their images")
	}
	engine, err := replay.NewCLI(os.Getenv("YOINK_ENGINE"))
	if err != nil {
		t.Fatal(err)
	}
	b := engineBundle(t, imagePlan)
	dir := t.TempDir()
	var errOut strings.Builder
	e, err := Open(Options{Bundle: b, Dir: dir, Engine: engine, Err: &errOut, Until: "provision"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Run(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	j, err := ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if j.Phases[0].Steps[0].Outputs["summary"] != "made" || j.Phases[0].Steps[1].Outputs["summary"] != "used" {
		t.Fatalf("outputs %+v", j.Phases[0].Steps)
	}
	if _, err := os.Stat(filepath.Join(e.StepDir(StepRef{"provision", "use"}), "work", "used")); err != nil {
		t.Fatal(err)
	}
}
