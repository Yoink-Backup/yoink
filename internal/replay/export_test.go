package replay

// SetExecutable makes path the program a run's container runs as its wrapper, for a test whose own binary is not this
// program; the returned function restores it.
func SetExecutable(path string) func() {
	previous := executable
	executable = func() string { return path }
	return func() { executable = previous }
}
