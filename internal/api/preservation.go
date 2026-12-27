package api

// Preservation phases (Preservation status.phase). Preserved, NotPreserved and Refused are final.
const (
	PreservationCopying      = "Copying"
	PreservationPreserved    = "Preserved"
	PreservationNotPreserved = "NotPreserved"
	PreservationRefused      = "Refused"
)

// PreservationFinished reports whether a preservation of this phase is finished: the copier writes no more of it.
func PreservationFinished(phase string) bool {
	return phase == PreservationPreserved || phase == PreservationNotPreserved || phase == PreservationRefused
}
