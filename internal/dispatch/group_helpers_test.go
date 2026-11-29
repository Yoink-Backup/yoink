package dispatch

import (
	core "k8s.io/api/core/v1"
)

// oneStep is the approved step of a one-step Job whose step's digest is pin.
func oneStep(pin string) []ApprovedStep {
	return []ApprovedStep{{Container: "step-1", StepDigest: pin}}
}

// stepInits are the init containers of a Job of one step: the claim of the group's ticket, the install and the step's
// container, running in image.
func stepInits(image, pin string, resources core.ResourceRequirements) []core.Container {
	return []core.Container{
		{Name: ClaimContainer, Image: image, Command: []string{"/yoink"}, Args: []string{"procedure-claim", "--journal", "journal", "--ticket", "ticket", "--digest", GroupDigest(pin)}},
		{Name: InstallContainer, Image: image, Command: []string{"/yoink"}, Args: []string{"install", "/tools/yoink"}},
		{Name: "step-1", Image: image, Command: []string{"/tools/yoink"}, Args: []string{"procedure-step", "--digest", pin}, Resources: resources},
	}
}

// doneContainers are a step Job's containers: the done container alone.
func doneContainers(image string) []core.Container {
	return []core.Container{{Name: DoneContainer, Image: image, Command: []string{"/yoink"}, Args: []string{"procedure-done"}}}
}
