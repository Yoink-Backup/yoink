package offline

// StepProgram is stepProgram for the tests, which name the machine's operating system.
func (e *Env) StepProgram(goos, named string, bundles []string, in string) (string, error) {
	return e.stepProgram(goos, named, bundles, in)
}
