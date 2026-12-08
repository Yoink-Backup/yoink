// Package release is yoink's idea of its own age: the version it was built as and the newest backup format it can
// read. Nothing here refuses to work: a backup in a newer format ends in a warning for the person.
package release

import "fmt"

// Unreleased is the version of a build that is no release (a merge request's or main's build, a build on a workstation).
const Unreleased = "0.0.0-ci"

// BackupFormat is the newest format of the backups' manifest that this build can read. A restore program that meets a
// newer one warns and goes on, since the person restoring has nothing else to restore with.
const BackupFormat = 1

// FormatAdvice is the warning for a backup written in a newer format than this build reads, or "".
func FormatAdvice(found int) string {
	if found > BackupFormat {
		return fmt.Sprintf("this backup is in format %d, newer than the format %d that this yoink reads: "+
			"update yoink before you trust what it restores", found, BackupFormat)
	}
	return ""
}
