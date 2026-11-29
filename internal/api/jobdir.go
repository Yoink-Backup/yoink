package api

// JobDir is where Yoink! mounts what it hands a Job's containers: a step's plan and attempt directory, a seal's
// directory, a fetch's output, a materialize's target and an object set's credentials, each in a directory of its own.
// It lies outside every file of the platform image, whose program is the file /yoink: a mount beneath a file cannot
// be created, and the container would not start.
const JobDir = "/run/yoink"

// Directories under JobDir.
const (
	PlanDir       = JobDir + "/plan"
	AttemptDir    = JobDir + "/attempt"
	SealDir       = JobDir + "/seal"
	FetchDir      = JobDir + "/fetch"
	TargetDir     = JobDir + "/target"
	ObjectSetsDir = JobDir + "/object-sets"
	// SeedDir is where a step's seed container sees the empty directory it copies a directory of the step's image into.
	SeedDir = JobDir + "/seed"
)
