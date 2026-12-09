package api

// JobDir is where Yoink! mounts what it hands a Job's containers: a step's plan and attempt directory, a seal's
// directory and a fetch's output, each in a directory of its own.
// It lies outside every file of the platform image, whose program is the file /yoink: a mount beneath a file cannot
// be created, and the container would not start.
const JobDir = "/run/yoink"

// Directories under JobDir.
const (
	PlanDir    = JobDir + "/plan"
	AttemptDir = JobDir + "/attempt"
	SealDir    = JobDir + "/seal"
	FetchDir   = JobDir + "/fetch"
	// SeedDir is where a step's seed container sees the empty directory it copies a directory of the step's image into.
	SeedDir = JobDir + "/seed"
	// StreamDir is the directory of the run volume where a step and the run's stream server meet, its seal's or its
	// fetch's (internal/stream).
	StreamDir = JobDir + "/streams"
	// StreamRecordDir is the directory of the run volume, which no step mounts, where a capture's stream server keeps
	// what it stored of each stream for the seal.
	StreamRecordDir = JobDir + "/stream-records"
)
