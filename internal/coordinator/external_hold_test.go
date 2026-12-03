package coordinator

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
)

// restricting marks the restore step at index i as one that restricts the copy.
func restricting(i int, value bool) func(spec map[string]any) {
	return func(spec map[string]any) {
		spec["actions"].(map[string]any)["restore"].([]any)[i].(map[string]any)["restricts"] = value
	}
}

// restoreJobOf starts a Restore of the procedure as change makes it and returns its restore Job.
func restoreJobOf(t *testing.T, change func(spec map[string]any)) (*copyRestoreEnv, *batch.Job) {
	t.Helper()
	e := newCopyRestoreEnv(t, api.ModeDrill, change)
	e.move()
	e.listed()
	if st := e.move(); stepState(st, "restore") != api.Running {
		t.Fatalf("the restore: %+v", st.Steps)
	}
	return e, e.job("restore")
}

func initContainer(job *batch.Job, name string) *core.Container {
	for i, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == name {
			return &job.Spec.Template.Spec.InitContainers[i]
		}
	}
	return nil
}

// A restore step that restricts the copy is followed by the restore's hold, before the next step and its inspect: the
// platform's own program in the platform's image, with no credential, reading the restore steps' files only, which
// names the copy for the coordinator's reading and ends after 30 seconds.
func TestARestrictingStepIsFollowedByTheRestoresHold(t *testing.T) {
	e, restore := restoreJobOf(t, restricting(1, true))
	if got := containers(restore); got != "restore-1 inspect-2 restore-2 hold-2 inspect-3 restore-3" {
		t.Fatalf("the restore Job: %s", got)
	}
	hold := initContainer(restore, "hold-2")
	if hold.Image != e.lister.PlatformImage || strings.Join(hold.Command, " ") != "/yoink" || strings.Join(hold.Args, " ") != "external-hold" ||
		len(hold.EnvFrom) != 0 || len(hold.Env) != 1 || hold.Env[0].Name != ListPlanEnv || hold.Env[0].ValueFrom != nil {
		t.Fatalf("the hold: %+v", hold)
	}
	if len(hold.VolumeMounts) != 1 || hold.VolumeMounts[0].Name != "work" || hold.VolumeMounts[0].MountPath != "/work" || !hold.VolumeMounts[0].ReadOnly {
		t.Fatalf("the hold's mounts: %+v", hold.VolumeMounts)
	}
	if !reflect.DeepEqual(hold.SecurityContext, restrictedContainer()) || !reflect.DeepEqual(hold.Resources, CheckResources) {
		t.Fatalf("the hold's security and size: %+v %+v", hold.SecurityContext, hold.Resources)
	}
	var plan externalpoints.HoldPlan
	if err := json.Unmarshal([]byte(hold.Env[0].Value), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.CopyName != restoreCopy || plan.Seconds != 30 || plan.Copy == nil || plan.Copy.From != "copy.json" || plan.Copy.ID != "id" || plan.Copy.Name != "name" {
		t.Fatalf("the hold's plan: %+v", plan)
	}
	// the inspect still guards the step right after it, and the report is the same
	if guards := inspects(t, restore); len(guards) != 2 || guards[1].Guards != "restore-3" {
		t.Fatalf("the inspects: %+v", guards)
	}
	if report := restore.Spec.Template.Spec.Containers; len(report) != 1 || report[0].Name != listReportContainer {
		t.Fatalf("the report: %+v", report)
	}
}

// The last step may restrict too: the hold is then the last init container before the report.
func TestALastRestrictingStepIsHeldBeforeTheReport(t *testing.T) {
	_, restore := restoreJobOf(t, restricting(2, true))
	if got := containers(restore); got != "restore-1 inspect-2 restore-2 inspect-3 restore-3 hold-3" {
		t.Fatalf("the restore Job: %s", got)
	}
}

// A procedure whose steps restrict nothing builds the Job it always built, with restricts false as without it.
func TestARestoreWithoutRestrictingStepsHasNoHold(t *testing.T) {
	_, without := restoreJobOf(t, nil)
	_, unset := restoreJobOf(t, restricting(1, false))
	if got := containers(without); got != "restore-1 inspect-2 restore-2 inspect-3 restore-3" {
		t.Fatalf("the restore Job: %s", got)
	}
	if !reflect.DeepEqual(without.Spec, unset.Spec) {
		t.Fatal("restricts: false changed the restore Job")
	}
}

// A hold is neither a step nor a failure: the Restore records the restore steps the report names as before, and
// goes on to verify once the Job ended, whatever the coordinator's reading during the hold showed.
func TestARestoreThatHeldRecordsItsStepsAsBefore(t *testing.T) {
	e, _ := restoreJobOf(t, restricting(1, true))
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
	st := e.move()
	if stepState(st, "restore") != api.Succeeded || stepState(st, "verify") != api.Running || st.External.Copy == nil || st.External.Copy.ID != "copy-1" {
		t.Fatalf("after the restore Job: %+v %+v", st.Steps, st.External)
	}
	for _, s := range st.Steps {
		if strings.HasPrefix(s.Name, "hold") {
			t.Fatalf("a hold recorded as a step: %+v", st.Steps)
		}
	}
}
