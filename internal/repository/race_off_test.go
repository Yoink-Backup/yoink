//go:build !race

package repository

// raceDetector tells a test whether the race detector instruments it, which slows a measured throughput tenfold.
const raceDetector = false
