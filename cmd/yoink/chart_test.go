package main

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/deploycheck"
)

// TestThisBuildAcceptsTheChartsDeployment: every container the chart renders, with its example values and without the
// recipes, which render no container, runs a command line and files this build parses (`yoink check-deployment`), so the chart and the program
// of one commit fit. Needs helm; skipped without it.
func TestThisBuildAcceptsTheChartsDeployment(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	image := "ghcr.io/yoink-backup/yoink@sha256:" + strings.Repeat("1", 64)
	var out, stderr bytes.Buffer
	cmd := exec.Command(helm, "template", "yoink", "deploy/charts/yoink", "-n", "yoink", "--kube-version", "1.37.0",
		"-f", "deploy/charts/yoink/ci/example-values.yaml",
		"--set", "recipes=null",
		"--set", "web.enableJobs=true",
		// the recovery bundle: the coordinator's --bundle-config names a file the deployment renders
		"--set", "recoveryBundle.enabled=true", "--set", "recoveryBundle.toolImage=registry.example/crane@sha256:"+strings.Repeat("5", 64),
		"--set", "recoveryBundle.stores={region-a/bundles-a}", "--set", "recoveryBundle.endpoints={region-a=https://s3.region-a.example.com}",
		"--set", "recoveryBundle.credentialsSecret=bundle-key")
	cmd.Dir = moduleRoot
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("helm template: %v: %s", err, stderr.String())
	}
	lines, err := deploycheck.Check(&out, image, deployedProgram(t.Context()))
	if err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(lines, "\n"))
	}
	if len(lines) < 7 {
		t.Fatalf("checked only %d containers:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	for _, command := range []string{"copier", "reader", "api"} {
		if !strings.Contains(strings.Join(lines, "\n")+"\n", ": "+command+"\n") {
			t.Errorf("checked no %s:\n%s", command, strings.Join(lines, "\n"))
		}
	}
}
