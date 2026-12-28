//go:build !windows

package terminal

import "os"

// enableColor reports that the terminal interprets the color sequences.
func enableColor(*os.File) bool { return true }
