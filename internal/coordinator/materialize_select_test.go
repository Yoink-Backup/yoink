package coordinator

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// materializeArgs runs a drill to its materialize step and returns the step Job's arguments and mounts.
func materializeArgs(t *testing.T, e *env, restore *unstructured.Unstructured, cat catalogs) (string, []core.VolumeMount) {
	t.Helper()
	untilMaterialize(t, e, restore, cat)()
	job, err := e.kube.BatchV1().Jobs(restore.GetNamespace()).Get(t.Context(), shortName(string(restore.GetUID()), "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("materialize Job: %v", err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	return strings.Join(c.Args, " "), c.VolumeMounts
}

// A step that names the keys an earlier step chose writes those instead of a sample, and reads the file from /work.
func TestADrillWritesTheKeysAnEarlierStepChoseInsteadOfASample(t *testing.T) {
	e, restore, cat := materializeEnvWith(t, map[string]any{"artifact": "blobs", "destination": "target.replayBucket", "preserveObjectKeys": true,
		"keysFrom": "/work/chosen.json"}, targetBucketKeys...)
	args, mounts := materializeArgs(t, e, restore, cat)
	if !strings.Contains(args, "--keys-from /work/chosen.json") || strings.Contains(args, "--sample") {
		t.Fatalf("materialize Job: %s", args)
	}
	if !slices.ContainsFunc(mounts, func(m core.VolumeMount) bool { return m.MountPath == "/work" && m.SubPath == "work" && m.ReadOnly }) {
		t.Fatalf("the chosen keys' file is read from /work: %+v", mounts)
	}

	e, restore, cat = materializeEnvWith(t, map[string]any{"artifact": "blobs", "destination": "work/repository", "preserveObjectKeys": true,
		"keysFrom": "/work/chosen.json"})
	if args, _ := materializeArgs(t, e, restore, cat); !strings.Contains(args, "--keys-from /work/chosen.json") || !strings.Contains(args, "--materialize-dir /work/repository") {
		t.Fatalf("materialize Job: %s", args)
	}
}

// withRestoreTests gives the DataSet's tier restore-test rules.
func withRestoreTests(t *testing.T, e *env, every ...string) {
	t.Helper()
	tier, err := e.platform.Resource(api.BackupTiers).Get(t.Context(), "t1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var rules []any
	for _, ev := range every {
		rules = append(rules, map[string]any{"every": ev, "select": []any{"latest"}})
	}
	_ = unstructured.SetNestedSlice(tier.Object, rules, "spec", "restoreTests")
	if _, err := e.platform.Resource(api.BackupTiers).Update(t.Context(), tier, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// A drill of a step with verifyWithin reads back the copies stored since the previous drill could see them and this
// slot's share of the older ones: as many slots as the tier's shortest restore-test interval fits into verifyWithin.
func TestADrillReadsBackItsSlotOfTheOlderCopiesWithinVerifyWithin(t *testing.T) {
	e, restore, cat := materializeEnvWith(t, map[string]any{"artifact": "blobs", "destination": "target.replayBucket", "preserveObjectKeys": true,
		"verifyWithin": "720h"}, targetBucketKeys...)
	withRestoreTests(t, e, "336h", "168h")
	args, _ := materializeArgs(t, e, restore, cat)
	interval := 168 * time.Hour
	slot := (e.now.Unix() / int64(interval.Seconds())) % 5
	newAfter := e.now.Add(-interval - 24*time.Hour).UTC().Format(time.RFC3339)
	for _, want := range []string{"--verify-slices 5", fmt.Sprintf("--verify-slot %d", slot), "--verify-new-after " + newAfter, "--sample"} {
		if !strings.Contains(args, want) {
			t.Errorf("materialize Job without %q: %s", want, args)
		}
	}
	finishJob(t, e, restore.GetNamespace(), shortName(string(restore.GetUID()), "r1"), "materialize", map[string]any{"result": map[string]any{
		"verified": 1200, "verifiedBytes": 12_000_000_000, "written": 30, "writtenBytes": 300_000_000, "sampled": true, "skipped": 3800, "milliseconds": 60_000}}, false)
	r := e.runner()
	r.Catalogs = cat
	b, _ := e.platform.Resource(Restores).Namespace(restore.GetNamespace()).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	if err := r.ReconcileRestore(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	b, _ = e.platform.Resource(Restores).Namespace(restore.GetNamespace()).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	i := slices.IndexFunc(s.Steps, func(st api.Step) bool { return st.Name == "restore-1" })
	if i < 0 || !strings.Contains(s.Steps[i].Message, "skipped 3800 already checked within 720h") || len(s.ObjectSets) != 1 || s.ObjectSets[0].SkippedObjects != 3800 {
		t.Fatalf("steps %+v, object sets %+v", s.Steps, s.ObjectSets)
	}
}

// Without a restore-test rule in the tier, verifyWithin cannot tell when the previous drill was: the drill checks
// every object.
func TestADrillWithoutARestoreTestRuleChecksEveryObject(t *testing.T) {
	e, restore, cat := materializeEnvWith(t, map[string]any{"artifact": "blobs", "destination": "target.replayBucket", "preserveObjectKeys": true,
		"verifyWithin": "720h"}, targetBucketKeys...)
	if args, _ := materializeArgs(t, e, restore, cat); strings.Contains(args, "--verify-") {
		t.Fatalf("materialize Job: %s", args)
	}
}
