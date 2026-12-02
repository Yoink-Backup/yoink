package offline

import "context"

// StepProgram is stepProgram for the tests, which name the machine's operating system.
func (e *Env) StepProgram(goos, named string, bundles []string, in string) (string, func(), error) {
	w, err := e.stepProgram(goos, named, bundles, in)
	return w.path, w.close, err
}

// DataPointID is the data step's point lookup for the tests, with the plan's reader binding.
func (r *SwitchoverSteps) DataPointID(ctx context.Context, cluster, dataSet, run string, reader map[string]string) (string, error) {
	return r.pointID(ctx, cluster, dataSet, run, reader)
}
