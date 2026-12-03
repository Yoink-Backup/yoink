package coordinator

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"

	core "k8s.io/api/core/v1"
)

// restrictHold is how long a restore holds after a step that restricts the copy: the time the coordinator has to read
// the copy with the procedure's access action while the copy is still stable at its maker's, before the next step
// changes it again. The restore goes on after it whatever that reading showed.
const restrictHold = 30 * time.Second

// holdAfterRestricting is the restore Job's container after each step that restricts the copy, hold-<n> after
// restore-<n>: the platform's program, which names the copy once it reads it from the restore steps' files and ends
// after restrictHold. It holds no credential and reads /work only.
func holdAfterRestricting(image string, mapping *externalpoints.CopyMapping, copyName string) func(i int, step externalStep) ([]core.Container, error) {
	return func(i int, step externalStep) ([]core.Container, error) {
		if !step.Restricts {
			return nil, nil
		}
		raw, err := json.Marshal(externalpoints.HoldPlan{Copy: mapping, CopyName: copyName, Seconds: int(restrictHold / time.Second)})
		if err != nil {
			return nil, err
		}
		return []core.Container{{
			Name: fmt.Sprintf("hold-%d", i+1), Image: image, Command: []string{"/yoink"}, Args: []string{"external-hold"},
			Env:             []core.EnvVar{{Name: ListPlanEnv, Value: string(raw)}},
			SecurityContext: restrictedContainer(), Resources: CheckResources,
			VolumeMounts: []core.VolumeMount{{Name: "work", MountPath: "/work", ReadOnly: true}},
		}}, nil
	}
}
